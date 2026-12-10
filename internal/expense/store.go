package expense

import (
	"database/sql"
	"errors"
	"time"

	"github.com/greboid/splitty/internal/user"
)

var ErrNotFound = errors.New("expense not found")

type Store struct{ DB *sql.DB }

func NewStore(db *sql.DB) *Store { return &Store{DB: db} }

// Insert persists the expense with its shares and items in one transaction.
func (s *Store) Insert(e *Expense) error {
	tx, err := s.DB.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()

	// RETURNING works on both SQLite and Postgres (LastInsertId does not).
	if err := tx.QueryRow(`
		INSERT INTO expenses (group_id, description, notes, category, date, is_payment, split_mode, receipt_file, created_by)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?) RETURNING id`,
		e.GroupID, e.Description, e.Notes, e.Category, e.Date, e.IsPayment,
		e.SplitMode, nullString(e.ReceiptFile), e.CreatedBy).Scan(&e.ID); err != nil {
		return err
	}
	if err := insertShares(tx, e); err != nil {
		return err
	}
	if err := insertItems(tx, e); err != nil {
		return err
	}
	return tx.Commit()
}

// Update replaces the mutable fields, shares and items of an existing
// expense.
func (s *Store) Update(e *Expense) error {
	tx, err := s.DB.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()

	_, err = tx.Exec(`
		UPDATE expenses SET description = ?, notes = ?, category = ?, date = ?, split_mode = ?, receipt_file = ?, updated_at = ?
		WHERE id = ?`,
		e.Description, e.Notes, e.Category, e.Date, e.SplitMode, nullString(e.ReceiptFile), time.Now(), e.ID)
	if err != nil {
		return err
	}
	if _, err := tx.Exec(`DELETE FROM expense_shares WHERE expense_id = ?`, e.ID); err != nil {
		return err
	}
	if _, err := tx.Exec(`DELETE FROM expense_items WHERE expense_id = ?`, e.ID); err != nil {
		return err
	}
	if err := insertShares(tx, e); err != nil {
		return err
	}
	if err := insertItems(tx, e); err != nil {
		return err
	}
	return tx.Commit()
}

func insertShares(tx *sql.Tx, e *Expense) error {
	// One row per user must carry both sides (paid and owed). Merge any
	// duplicate-user rows first: the upsert below overwrites on conflict, so
	// writing {paid} and {owed} as separate rows would silently drop the
	// paid half (the self-payment bug).
	merged := map[int64]*Share{}
	order := make([]int64, 0, len(e.Shares))
	for _, sh := range e.Shares {
		m, ok := merged[sh.UserID]
		if !ok {
			m = &Share{UserID: sh.UserID}
			merged[sh.UserID] = m
			order = append(order, sh.UserID)
		}
		m.Paid += sh.Paid
		m.Owed += sh.Owed
		m.Weight += sh.Weight
	}
	for _, uid := range order {
		sh := merged[uid]
		// ON CONFLICT (unlike INSERT OR REPLACE) runs on both SQLite and
		// Postgres; the composite primary key guards the upsert.
		if _, err := tx.Exec(
			`INSERT INTO expense_shares (expense_id, user_id, paid, owed, weight) VALUES (?, ?, ?, ?, ?)
			ON CONFLICT (expense_id, user_id) DO UPDATE SET paid = EXCLUDED.paid, owed = EXCLUDED.owed, weight = EXCLUDED.weight`,
			e.ID, sh.UserID, sh.Paid, sh.Owed, sh.Weight); err != nil {
			return err
		}
	}
	return nil
}

func insertItems(tx *sql.Tx, e *Expense) error {
	for pos, it := range e.Items {
		var itemID int64
		if err := tx.QueryRow(
			`INSERT INTO expense_items (expense_id, position, description, amount) VALUES (?, ?, ?, ?) RETURNING id`,
			e.ID, pos, it.Description, it.Amount).Scan(&itemID); err != nil {
			return err
		}
		for _, u := range it.Assignees {
			if _, err := tx.Exec(
				`INSERT INTO item_shares (item_id, user_id) VALUES (?, ?)
				ON CONFLICT (item_id, user_id) DO NOTHING`, itemID, u); err != nil {
				return err
			}
		}
	}
	return nil
}

// SoftDelete marks the expense deleted; it disappears from lists and
// balances but stays in the database.
func (s *Store) SoftDelete(id int64) error {
	_, err := s.DB.Exec(`UPDATE expenses SET deleted_at = ? WHERE id = ? AND deleted_at IS NULL`, time.Now(), id)
	return err
}

