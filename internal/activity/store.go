// Package activity appends and queries the global/per-group activity feed.
package activity

import (
	"database/sql"
	"slices"
	"time"
)

// Types of feed entries.
const (
	GroupCreated    = "group_created"
	MemberAdded     = "member_added"
	ExpenseAdded    = "expense_added"
	ExpenseUpdated  = "expense_updated"
	ExpenseDeleted  = "expense_deleted"
	ExpenseRestored = "expense_restored"
	PaymentAdded    = "payment_added"
	JoinedGroup     = "joined_group"
	MemberLeft      = "member_left"
	GroupChanged    = "group_changed"
	GuestLinked     = "guest_linked"
)

type Entry struct {
	ID        int64
	GroupID   int64 // 0 = global
	ExpenseID int64 // 0 = none, or since deleted
	ActorName string
	ActorID   int64
	Type      string
	Detail    string
	GroupName string
	CreatedAt time.Time
}

// Subscriber is told about every new entry. It must not block.
type Subscriber func(groupID, expenseID, actorID int64, typ, detail string)

type Store struct {
	DB          *sql.DB
	subscribers []Subscriber
}

func NewStore(db *sql.DB) *Store { return &Store{DB: db} }

// Subscribe adds fn to the subscribers. Call it before the store is in use:
// it isn't safe to run alongside Append.
func (s *Store) Subscribe(fn Subscriber) {
	s.subscribers = append(s.subscribers, fn)
}

// Append records a feed entry. groupID/expenseID/actorID of 0 mean "unset".
func (s *Store) Append(groupID, expenseID, actorID int64, typ, detail string) error {
	_, err := s.DB.Exec(`INSERT INTO activity (group_id, expense_id, actor_id, type, detail) VALUES (?, ?, ?, ?, ?)`,
		nullID(groupID), nullID(expenseID), nullID(actorID), typ, detail)
	if err == nil {
		for _, fn := range s.subscribers {
			fn(groupID, expenseID, actorID, typ, detail)
		}
	}
	return err
}

// ForGroup returns the newest entries for one group, without its name.
func (s *Store) ForGroup(groupID int64, limit int) ([]Entry, error) {
	entries, err := s.query(`WHERE a.group_id = ?`, groupID, 0, limit)
	for i := range entries {
		entries[i].GroupName = ""
	}
	return entries, err
}

// ForExpense returns an expense's history, oldest first.
func (s *Store) ForExpense(expenseID int64) ([]Entry, error) {
	entries, err := s.query(`WHERE a.expense_id = ?`, expenseID, 0, 100)
	slices.Reverse(entries)
	return entries, err
}

// ForUser returns the newest entries across every group the user belongs to.
func (s *Store) ForUser(userID int64, limit int) ([]Entry, error) {
	return s.query(`WHERE a.group_id IS NULL OR a.group_id IN (
		SELECT m.group_id FROM memberships m JOIN groups mg ON mg.id = m.group_id
		WHERE m.user_id = ? AND mg.deleted_at IS NULL)`, userID, userID, limit)
}

// query names direct ledgers after the member who isn't viewerID.
func (s *Store) query(where string, arg, viewerID int64, limit int) ([]Entry, error) {
	rows, err := s.DB.Query(`
		SELECT a.id, COALESCE(a.group_id, 0), COALESCE(e.id, 0),
		       COALESCE(u.name, ''), COALESCE(a.actor_id, 0), a.type, a.detail,
		       CASE WHEN g.kind = 'direct' THEN COALESCE((
		           SELECT o.name FROM memberships m JOIN users o ON o.id = m.user_id
		           WHERE m.group_id = g.id AND m.user_id != ? LIMIT 1), '')
		       ELSE COALESCE(g.name, '') END, a.created_at
		FROM activity a
		LEFT JOIN users u ON u.id = a.actor_id
		LEFT JOIN groups g ON g.id = a.group_id
		LEFT JOIN expenses e ON e.id = a.expense_id AND e.deleted_at IS NULL
		`+where+`
		ORDER BY a.id DESC LIMIT ?`, viewerID, arg, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Entry
	for rows.Next() {
		var e Entry
		if err := rows.Scan(&e.ID, &e.GroupID, &e.ExpenseID, &e.ActorName, &e.ActorID, &e.Type, &e.Detail, &e.GroupName, &e.CreatedAt); err != nil {
			return nil, err
		}
		out = append(out, e)
	}
	return out, rows.Err()
}

func nullID(v int64) any {
	if v == 0 {
		return nil
	}
	return v
}
