package server

import (
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"strconv"

	"github.com/greboid/splitty/internal/auth"
	"github.com/greboid/splitty/internal/render"
	"github.com/greboid/splitty/internal/user"
)

type adminPage struct {
	render.Common
	Stats    user.Stats
	Accounts []user.Account
	SelfID   int64
	Driver   string
}

func (s *Server) adminPage(w http.ResponseWriter, r *http.Request) {
	s.renderAdmin(w, r, func(*render.Common) {})
}

// renderAdmin renders the admin page; edit adjusts the common fields, such as
// to show a reset link that must not go in a redirect URL.
func (s *Server) renderAdmin(w http.ResponseWriter, r *http.Request, edit func(*render.Common)) {
	u := auth.UserFrom(r)
	page := adminPage{SelfID: u.ID, Driver: s.Driver}
	var err error
	if page.Stats, err = s.Users.Stats(); err == nil {
		page.Accounts, err = s.Users.Accounts()
	}
	if err != nil {
		slog.Error("admin page", "error", err)
		http.Error(w, "database error", http.StatusInternalServerError)
		return
	}
	page.Common = s.Render.CommonFrom(r, &render.User{Name: u.Name, IsGuest: u.IsGuest})
	edit(&page.Common)
	s.Render.Render(w, http.StatusOK, "admin.html", page)
}

// adminAction serves POST /admin/users/{id}/{action}.
func (s *Server) adminAction(w http.ResponseWriter, r *http.Request) {
	self := auth.UserFrom(r)
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil {
		http.NotFound(w, r)
		return
	}
	target, err := s.Users.ByID(id)
	if errors.Is(err, user.ErrNotFound) || err == nil && target.IsGuest {
		http.NotFound(w, r)
		return
	}
	if err != nil {
		slog.Error("admin target", "error", err)
		http.Error(w, "database error", http.StatusInternalServerError)
		return
	}
	action := r.PathValue("action")
	// Admins can't lock themselves out, which also keeps one admin around.
	if id == self.ID && action != "reset" {
		render.RedirectFlash(w, r, "/admin", "You can't change your own access. Ask another admin.")
		return
	}

	var flash string
	switch action {
	case "promote":
		err, flash = s.Users.SetAdmin(id, true), target.Name+" is now an admin."
	case "demote":
		err, flash = s.Users.SetAdmin(id, false), target.Name+" is no longer an admin."
	case "disable":
		err, flash = s.Users.SetDisabled(id, true), target.Name+" can no longer log in."
	case "enable":
		err, flash = s.Users.SetDisabled(id, false), target.Name+" can log in again."
	case "remove":
		err, flash = s.Users.RemoveAccount(id), target.Name+"'s account was removed. They stay on existing expenses as a guest."
	case "reset":
		if target.DisabledAt.Valid {
			render.RedirectFlash(w, r, "/admin", "Turn the account back on before sending a reset link.")
			return
		}
		token, err := s.AuthH.Resets.Create(id)
		if err != nil {
			slog.Error("admin reset", "error", err)
			http.Error(w, "database error", http.StatusInternalServerError)
			return
		}
		slog.Info("admin created reset link", "admin", self.ID, "user", id)
		s.renderAdmin(w, r, func(c *render.Common) {
			c.Flash = fmt.Sprintf("Send this link to %s. It sets a new password once and works for %.0f hours.",
				target.Name, auth.ResetLifetime.Hours())
			c.FlashKind = "ok"
			c.InviteLink = render.BaseURL(r) + "/reset/" + token
		})
		return
	default:
		http.NotFound(w, r)
		return
	}
	if err != nil {
		slog.Error("admin action", "action", action, "error", err)
		http.Error(w, "database error", http.StatusInternalServerError)
		return
	}
	slog.Info("admin action", "action", action, "admin", self.ID, "user", id)
	render.RedirectFlash(w, r, "/admin", flash)
}
