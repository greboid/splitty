package server

import (
	"cmp"
	"fmt"
	"log/slog"
	"net/http"
	"slices"
	"strings"

	"github.com/greboid/splitty/internal/activity"
	"github.com/greboid/splitty/internal/auth"
	"github.com/greboid/splitty/internal/balance"
	"github.com/greboid/splitty/internal/group"
	"github.com/greboid/splitty/internal/render"
	"github.com/greboid/splitty/internal/user"
)

// All amounts are from the user's side: positive means they are owed.
type dashboardPage struct {
	render.Common
	Empty    bool // nothing to show yet: no groups and no friends
	Net      int64
	YouOwe   int64
	OwedYou  int64
	People   []*personBalance
	Groups   []groupBalance
	AddTo    []addTarget
	Drafts   []draftSummary
	Activity []activity.Entry
}

// personBalance nets one person's debts across every ledger shared with them.
type personBalance struct {
	Name    string
	Net     int64
	Ledgers []ledgerBalance
}

type ledgerBalance struct {
	Name      string
	URL       string
	SettleURL string
	Net       int64
}

type groupBalance struct {
	ID   int64
	Name string
	Net  int64
}

type addTarget struct {
	Name string
	URL  string
}

type draftSummary struct {
	ID          string
	Description string
	GroupName   string
}

func (s *Server) dashboard(w http.ResponseWriter, r *http.Request) {
	u := auth.UserFrom(r)
	page, err := s.buildDashboard(u)
	if err != nil {
		slog.Error("dashboard", "error", err)
		http.Error(w, "database error", http.StatusInternalServerError)
		return
	}
	page.Common = s.Render.CommonFrom(r, &render.User{Name: u.Name, IsGuest: u.IsGuest})
	s.Render.Render(w, http.StatusOK, "dashboard.html", page)
}

func (s *Server) buildDashboard(u *user.User) (*dashboardPage, error) {
	page := &dashboardPage{}
	people := map[int64]*personBalance{}

	// addLedger folds one ledger into the per-person balances, using the same
	// simplified debts its own page suggests settling.
	addLedger := func(groupID int64, label string, names map[int64]string) (int64, error) {
		rows, err := s.Expenses.BalanceRows(groupID)
		if err != nil {
			return 0, err
		}
		net := map[int64]int64{}
		for _, br := range rows {
			net[br.UserID] += br.Paid - br.Owed
		}
		for _, d := range balance.SimplifyNets(net) {
			other, amount := d.From, d.Amount
			switch u.ID {
			case d.To:
			case d.From:
				other, amount = d.To, -d.Amount
			default:
				continue
			}
			p := people[other]
			if p == nil {
				p = &personBalance{Name: names[other]}
				people[other] = p
			}
			p.Net += amount
			p.Ledgers = append(p.Ledgers, ledgerBalance{
				Name: label, URL: fmt.Sprintf("/groups/%d", groupID),
				SettleURL: group.SettleURL(groupID, d), Net: amount,
			})
		}
		return net[u.ID], nil
	}

	groups, err := s.Groups.ForUser(u.ID)
	if err != nil {
		return nil, err
	}
	for _, g := range groups {
		members, err := s.Expenses.People(g.ID)
		if err != nil {
			return nil, err
		}
		names := map[int64]string{}
		for _, m := range members {
			names[m.ID] = m.Name
		}
		net, err := addLedger(g.ID, g.Name, names)
		if err != nil {
			return nil, err
		}
		if g.Archived {
			continue // its balances still count above
		}
		page.Groups = append(page.Groups, groupBalance{ID: g.ID, Name: g.Name, Net: net})
		page.AddTo = append(page.AddTo, addTarget{Name: g.Name, URL: newExpenseURL(g.ID)})
	}

	friends, err := s.Groups.Friends(u.ID)
	if err != nil {
		return nil, err
	}
	page.Empty = len(groups) == 0 && len(friends) == 0
	for _, f := range friends {
		g, err := s.Groups.DirectBetween(u.ID, f.ID)
		if err != nil {
			return nil, err
		}
		if _, err := addLedger(g.ID, "Direct", map[int64]string{f.ID: f.Name}); err != nil {
			return nil, err
		}
		page.AddTo = append(page.AddTo, addTarget{Name: f.Name, URL: newExpenseURL(g.ID)})
	}

	for _, p := range people {
		page.People = append(page.People, p)
		page.Net += p.Net
		if p.Net < 0 {
			page.YouOwe -= p.Net
		} else {
			page.OwedYou += p.Net
		}
	}
	slices.SortFunc(page.People, func(a, b *personBalance) int {
		return cmp.Or(cmp.Compare(max(b.Net, -b.Net), max(a.Net, -a.Net)),
			strings.Compare(strings.ToLower(a.Name), strings.ToLower(b.Name)))
	})

	if page.Drafts, err = s.draftSummaries(u.ID); err != nil {
		return nil, err
	}
	page.Activity, err = s.Activity.ForUser(u.ID, 10)
	return page, err
}

func (s *Server) draftSummaries(userID int64) ([]draftSummary, error) {
	drafts, err := s.Expenses.DraftsForUser(userID)
	if err != nil {
		return nil, err
	}
	var out []draftSummary
	for _, d := range drafts {
		name, err := s.Expenses.GroupName(d.GroupID, userID)
		if err != nil {
			return nil, err
		}
		out = append(out, draftSummary{ID: d.ID, Description: d.Description(), GroupName: name})
	}
	return out, nil
}

func newExpenseURL(groupID int64) string { return fmt.Sprintf("/groups/%d/expenses/new", groupID) }
