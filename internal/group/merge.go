package group

import (
	"database/sql"
	"errors"
)

// ErrSharedLedger means a guest can't be merged into someone because the two
// have direct expenses with each other.
var ErrSharedLedger = errors.New("guest and account have direct expenses with each other")

// GuestAccess reports whether the user shares any ledger with the guest, and
// whether the guest is also in ledgers the user is not.
func (s *Store) GuestAccess(userID, guestID int64) (shared, elsewhere bool, err error) {
	err = s.DB.QueryRow(`
		SELECT COUNT(x.user_id) > 0, COUNT(*) > COUNT(x.user_id)
		FROM memberships m JOIN groups g ON g.id = m.group_id
		LEFT JOIN memberships x ON x.group_id = m.group_id AND x.user_id = ?
		WHERE m.user_id = ? AND g.deleted_at IS NULL`, userID, guestID).Scan(&shared, &elsewhere)
	return shared, elsewhere, err
}

// MergeGuest moves everything recorded against a guest to another user and
// deletes the guest. The target joins every ledger the guest was in, so
// callers must check GuestAccess first.
func (s *Store) MergeGuest(guestID, targetID int64) error {
	tx, err := s.DB.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()

	var isGuest bool
	var email sql.NullString
	if err := tx.QueryRow(`SELECT is_guest, email FROM users WHERE id = ?`, guestID).Scan(&isGuest, &email); err != nil {
		return err
	}
	if !isGuest || guestID == targetID {
		return errors.New("only a guest can be merged into another user")
	}
	if err := mergeDirectLedgers(tx, guestID, targetID); err != nil {
		return err
	}

	// Where both were in one expense their shares are added together. Split
	// modes that can't describe the sum are changed to one that can, so that
	// editing the expense later doesn't recalculate it.
	const both = `id IN (
		SELECT a.expense_id FROM expense_shares a JOIN expense_shares b ON b.expense_id = a.expense_id
		WHERE a.user_id = ? AND b.user_id = ?`
	for _, q := range []string{
		// A payment between the two is now a payment to oneself.
		`UPDATE expenses SET deleted_at = CURRENT_TIMESTAMP
			WHERE is_payment AND deleted_at IS NULL AND ` + both + `)`,
		`UPDATE expenses SET split_mode = 'shares'
			WHERE split_mode = 'even' AND NOT is_payment AND ` + both + ` AND a.weight > 0 AND b.weight > 0)`,
		// Saved before weights were recorded.
		`UPDATE expenses SET split_mode = 'exact'
			WHERE split_mode = 'even' AND NOT is_payment AND ` + both + `)
			AND NOT EXISTS (SELECT 1 FROM expense_shares w WHERE w.expense_id = expenses.id AND w.weight > 0)`,
		`UPDATE expenses SET split_mode = 'exact'
			WHERE split_mode = 'itemized' AND id IN (
				SELECT i.expense_id FROM expense_items i
				JOIN item_shares a ON a.item_id = i.id JOIN item_shares b ON b.item_id = i.id
				WHERE a.user_id = ? AND b.user_id = ?)`,
	} {
		if _, err := tx.Exec(q, guestID, targetID); err != nil {
			return err
		}
	}

	// Postgres can't infer a parameter's type in a SELECT list, hence CAST.
	for _, q := range []string{
		`INSERT INTO expense_shares (expense_id, user_id, paid, owed, weight)
			SELECT expense_id, CAST(? AS BIGINT), paid, owed, weight FROM expense_shares WHERE user_id = ?
			ON CONFLICT (expense_id, user_id) DO UPDATE SET
				paid = expense_shares.paid + EXCLUDED.paid,
				owed = expense_shares.owed + EXCLUDED.owed,
				weight = expense_shares.weight + EXCLUDED.weight`,
		`INSERT INTO item_shares (item_id, user_id)
			SELECT item_id, CAST(? AS BIGINT) FROM item_shares WHERE user_id = ?
			ON CONFLICT (item_id, user_id) DO NOTHING`,
		`INSERT INTO memberships (group_id, user_id)
			SELECT group_id, CAST(? AS BIGINT) FROM memberships WHERE user_id = ?
			ON CONFLICT (group_id, user_id) DO NOTHING`,
	} {
		if _, err := tx.Exec(q, targetID, guestID); err != nil {
			return err
		}
	}

	if email.Valid {
		if _, err := tx.Exec(`DELETE FROM invites WHERE group_id IS NULL AND accepted_by IS NULL AND email = ?`, email.String); err != nil {
			return err
		}
	}
	// Cascades to the guest's old shares and memberships.
	if _, err := tx.Exec(`DELETE FROM users WHERE id = ?`, guestID); err != nil {
		return err
	}
	return tx.Commit()
}

// mergeDirectLedgers folds the guest's direct ledgers into the target's where
// both have one with the same person; two people only ever have one ledger.
func mergeDirectLedgers(tx *sql.Tx, guestID, targetID int64) error {
	type ledger struct{ id, other int64 }
	var ledgers []ledger
	rows, err := tx.Query(`
		SELECT g.id, o.user_id FROM groups g
		JOIN memberships m ON m.group_id = g.id AND m.user_id = ?
		JOIN memberships o ON o.group_id = g.id AND o.user_id != ?
		WHERE g.kind = 'direct'`, guestID, guestID)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var l ledger
		if err := rows.Scan(&l.id, &l.other); err != nil {
			return err
		}
		ledgers = append(ledgers, l)
	}
	if err := rows.Err(); err != nil {
		return err
	}
	rows.Close()

	for _, l := range ledgers {
		if l.other == targetID {
			var n int
			if err := tx.QueryRow(`SELECT COUNT(*) FROM expenses WHERE group_id = ? AND deleted_at IS NULL`, l.id).Scan(&n); err != nil {
				return err
			}
			if n > 0 {
				return ErrSharedLedger
			}
		} else {
			var into int64
			err := tx.QueryRow(`
				SELECT g.id FROM groups g
				JOIN memberships a ON a.group_id = g.id AND a.user_id = ?
				JOIN memberships b ON b.group_id = g.id AND b.user_id = ?
				WHERE g.kind = 'direct' LIMIT 1`, targetID, l.other).Scan(&into)
			if errors.Is(err, sql.ErrNoRows) {
				continue // the membership simply changes hands
			}
			if err != nil {
				return err
			}
			for _, q := range []string{
				`UPDATE expenses SET group_id = ? WHERE group_id = ?`,
				`UPDATE activity SET group_id = ? WHERE group_id = ?`,
			} {
				if _, err := tx.Exec(q, into, l.id); err != nil {
					return err
				}
			}
		}
		if _, err := tx.Exec(`DELETE FROM groups WHERE id = ?`, l.id); err != nil {
			return err
		}
	}
	return nil
}