// Deleted finds a deleted expense; ErrNotFound if there is none with that id.
func (s *Store) Deleted(id int64) (groupID int64, description string, err error) {
	err = s.DB.QueryRow(`SELECT group_id, description FROM expenses WHERE id = ? AND deleted_at IS NOT NULL`, id).
		Scan(&groupID, &description)
	if errors.Is(err, sql.ErrNoRows) {
		err = ErrNotFound
	}
	return groupID, description, err
}

// Restore undoes SoftDelete.
func (s *Store) Restore(id int64) error {
	_, err := s.DB.Exec(`UPDATE expenses SET deleted_at = NULL WHERE id = ?`, id)
	return err
}

// MemberList lists a group's members. This duplicates a query the group
// package also performs, but keeps expense free of a group import (which
// would cycle, since group pages list expenses).
func (s *Store) MemberList(groupID int64) ([]user.User, error) {
	return s.userList(`SELECT user_id FROM memberships WHERE group_id = ?`, groupID)
}

// People lists a group's members plus anyone who has since left but still
// appears in its expenses.
func (s *Store) People(groupID int64) ([]user.User, error) {
	return s.userList(`
		SELECT user_id FROM memberships WHERE group_id = ?
		UNION SELECT es.user_id FROM expense_shares es JOIN expenses e ON e.id = es.expense_id WHERE e.group_id = ?
		UNION SELECT i.user_id FROM item_shares i JOIN expense_items ei ON ei.id = i.item_id
			JOIN expenses e ON e.id = ei.expense_id WHERE e.group_id = ?`, groupID, groupID, groupID)
}

// userList loads the users whose ids a subquery selects, ordered by name.
func (s *Store) userList(ids string, args ...any) ([]user.User, error) {
	rows, err := s.DB.Query(`
		SELECT u.id, u.email, u.name, u.password_hash, u.is_guest, u.invited_by, u.created_at
		FROM users u WHERE u.id IN (`+ids+`) ORDER BY lower(u.name)`, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []user.User
	for rows.Next() {
		var u user.User
		var email, hash sql.NullString
		if err := rows.Scan(&u.ID, &email, &u.Name, &hash, &u.IsGuest, &u.InvitedBy, &u.CreatedAt); err != nil {
			return nil, err
		}
		u.Email = email.String
		u.PasswordHash = hash.String
		out = append(out, u)
	}
	return out, rows.Err()
}

// Archived reports whether a group is closed to new expenses.
func (s *Store) Archived(groupID int64) (bool, error) {
	var archived bool
	err := s.DB.QueryRow(`SELECT archived_at IS NOT NULL FROM groups WHERE id = ?`, groupID).Scan(&archived)
	return archived, err
}

// GroupName fetches just the group's name for headings, as the viewer should
// see it: a direct ledger goes by the other person's name.
func (s *Store) GroupName(groupID, viewerID int64) (string, error) {
	var name string
	err := s.DB.QueryRow(`
		SELECT CASE WHEN g.kind = 'direct' THEN COALESCE((
			SELECT u.name FROM memberships m JOIN users u ON u.id = m.user_id
			WHERE m.group_id = g.id AND m.user_id != ? LIMIT 1), '') ELSE g.name END
		FROM groups g WHERE g.id = ?`, viewerID, groupID).Scan(&name)
	return name, err
}

// GroupIDByReceiptFile finds the group of the expense a receipt file is
// attached to, for authorising receipt image downloads.
func (s *Store) GroupIDByReceiptFile(file string) (int64, bool, error) {
	var groupID int64
	err := s.DB.QueryRow(
		`SELECT group_id FROM expenses WHERE receipt_file = ? AND deleted_at IS NULL`, file).Scan(&groupID)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, false, nil
	}
	if err != nil {
		return 0, false, err
	}
	return groupID, true, nil
}

// IsMember reports whether the user can see the given expense's group.
func (s *Store) IsMember(groupID, userID int64) (bool, error) {
	var n int
	err := s.DB.QueryRow(`
		SELECT COUNT(*) FROM memberships m JOIN groups g ON g.id = m.group_id
		WHERE m.group_id = ? AND m.user_id = ? AND g.deleted_at IS NULL`, groupID, userID).Scan(&n)
	return n > 0, err
}

