package auth

import (
	"database/sql"
	"errors"
	"time"
)

const ResetLifetime = 24 * time.Hour

// ErrResetInvalid covers unknown, used and expired reset links alike.
var ErrResetInvalid = errors.New("invalid password reset link")

type ResetStore struct{ DB *sql.DB }

// Create returns a token that lets its holder set a new password once. Any
// earlier token for the user stops working.
func (s *ResetStore) Create(userID int64) (string, error) {
	token, hash, err := NewToken()
	if err != nil {
		return "", err
	}
	_, err = s.DB.Exec(`
		INSERT INTO password_resets (token_hash, user_id, expires_at) VALUES (?, ?, ?)
		ON CONFLICT (user_id) DO UPDATE SET token_hash = EXCLUDED.token_hash, expires_at = EXCLUDED.expires_at`,
		hash, userID, time.Now().Add(ResetLifetime))
	return token, err
}

// UserID returns who a token is for without using it up.
func (s *ResetStore) UserID(token string) (int64, error) {
	var userID int64
	var expires time.Time
	err := s.DB.QueryRow(`SELECT user_id, expires_at FROM password_resets WHERE token_hash = ?`,
		HashToken(token)).Scan(&userID, &expires)
	if errors.Is(err, sql.ErrNoRows) || err == nil && time.Now().After(expires) {
		return 0, ErrResetInvalid
	}
	return userID, err
}

// SetPassword stores a new password hash, logs the user out everywhere and
// cancels any reset link. With a non-empty token the change only happens if
// that link was still unused.
func (s *ResetStore) SetPassword(userID int64, passwordHash, token string) error {
	tx, err := s.DB.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()

	if token != "" {
		res, err := tx.Exec(`DELETE FROM password_resets WHERE token_hash = ? AND user_id = ?`, HashToken(token), userID)
		if err != nil {
			return err
		}
		if n, err := res.RowsAffected(); err != nil {
			return err
		} else if n == 0 {
			return ErrResetInvalid
		}
	}
	for _, q := range []string{
		`DELETE FROM password_resets WHERE user_id = ?`,
		`DELETE FROM sessions WHERE user_id = ?`,
	} {
		if _, err := tx.Exec(q, userID); err != nil {
			return err
		}
	}
	if _, err := tx.Exec(`UPDATE users SET password_hash = ? WHERE id = ?`, passwordHash, userID); err != nil {
		return err
	}
	return tx.Commit()
}
