package activity

import (
	"testing"

	"github.com/greboid/splitty/internal/testdb"
)

func TestSubscribersAllNotified(t *testing.T) {
	db := testdb.Open(t)
	if _, err := db.Exec(`
		INSERT INTO users (id, name) VALUES (1, 'Alice');
		INSERT INTO groups (id, name, created_by) VALUES (1, 'Flat', 1)`); err != nil {
		t.Fatal(err)
	}
	s := NewStore(db)
	var first, second []string
	s.Subscribe(func(groupID, expenseID, actorID int64, typ, detail string) { first = append(first, detail) })
	s.Subscribe(func(groupID, expenseID, actorID int64, typ, detail string) { second = append(second, detail) })

	if err := s.Append(1, 0, 1, GroupChanged, "renamed"); err != nil {
		t.Fatal(err)
	}
	if len(first) != 1 || len(second) != 1 || first[0] != "renamed" || second[0] != "renamed" {
		t.Fatalf("first %q, second %q, want one entry each", first, second)
	}

	// A failed insert (no such group) isn't announced.
	if err := s.Append(99, 0, 1, GroupChanged, "ghost"); err == nil {
		t.Fatal("append to a missing group succeeded")
	}
	if len(first) != 1 || len(second) != 1 {
		t.Fatalf("failed append notified: first %q, second %q", first, second)
	}
}
