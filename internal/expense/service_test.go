package expense

import (
	"database/sql"
	"errors"
	"testing"

	"github.com/greboid/splitty/internal/activity"
	"github.com/greboid/splitty/internal/testdb"
	"github.com/greboid/splitty/internal/user"
)

// Users 1-3 are in group 1; user 4 is not.
func newTestService(t *testing.T) (*Service, *sql.DB) {
	t.Helper()
	db := testdb.Open(t)
	if _, err := db.Exec(`
		INSERT INTO users (id, name) VALUES (1, 'Alice'), (2, 'Bob'), (3, 'Cara'), (4, 'Dan');
		INSERT INTO groups (id, name, created_by) VALUES (1, 'Flat', 1);
		INSERT INTO memberships (group_id, user_id) VALUES (1, 1), (1, 2), (1, 3)`); err != nil {
		t.Fatal(err)
	}
	return &Service{Store: NewStore(db), Activity: activity.NewStore(db), Symbol: "£"}, db
}

func evenInput(description string, payer, amount int64, participants ...int64) Input {
	return Input{
		Description: description,
		Category:    "groceries",
		Date:        "2026-12-01",
		Split: SplitInput{
			Mode:         SplitEven,
			Payers:       []PayerInput{{UserID: payer, Amount: amount}},
			Participants: participants,
		},
	}
}

func TestServiceAddEven(t *testing.T) {
	s, _ := newTestService(t)
	var notified []string
	s.Activity.Subscribe(func(groupID, expenseID, actorID int64, typ, detail string) {
		notified = append(notified, typ+": "+detail)
	})
	alice := &user.User{ID: 1, Name: "Alice"}

	e, err := s.Add(alice, 1, evenInput("Milk", 1, 1000, 1, 2, 3))
	if err != nil {
		t.Fatal(err)
	}
	got, err := s.Store.ByID(e.ID)
	if err != nil {
		t.Fatal(err)
	}
	owed := map[int64]int64{}
	for _, sh := range got.Shares {
		owed[sh.UserID] = sh.Owed
	}
	// 1000 split three ways leaves a penny to place: the total must still match.
	if total := owed[1] + owed[2] + owed[3]; total != 1000 || got.Total() != 1000 {
		t.Fatalf("owed %v (total %d), paid total %d, want 1000 each", owed, total, got.Total())
	}
	if got.Category != "groceries" || got.CreatedBy != 1 || got.SplitMode != SplitEven {
		t.Fatalf("stored %+v", got)
	}
	want := "expense_added: Alice added “Milk” (£10.00)"
	if len(notified) != 1 || notified[0] != want {
		t.Fatalf("activity = %q, want [%q]", notified, want)
	}
}

func TestServiceAddItemsAssignedToAll(t *testing.T) {
	s, _ := newTestService(t)
	in := Input{
		Description: "Shop",
		Date:        "2026-12-01",
		Split: SplitInput{
			Mode:   SplitItemized,
			Payers: []PayerInput{{UserID: 2, Amount: 900}},
			Items: []ItemInput{
				{Description: "Bread", Amount: 600, AssignAll: true},
				{Description: "Cheese", Amount: 300, Assignees: []int64{2}},
			},
		},
	}
	e, err := s.Add(&user.User{ID: 2, Name: "Bob"}, 1, in)
	if err != nil {
		t.Fatal(err)
	}
	got, err := s.Store.ByID(e.ID)
	if err != nil {
		t.Fatal(err)
	}
	if len(got.Items) != 2 || len(got.Items[0].Assignees) != 3 {
		t.Fatalf("items %+v, want bread shared by all 3 members", got.Items)
	}
	if got.Category != "general" {
		t.Fatalf("category %q, want general for an unset one", got.Category)
	}
}

func TestServiceAddRefusals(t *testing.T) {
	s, db := newTestService(t)
	alice := &user.User{ID: 1, Name: "Alice"}

	if _, err := s.Add(&user.User{ID: 4, Name: "Dan"}, 1, evenInput("Milk", 4, 100, 4)); !errors.Is(err, ErrNoAccess) {
		t.Errorf("non-member: err = %v, want ErrNoAccess", err)
	}
	if _, err := s.Add(alice, 99, evenInput("Milk", 1, 100, 1)); !errors.Is(err, ErrNoAccess) {
		t.Errorf("missing group: err = %v, want ErrNoAccess", err)
	}

	var invalidErr *InvalidError
	for name, in := range map[string]Input{
		"no description": evenInput("", 1, 100, 1, 2),
		"bad date":       func() Input { in := evenInput("Milk", 1, 100, 1); in.Date = "01/12/2026"; return in }(),
		"outsider share": evenInput("Milk", 1, 100, 1, 4),
		"nothing paid":   evenInput("Milk", 1, 0, 1, 2),
	} {
		if _, err := s.Add(alice, 1, in); !errors.As(err, &invalidErr) {
			t.Errorf("%s: err = %v, want *InvalidError", name, err)
		}
	}

	if _, err := db.Exec(`UPDATE groups SET archived_at = CURRENT_TIMESTAMP WHERE id = 1`); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Add(alice, 1, evenInput("Milk", 1, 100, 1, 2)); !errors.Is(err, ErrArchived) {
		t.Errorf("archived: err = %v, want ErrArchived", err)
	}

	var count int
	if err := db.QueryRow(`SELECT COUNT(*) FROM expenses`).Scan(&count); err != nil {
		t.Fatal(err)
	}
	if count != 0 {
		t.Fatalf("%d expenses stored by refused adds", count)
	}
}
