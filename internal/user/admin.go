package user

import "time"

// Account is a non-guest user as the admin page lists it.
type Account struct {
	User
	Groups int // groups (not direct ledgers) they belong to
}

// Accounts lists every non-guest user, by name.
func (s *Store) Accounts() ([]Account, error) {
	rows, err := s.DB.Query(`SELECT ` + userColumns + `,
		(SELECT COUNT(*) FROM memberships m JOIN groups g ON g.id = m.group_id
		 WHERE m.user_id = users.id AND g.kind = 'group' AND g.deleted_at IS NULL)
		FROM users WHERE is_guest = FALSE ORDER BY lower(name), id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Account
	for rows.Next() {
		var a Account
		u, err := scanUser(scanWithExtra{rows, &a.Groups})
		if err != nil {
			return nil, err
		}
		a.User = u
		out = append(out, a)
	}
	return out, rows.Err()
}

// scanWithExtra appends extra destinations to a row's user columns.
type scanWithExtra struct {
	rowScanner
	extra any
}

func (s scanWithExtra) Scan(dest ...any) error {
	return s.rowScanner.Scan(append(dest, s.extra)...)
}

func (s *Store) SetAdmin(id int64, admin bool) error {
	_, err := s.DB.Exec(`UPDATE users SET is_admin = ? WHERE id = ? AND is_guest = FALSE`, admin, id)
	return err
}

// SetDisabled blocks or unblocks an account. Blocking also ends its sessions
// and cancels any password reset link.
func (s *Store) SetDisabled(id int64, disabled bool) error {
	if !disabled {
		_, err := s.DB.Exec(`UPDATE users SET disabled_at = NULL WHERE id = ?`, id)
		return err
	}
	tx, err := s.DB.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	for _, q := range []string{
		`DELETE FROM sessions WHERE user_id = ?`,
		`DELETE FROM password_resets WHERE user_id = ?`,
	} {
		if _, err := tx.Exec(q, id); err != nil {
			return err
		}
	}
	if _, err := tx.Exec(`UPDATE users SET disabled_at = ? WHERE id = ? AND is_guest = FALSE`, time.Now(), id); err != nil {
		return err
	}
	return tx.Commit()
}

// RemoveAccount turns an account into a guest: its email, password, sessions
// and reset link go, but its name stays on the expenses it is part of, so
// every ledger still balances.
func (s *Store) RemoveAccount(id int64) error {
	tx, err := s.DB.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	for _, q := range []string{
		`DELETE FROM sessions WHERE user_id = ?`,
		`DELETE FROM password_resets WHERE user_id = ?`,
		`UPDATE users SET email = NULL, password_hash = NULL, is_guest = TRUE,
			is_admin = FALSE, disabled_at = NULL WHERE id = ?`,
	} {
		if _, err := tx.Exec(q, id); err != nil {
			return err
		}
	}
	return tx.Commit()
}

// Stats are instance-wide counts for the admin page.
type Stats struct {
	Accounts, Disabled, Guests int
	Groups, Ledgers, Expenses  int
}

func (s *Store) Stats() (Stats, error) {
	var st Stats
	err := s.DB.QueryRow(`SELECT
		(SELECT COUNT(*) FROM users WHERE is_guest = FALSE),
		(SELECT COUNT(*) FROM users WHERE is_guest = FALSE AND disabled_at IS NOT NULL),
		(SELECT COUNT(*) FROM users WHERE is_guest = TRUE),
		(SELECT COUNT(*) FROM groups WHERE kind = 'group' AND deleted_at IS NULL),
		(SELECT COUNT(*) FROM groups WHERE kind = 'direct' AND deleted_at IS NULL),
		(SELECT COUNT(*) FROM expenses e JOIN groups g ON g.id = e.group_id
		 WHERE e.deleted_at IS NULL AND e.is_payment = FALSE AND g.deleted_at IS NULL)`,
	).Scan(&st.Accounts, &st.Disabled, &st.Guests, &st.Groups, &st.Ledgers, &st.Expenses)
	return st, err
}
