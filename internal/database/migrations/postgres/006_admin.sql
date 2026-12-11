-- Admins manage accounts from /admin. Existing instances make their first
-- real account the admin, as setup does for new ones.
-- +goose Up
ALTER TABLE users ADD COLUMN is_admin BOOLEAN NOT NULL DEFAULT FALSE;
ALTER TABLE users ADD COLUMN disabled_at TIMESTAMPTZ;
UPDATE users SET is_admin = TRUE
WHERE id = (SELECT MIN(id) FROM users WHERE is_guest = FALSE AND password_hash IS NOT NULL);
