package group

import (
	"cmp"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strings"
	"time"

	"github.com/greboid/splitty/internal/activity"
	"github.com/greboid/splitty/internal/balance"
	"github.com/greboid/splitty/internal/expense"
	"github.com/greboid/splitty/internal/money"
	"github.com/greboid/splitty/internal/user"
)

// ErrNoAccess means the group doesn't exist or the user isn't a member.
var ErrNoAccess = errors.New("no access to group")

// InvalidError is a validation failure; its message is fit to show the user.
type InvalidError struct{ Msg string }

func (e *InvalidError) Error() string { return e.Msg }

// Service holds group operations shared by the web handlers and any other
// front end.
type Service struct {
	Store    *Store
	Expenses *expense.Store
	Activity *activity.Store
	Symbol   string // currency symbol for activity entries
}

// Payment is a settle-up: From paid To Amount (minor units).
type Payment struct {
	From   int64
	To     int64
	Amount int64
	Date   string // YYYY-MM-DD; empty means today
	Notes  string
}

// RecordPayment records a settle-up payment between two people in a group
// the actor belongs to, and adds it to the activity feed. Errors are
// ErrNoAccess, an *InvalidError, or a database error.
func (s *Service) RecordPayment(actor *user.User, groupID int64, p Payment) (*expense.Expense, error) {
	g, err := s.Store.ByID(groupID)
	if errors.Is(err, ErrNotFound) {
		return nil, ErrNoAccess
	}
	if err != nil {
		return nil, err
	}
	ok, err := s.Store.IsMember(g.ID, actor.ID)
	if err != nil {
		return nil, err
	}
	if !ok {
		return nil, ErrNoAccess
	}
	if p.Amount <= 0 {
		return nil, &InvalidError{"Choose who paid, who received, and a positive amount."}
	}
	if p.From == p.To {
		return nil, &InvalidError{"The payer and the recipient must be different people."}
	}
	people, err := s.Expenses.People(g.ID)
	if err != nil {
		return nil, err
	}
	names := nameMap(people)
	if _, ok := names[p.From]; !ok {
		return nil, &InvalidError{"The payer must be a group member."}
	}
	if _, ok := names[p.To]; !ok {
		return nil, &InvalidError{"The recipient must be a group member."}
	}
	date := strings.TrimSpace(p.Date)
	if date == "" {
		date = time.Now().Format("2006-01-02")
	} else if _, err := time.Parse("2006-01-02", date); err != nil {
		return nil, &InvalidError{"The date must be in YYYY-MM-DD format."}
	}

	e := &expense.Expense{
		GroupID:     g.ID,
		Description: expense.PaymentDescription(names[p.From], names[p.To]),
		Category:    "payment",
		Date:        date,
		Notes:       strings.TrimSpace(p.Notes),
		IsPayment:   true,
		SplitMode:   expense.SplitEven,
		CreatedBy:   actor.ID,
		Shares: []expense.Share{
			{UserID: p.From, Paid: p.Amount},
			{UserID: p.To, Owed: p.Amount},
		},
	}
	if err := s.Expenses.Insert(e); err != nil {
		return nil, err
	}
	// The payment is saved; a missing feed entry shouldn't report failure.
	if err := s.Activity.Append(g.ID, e.ID, actor.ID, activity.PaymentAdded,
		fmt.Sprintf("%s paid %s %s", names[p.From], names[p.To], money.Format(p.Amount, s.Symbol))); err != nil {
		slog.Error("activity append", "error", err)
	}
	return e, nil
}

// Summary is a user's position across every ledger they share. All amounts
// are from the user's side: positive means they are owed.
type Summary struct {
	Ledgers int // groups and direct ledgers the user is in
	Net     int64
	YouOwe  int64
	OwedYou int64
	People  []*PersonBalance // largest balance first
}

// PersonBalance nets one person's debts across every ledger shared with them.
type PersonBalance struct {
	UserID  int64
	Name    string
	Net     int64
	Ledgers []LedgerBalance
}

// LedgerBalance is the balance with one person in one ledger.
type LedgerBalance struct {
	GroupID   int64
	Name      string // the group's name, or "Between you" for a direct ledger
	URL       string
	SettleURL string
	Net       int64
}

// Balances builds the user's Summary from the same simplified debts each
// ledger's own page suggests settling.
func (s *Service) Balances(userID int64) (*Summary, error) {
	sum := &Summary{}
	people := map[int64]*PersonBalance{}

	addLedger := func(groupID int64, label string, names map[int64]string) error {
		rows, err := s.Expenses.BalanceRows(groupID)
		if err != nil {
			return err
		}
		net := map[int64]int64{}
		for _, br := range rows {
			net[br.UserID] += br.Paid - br.Owed
		}
		for _, d := range balance.SimplifyNets(net) {
			other, amount := d.From, d.Amount
			switch userID {
			case d.To:
			case d.From:
				other, amount = d.To, -d.Amount
			default:
				continue
			}
			p := people[other]
			if p == nil {
				p = &PersonBalance{UserID: other, Name: names[other]}
				people[other] = p
			}
			p.Net += amount
			p.Ledgers = append(p.Ledgers, LedgerBalance{
				GroupID: groupID, Name: label, URL: groupURL(groupID),
				SettleURL: SettleURL(groupID, d), Net: amount,
			})
		}
		return nil
	}

	groups, err := s.Store.ForUser(userID)
	if err != nil {
		return nil, err
	}
	for _, g := range groups {
		members, err := s.Expenses.People(g.ID)
		if err != nil {
			return nil, err
		}
		if err := addLedger(g.ID, g.Name, nameMap(members)); err != nil {
			return nil, err
		}
	}

	friends, err := s.Store.Friends(userID)
	if err != nil {
		return nil, err
	}
	sum.Ledgers = len(groups) + len(friends)
	for _, f := range friends {
		g, err := s.Store.DirectBetween(userID, f.ID)
		if err != nil {
			return nil, err
		}
		if err := addLedger(g.ID, "Between you", map[int64]string{f.ID: f.Name}); err != nil {
			return nil, err
		}
	}

	for _, p := range people {
		sum.People = append(sum.People, p)
		sum.Net += p.Net
		if p.Net < 0 {
			sum.YouOwe -= p.Net
		} else {
			sum.OwedYou += p.Net
		}
	}
	slices.SortFunc(sum.People, func(a, b *PersonBalance) int {
		return cmp.Or(cmp.Compare(max(b.Net, -b.Net), max(a.Net, -a.Net)),
			strings.Compare(strings.ToLower(a.Name), strings.ToLower(b.Name)))
	})
	return sum, nil
}
