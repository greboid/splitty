package group

import (
	"errors"
	"testing"

	"github.com/greboid/splitty/internal/activity"
	"github.com/greboid/splitty/internal/expense"
	"github.com/greboid/splitty/internal/testdb"
	"github.com/greboid/splitty/internal/user"
)

// Users 1-3 are in group 1 ("Flat"); user 4 is not.
func newTestService(t *testing.T) *Service {
	t.Helper()
	db := testdb.Open(t)
	if _, err := db.Exec(`
		INSERT INTO users (id, name) VALUES (1, 'Alice'), (2, 'Bob'), (3, 'Cara'), (4, 'Dan');
		INSERT INTO groups (id, name, created_by) VALUES (1, 'Flat', 1);
		INSERT INTO memberships (group_id, user_id) VALUES (1, 1), (1, 2), (1, 3)`); err != nil {
		t.Fatal(err)
	}
	return &Service{Store: NewStore(db), Expenses: expense.NewStore(db), Activity: activity.NewStore(db), Symbol: "£"}
}

var alice = &user.User{ID: 1, Name: "Alice"}

func TestRecordPayment(t *testing.T) {
	s := newTestService(t)
	var notified []string
	s.Activity.Subscribe(func(groupID, expenseID, actorID int64, typ, detail string) {
		notified = append(notified, typ+": "+detail)
	})

	e, err := s.RecordPayment(alice, 1, Payment{From: 2, To: 3, Amount: 1250, Date: "2026-12-01", Notes: " cash "})
	if err != nil {
		t.Fatal(err)
	}
	got, err := s.Expenses.ByID(e.ID)
	if err != nil {
		t.Fatal(err)
	}
	if !got.IsPayment || !got.IsValidPaymentShape() || got.Total() != 1250 || got.Notes != "cash" || got.Date != "2026-12-01" {
		t.Fatalf("stored %+v", got)
	}
	want := "payment_added: Bob paid Cara £12.50"
	if len(notified) != 1 || notified[0] != want {
		t.Fatalf("activity = %q, want [%q]", notified, want)
	}

	// A blank date means today.
	e, err = s.RecordPayment(alice, 1, Payment{From: 1, To: 2, Amount: 1})
	if err != nil {
		t.Fatal(err)
	}
	if e.Date == "" {
		t.Fatal("blank date was not filled in")
	}
}

func TestRecordPaymentRefusals(t *testing.T) {
	s := newTestService(t)

	if _, err := s.RecordPayment(&user.User{ID: 4, Name: "Dan"}, 1, Payment{From: 1, To: 2, Amount: 100}); !errors.Is(err, ErrNoAccess) {
		t.Errorf("non-member: err = %v, want ErrNoAccess", err)
	}
	if _, err := s.RecordPayment(alice, 99, Payment{From: 1, To: 2, Amount: 100}); !errors.Is(err, ErrNoAccess) {
		t.Errorf("missing group: err = %v, want ErrNoAccess", err)
	}

	for name, tc := range map[string]struct {
		p    Payment
		want string
	}{
		"zero amount":   {Payment{From: 1, To: 2}, "Choose who paid, who received, and a positive amount."},
		"same person":   {Payment{From: 2, To: 2, Amount: 100}, "The payer and the recipient must be different people."},
		"outside payer": {Payment{From: 4, To: 2, Amount: 100}, "The payer must be a group member."},
		"outside payee": {Payment{From: 1, To: 4, Amount: 100}, "The recipient must be a group member."},
		"bad date":      {Payment{From: 1, To: 2, Amount: 100, Date: "tomorrow"}, "The date must be in YYYY-MM-DD format."},
	} {
		var invalidErr *InvalidError
		_, err := s.RecordPayment(alice, 1, tc.p)
		if !errors.As(err, &invalidErr) || invalidErr.Msg != tc.want {
			t.Errorf("%s: err = %v, want %q", name, err, tc.want)
		}
	}
}

func TestBalances(t *testing.T) {
	s := newTestService(t)
	es := &expense.Service{Store: s.Expenses, Activity: s.Activity, Symbol: "£"}
	add := func(actor *user.User, groupID, payer, amount int64, participants ...int64) {
		t.Helper()
		_, err := es.Add(actor, groupID, expense.Input{
			Description: "Thing", Date: "2026-12-01",
			Split: expense.SplitInput{
				Mode:         expense.SplitEven,
				Payers:       []expense.PayerInput{{UserID: payer, Amount: amount}},
				Participants: participants,
			},
		})
		if err != nil {
			t.Fatal(err)
		}
	}

	sum, err := s.Balances(1)
	if err != nil {
		t.Fatal(err)
	}
	if sum.Ledgers != 1 || len(sum.People) != 0 || sum.Net != 0 {
		t.Fatalf("before any expense: %+v", sum)
	}

	// Alice pays 30.00 for all three: Bob and Cara owe her 10.00 each.
	add(alice, 1, 1, 3000, 1, 2, 3)
	// In a direct ledger, Dan pays 8.00 for himself and Alice: she owes 4.00.
	direct, err := s.Store.DirectBetween(1, 4)
	if err != nil {
		t.Fatal(err)
	}
	add(&user.User{ID: 4, Name: "Dan"}, direct.ID, 4, 800, 1, 4)

	sum, err = s.Balances(1)
	if err != nil {
		t.Fatal(err)
	}
	if sum.Ledgers != 2 || sum.Net != 1600 || sum.OwedYou != 2000 || sum.YouOwe != 400 {
		t.Fatalf("summary %+v, want 2 ledgers, net 1600, owed 2000, owe 400", sum)
	}
	var names []string
	for _, p := range sum.People {
		names = append(names, p.Name)
	}
	// Largest balance first, ties by name.
	if len(names) != 3 || names[0] != "Bob" || names[1] != "Cara" || names[2] != "Dan" {
		t.Fatalf("people order %q, want [Bob Cara Dan]", names)
	}
	dan := sum.People[2]
	if dan.Net != -400 || len(dan.Ledgers) != 1 || dan.Ledgers[0].Name != "Between you" || dan.Ledgers[0].GroupID != direct.ID {
		t.Fatalf("Dan %+v", dan)
	}
	if l := sum.People[0].Ledgers[0]; l.Name != "Flat" || l.URL != "/groups/1" || l.Net != 1000 || l.SettleURL == "" {
		t.Fatalf("Bob's ledger %+v", l)
	}

	// Bob's side of the same group.
	sum, err = s.Balances(2)
	if err != nil {
		t.Fatal(err)
	}
	if sum.Net != -1000 || len(sum.People) != 1 || sum.People[0].Name != "Alice" {
		t.Fatalf("Bob's summary %+v", sum)
	}
}
