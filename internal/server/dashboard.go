package server

import (
	"fmt"
	"log/slog"
	"net/http"

	"github.com/greboid/splitty/internal/auth"
	"github.com/greboid/splitty/internal/expense"
	"github.com/greboid/splitty/internal/group"
	"github.com/greboid/splitty/internal/render"
	"github.com/greboid/splitty/internal/user"
)

// All amounts are from the user's side: positive means they are owed.
type dashboardPage struct {
	render.Common
	Empty   bool // nothing to show yet: no groups and no friends
	Net     int64
	YouOwe  int64
	OwedYou int64
	People  []*group.PersonBalance
	AddTo   []addTarget
	Drafts  []draftSummary
	Recent  []expense.Recent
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
	sum, err := s.groupService().Balances(u.ID)
	if err != nil {
		return nil, err
	}
	page := &dashboardPage{
		Empty:   sum.Ledgers == 0,
		Net:     sum.Net,
		YouOwe:  sum.YouOwe,
		OwedYou: sum.OwedYou,
		People:  sum.People,
	}
	if page.AddTo, err = s.addTargets(u); err != nil {
		return nil, err
	}
	if page.Drafts, err = s.draftSummaries(u.ID); err != nil {
		return nil, err
	}
	page.Recent, err = s.Expenses.RecentForUser(u.ID, 8)
	return page, err
}

func (s *Server) groupService() *group.Service {
	return &group.Service{Store: s.Groups, Expenses: s.Expenses, Activity: s.Activity, Symbol: s.Render.Symbol()}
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
