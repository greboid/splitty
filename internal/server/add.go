package server

import (
	"log/slog"
	"net/http"

	"github.com/greboid/splitty/internal/auth"
	"github.com/greboid/splitty/internal/render"
	"github.com/greboid/splitty/internal/user"
)

type addPage struct {
	render.Common
	Shared bool // arrived from the share target with a receipt image
	AddTo  []addTarget
}

// addExpense serves GET /add, the "where does this expense go?" picker used
// by the home-screen shortcut and the share target.
func (s *Server) addExpense(w http.ResponseWriter, r *http.Request) {
	u := auth.UserFrom(r)
	targets, err := s.addTargets(u)
	if err != nil {
		slog.Error("add targets", "error", err)
		http.Error(w, "database error", http.StatusInternalServerError)
		return
	}
	page := addPage{Shared: r.URL.Query().Get("shared") != "", AddTo: targets,
		Common: s.Render.CommonFrom(r, &render.User{Name: u.Name, IsGuest: u.IsGuest})}
	// With one choice there is nothing to pick, unless a shared receipt
	// needs the page's "scanning is off" warning.
	if len(targets) == 1 && (!page.Shared || page.ScanEnabled) {
		http.Redirect(w, r, targets[0].URL, http.StatusSeeOther)
		return
	}
	s.Render.Render(w, http.StatusOK, "add.html", page)
}

// addTargets lists the ledgers the user can add expenses to: unarchived
// groups, then direct ledgers with friends.
func (s *Server) addTargets(u *user.User) ([]addTarget, error) {
	var out []addTarget
	groups, err := s.Groups.ForUser(u.ID)
	if err != nil {
		return nil, err
	}
	for _, g := range groups {
		if !g.Archived {
			out = append(out, addTarget{Name: g.Name, URL: newExpenseURL(g.ID)})
		}
	}
	friends, err := s.Groups.Friends(u.ID)
	if err != nil {
		return nil, err
	}
	for _, f := range friends {
		g, err := s.Groups.DirectBetween(u.ID, f.ID)
		if err != nil {
			return nil, err
		}
		out = append(out, addTarget{Name: f.Name, URL: newExpenseURL(g.ID)})
	}
	return out, nil
}