// ByID loads one expense with shares and items attached.
func (s *Store) ByID(id int64) (Expense, error) {
	var e Expense
	var receipt sql.NullString
	err := s.DB.QueryRow(`
		SELECT id, group_id, description, notes, category, date, is_payment, split_mode, receipt_file, created_by, created_at
		FROM expenses WHERE id = ? AND deleted_at IS NULL`, id).Scan(
		&e.ID, &e.GroupID, &e.Description, &e.Notes, &e.Category, &e.Date, &e.IsPayment,
		&e.SplitMode, &receipt, &e.CreatedBy, &e.CreatedAt)
	e.Date = normalizeDate(e.Date)
	if errors.Is(err, sql.ErrNoRows) {
		return e, ErrNotFound
	}
	if err != nil {
		return e, err
	}
	e.ReceiptFile = receipt.String
	if err := s.loadShares(&e); err != nil {
		return e, err
	}
	if err := s.loadItems(&e); err != nil {
		return e, err
	}
	return e, nil
}

// ListForGroup loads all non-deleted expenses of a group (payments
// included), newest date first, with shares and items attached.
func (s *Store) ListForGroup(groupID int64) ([]Expense, error) {
	rows, err := s.DB.Query(`
		SELECT id, group_id, description, notes, category, date, is_payment, split_mode, receipt_file, created_by, created_at
		FROM expenses WHERE group_id = ? AND deleted_at IS NULL
		ORDER BY date DESC, id DESC`, groupID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Expense
	for rows.Next() {
		var e Expense
		var receipt sql.NullString
		if err := rows.Scan(&e.ID, &e.GroupID, &e.Description, &e.Notes, &e.Category, &e.Date,
			&e.IsPayment, &e.SplitMode, &receipt, &e.CreatedBy, &e.CreatedAt); err != nil {
			return nil, err
		}
		e.Date = normalizeDate(e.Date)
		e.ReceiptFile = receipt.String
		out = append(out, e)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	if len(out) == 0 {
		return nil, nil
	}
	if err := s.attachShares(out); err != nil {
		return nil, err
	}
	if err := s.attachItems(out); err != nil {
		return nil, err
	}
	return out, nil
}

// Recent is one line of the dashboard's recent list.
type Recent struct {
	ID        int64
	Title     string
	Ledger    string // the group, or the friend for a direct ledger
	Date      string
	IsPayment bool
	Impact    int64 // what it did to the user's balance
}

// RecentForUser returns the newest expenses the user is part of, across all
// their ledgers.
func (s *Store) RecentForUser(userID int64, limit int) ([]Recent, error) {
	rows, err := s.DB.Query(`
		SELECT e.id, e.description, e.date, e.is_payment, es.paid, es.owed,
		       CASE WHEN g.kind = 'direct' THEN COALESCE((
		           SELECT u.name FROM memberships o JOIN users u ON u.id = o.user_id
		           WHERE o.group_id = g.id AND o.user_id != ? LIMIT 1), '')
		       ELSE g.name END,
		       COALESCE((SELECT u.name FROM expense_shares o JOIN users u ON u.id = o.user_id
		           WHERE o.expense_id = e.id AND o.user_id != ? LIMIT 1), '')
		FROM expenses e
		JOIN expense_shares es ON es.expense_id = e.id AND es.user_id = ?
		JOIN memberships m ON m.group_id = e.group_id AND m.user_id = ?
		JOIN groups g ON g.id = e.group_id
		WHERE e.deleted_at IS NULL AND g.deleted_at IS NULL
		ORDER BY e.date DESC, e.id DESC LIMIT ?`, userID, userID, userID, userID, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Recent
	for rows.Next() {
		var r Recent
		var paid, owed int64
		var other string
		if err := rows.Scan(&r.ID, &r.Title, &r.Date, &r.IsPayment, &paid, &owed, &r.Ledger, &other); err != nil {
			return nil, err
		}
		r.Date = normalizeDate(r.Date)
		r.Impact = paid - owed
		if r.IsPayment {
			r.Title = paymentTitle(other, other, paid > 0, paid == 0)
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

// BalancesRows yields flat share rows (paid/owed per user per expense) for
// the balance engine, in one query.
type BalanceRow struct {
	UserID int64
	Paid   int64
	Owed   int64
}

func (s *Store) BalanceRows(groupID int64) ([]BalanceRow, error) {
	rows, err := s.DB.Query(`
		SELECT es.user_id, es.paid, es.owed
		FROM expense_shares es JOIN expenses e ON e.id = es.expense_id
		WHERE e.group_id = ? AND e.deleted_at IS NULL`, groupID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []BalanceRow
	for rows.Next() {
		var r BalanceRow
		if err := rows.Scan(&r.UserID, &r.Paid, &r.Owed); err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

func (s *Store) loadShares(e *Expense) error {
	rows, err := s.DB.Query(
		`SELECT user_id, paid, owed, weight FROM expense_shares WHERE expense_id = ? ORDER BY paid DESC, user_id`, e.ID)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var sh Share
		if err := rows.Scan(&sh.UserID, &sh.Paid, &sh.Owed, &sh.Weight); err != nil {
			return err
		}
		e.Shares = append(e.Shares, sh)
	}
	return rows.Err()
}

func (s *Store) loadItems(e *Expense) error {
	rows, err := s.DB.Query(
		`SELECT i.id, i.position, i.description, i.amount FROM expense_items i WHERE i.expense_id = ? ORDER BY i.position`, e.ID)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var it Item
		if err := rows.Scan(&it.ID, &it.Position, &it.Description, &it.Amount); err != nil {
			return err
		}
		e.Items = append(e.Items, it)
	}
	if err := rows.Err(); err != nil {
		return err
	}
	// Assignees per item in a second pass to keep the main scan simple.
	for i := range e.Items {
		ids, err := s.DB.Query(`SELECT user_id FROM item_shares WHERE item_id = ? ORDER BY user_id`, e.Items[i].ID)
		if err != nil {
			return err
		}
		for ids.Next() {
			var u int64
			if err := ids.Scan(&u); err != nil {
				ids.Close()
				return err
			}
			e.Items[i].Assignees = append(e.Items[i].Assignees, u)
		}
		ids.Close()
	}
	return nil
}

func (s *Store) attachShares(expenses []Expense) error {
	rows, err := s.DB.Query(`
		SELECT es.expense_id, es.user_id, es.paid, es.owed, es.weight
		FROM expense_shares es JOIN expenses e ON e.id = es.expense_id
		WHERE e.group_id = ? AND e.deleted_at IS NULL`, expenses[0].GroupID)
	if err != nil {
		return err
	}
	defer rows.Close()
	byID := map[int64]*Expense{}
	for i := range expenses {
		byID[expenses[i].ID] = &expenses[i]
	}
	for rows.Next() {
		var eid, uid, paid, owed, weight int64
		if err := rows.Scan(&eid, &uid, &paid, &owed, &weight); err != nil {
			return err
		}
		if e := byID[eid]; e != nil {
			e.Shares = append(e.Shares, Share{UserID: uid, Paid: paid, Owed: owed, Weight: weight})
		}
	}
	return rows.Err()
}

func (s *Store) attachItems(expenses []Expense) error {
	rows, err := s.DB.Query(`
		SELECT i.expense_id, i.id, i.position, i.description, i.amount
		FROM expense_items i JOIN expenses e ON e.id = i.expense_id
		WHERE e.group_id = ? AND e.deleted_at IS NULL
		ORDER BY i.position`, expenses[0].GroupID)
	if err != nil {
		return err
	}
	defer rows.Close()
	byExp := map[int64]*Expense{}
	for i := range expenses {
		byExp[expenses[i].ID] = &expenses[i]
	}
	for rows.Next() {
		var eid, id, pos, amount int64
		var desc string
		if err := rows.Scan(&eid, &id, &pos, &desc, &amount); err != nil {
			return err
		}
		if e := byExp[eid]; e != nil {
			e.Items = append(e.Items, Item{ID: id, Position: int(pos), Description: desc, Amount: amount})
		}
	}
	if err := rows.Err(); err != nil {
		return err
	}
	byItem := map[int64]*Item{}
	for i := range expenses {
		for j := range expenses[i].Items {
			byItem[expenses[i].Items[j].ID] = &expenses[i].Items[j]
		}
	}
	assignees, err := s.DB.Query(`
		SELECT s.item_id, s.user_id FROM item_shares s
		JOIN expense_items i ON i.id = s.item_id
		JOIN expenses e ON e.id = i.expense_id
		WHERE e.group_id = ? AND e.deleted_at IS NULL
		ORDER BY s.user_id`, expenses[0].GroupID)
	if err != nil {
		return err
	}
	defer assignees.Close()
	for assignees.Next() {
		var itemID, uid int64
		if err := assignees.Scan(&itemID, &uid); err != nil {
			return err
		}
		if it, ok := byItem[itemID]; ok {
			it.Assignees = append(it.Assignees, uid)
		}
	}
	return assignees.Err()
}

func nullString(s string) any {
	if s == "" {
		return nil
	}
	return s
}

// normalizeDate trims the time part SQLite adds when a DATE column comes
// back through the driver, leaving YYYY-MM-DD.
func normalizeDate(s string) string {
	if len(s) > 10 && (s[10] == 'T' || s[10] == ' ') {
		return s[:10]
	}
	return s
}
