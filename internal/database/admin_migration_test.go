package database

import (
	"context"
	"io/fs"
	"path/filepath"
	"testing"

	"github.com/pressly/goose/v3"
)

// An instance upgrading to admins gets its first real account as admin, not
// an earlier guest.
func TestAdminMigrationPromotesFirstAccount(t *testing.T) {
	db, err := Open("sqlite", filepath.Join(t.TempDir(), "test.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	fsys, err := fs.Sub(migrationFS, "migrations/sqlite")
	if err != nil {
		t.Fatal(err)
	}
	provider, err := goose.NewProvider(goose.DialectSQLite3, db, fsys)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := provider.UpTo(context.Background(), 5); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`INSERT INTO users (id, name, is_guest) VALUES (1, 'Guest', TRUE);
		INSERT INTO users (id, name, email, password_hash) VALUES (2, 'Alice', 'a@example.com', 'x'), (3, 'Bob', 'b@example.com', 'x')`); err != nil {
		t.Fatal(err)
	}
	if err := Migrate(db, "sqlite"); err != nil {
		t.Fatal(err)
	}
	var admins []int64
	rows, err := db.Query(`SELECT id FROM users WHERE is_admin = TRUE`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	for rows.Next() {
		var id int64
		rows.Scan(&id)
		admins = append(admins, id)
	}
	if len(admins) != 1 || admins[0] != 2 {
		t.Errorf("admins after migration: %v, want [2]", admins)
	}
}
