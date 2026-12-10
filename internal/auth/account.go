package auth

// Handlers for the account page and for password reset links.

import (
	"errors"
	"log/slog"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/greboid/splitty/internal/render"
	"github.com/greboid/splitty/internal/user"
)

const minPasswordLength = 8

type accountData struct {
	render.Common
	Name          string
	Email         string
	NameError     string
	PasswordError string
}

func (h *Handlers) renderAccount(w http.ResponseWriter, r *http.Request, status int, d accountData) {
	u := UserFrom(r)
	d.Common = h.Render.CommonFrom(r, &render.User{Name: u.Name, IsGuest: u.IsGuest})
	d.Email = u.Email
	if d.NameError == "" {
		d.Name = u.Name
	}
	h.Render.Render(w, status, "account.html", d)
}

// Account serves GET /account.
func (h *Handlers) Account(w http.ResponseWriter, r *http.Request) {
	h.renderAccount(w, r, http.StatusOK, accountData{})
}

// UpdateName serves POST /account/name.
func (h *Handlers) UpdateName(w http.ResponseWriter, r *http.Request) {
	name := strings.TrimSpace(r.PostFormValue("name"))
	if name == "" {
		h.renderAccount(w, r, http.StatusUnprocessableEntity, accountData{NameError: "Please enter a name."})
		return
	}
	if err := h.Users.UpdateName(UserFrom(r).ID, name); err != nil {
		slog.Error("update name", "error", err)
		http.Error(w, "database error", http.StatusInternalServerError)
		return
	}
	redirectFlash(w, r, "/account", "Name saved.", "ok")
}

// ChangePassword serves POST /account/password. Every session ends, and the
// current browser gets a new one.
func (h *Handlers) ChangePassword(w http.ResponseWriter, r *http.Request) {
	u := UserFrom(r)
	fail := func(status int, msg string) {
		h.renderAccount(w, r, status, accountData{PasswordError: msg})
	}
	password := r.PostFormValue("password")
	if len(password) < minPasswordLength {
		fail(http.StatusUnprocessableEntity, "The new password must be at least 8 characters.")
		return
	}

	// Limited like logins, so a stolen session can't be used to guess the
	// password.
	key := "user:" + strconv.FormatInt(u.ID, 10)
	if wait, ok := h.logins.reserve(key, time.Now()); !ok {
		w.Header().Set("Retry-After", strconv.Itoa(int(wait.Seconds())+1))
		fail(http.StatusTooManyRequests, "Too many wrong passwords. Please try again in a few minutes.")
		return
	}
	if !VerifyPassword(u.PasswordHash, r.PostFormValue("current")) {
		fail(http.StatusUnprocessableEntity, "The current password is wrong.")
		return
	}
	h.logins.release(key)

	if h.setPassword(w, u.ID, password, "") != nil {
		return
	}
	redirectFlash(w, r, "/account", "Password changed. Other devices have been logged out.", "ok")
}

// setPassword stores the password and logs this browser in. On failure other
// than ErrResetInvalid it has already written the response.
func (h *Handlers) setPassword(w http.ResponseWriter, userID int64, password, token string) error {
	hash, err := HashPassword(password)
	if err == nil {
		err = h.Resets.SetPassword(userID, hash, token)
	}
	if err == nil {
		err = h.Sessions.Login(w, userID)
	}
	if err != nil && !errors.Is(err, ErrResetInvalid) {
		slog.Error("set password", "error", err)
		http.Error(w, "database error", http.StatusInternalServerError)
	}
	return err
}

type resetData struct {
	render.Common
	Invalid bool
	Email   string
	Error   string
}

// ResetPassword serves GET and POST /reset/{token}.
func (h *Handlers) ResetPassword(w http.ResponseWriter, r *http.Request) {
	token := r.PathValue("token")
	d := resetData{Common: h.Render.CommonFrom(r, nil)}
	invalid := func() {
		d.Invalid = true
		h.Render.Render(w, http.StatusGone, "reset.html", d)
	}

	var u user.User
	userID, err := h.Resets.UserID(token)
	if err == nil {
		u, err = h.Users.ByID(userID)
	}
	if errors.Is(err, ErrResetInvalid) {
		invalid()
		return
	}
	if err != nil {
		slog.Error("password reset", "error", err)
		http.Error(w, "database error", http.StatusInternalServerError)
		return
	}
	d.Email = u.Email

	if r.Method != http.MethodPost {
		h.Render.Render(w, http.StatusOK, "reset.html", d)
		return
	}
	password := r.PostFormValue("password")
	if len(password) < minPasswordLength {
		d.Error = "The password must be at least 8 characters."
		h.Render.Render(w, http.StatusUnprocessableEntity, "reset.html", d)
		return
	}
	if err := h.setPassword(w, userID, password, token); errors.Is(err, ErrResetInvalid) {
		invalid()
		return
	} else if err != nil {
		return
	}
	redirectFlash(w, r, "/", "Your password has been changed.", "ok")
}
