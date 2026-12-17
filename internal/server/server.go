// Package server assembles the HTTP mux, the middleware chain and the
// pages that don't belong to a single domain package: the dashboard,
// friends (direct ledgers) and CSV export.
package server

import (
	"database/sql"
	"encoding/csv"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/greboid/splitty/internal/activity"
	"github.com/greboid/splitty/internal/auth"
	"github.com/greboid/splitty/internal/balance"
	"github.com/greboid/splitty/internal/config"
	"github.com/greboid/splitty/internal/expense"
	"github.com/greboid/splitty/internal/group"
	"github.com/greboid/splitty/internal/push"
	"github.com/greboid/splitty/internal/receipt"
	"github.com/greboid/splitty/internal/render"
	"github.com/greboid/splitty/internal/user"
	"github.com/greboid/splitty/web"
)

type Server struct {
	Cfg       config.Config
	Users     *user.Store
	Sessions  *auth.SessionStore
	AuthH     *auth.Handlers
	Invites   *auth.InviteStore
	Groups    *group.Store
	GroupH    *group.Handlers
	Expenses  *expense.Store
	ExpenseH  *expense.Handlers
	Activity  *activity.Store
	ActivityH *activity.Handler
	Render    *render.Renderer
	ReceiptH  *receipt.Handlers
	Push      *push.Service // nil when APNs isn't configured
	Driver    string        // database backend in use, shown to admins
}

// Handler builds the fully-wired http.Handler for the app.
func (s *Server) Handler() http.Handler {
	mux := http.NewServeMux()

	// Health check, no auth.
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/plain")
		w.Write([]byte("ok"))
	})

	// Anonymous pages (setup/login also bounce logged-in users away).
	mux.Handle("GET /setup", auth.RequireAnon(http.HandlerFunc(s.AuthH.Setup)))
	mux.Handle("POST /setup", auth.RequireAnon(http.HandlerFunc(s.AuthH.Setup)))
	mux.Handle("GET /login", http.HandlerFunc(s.AuthH.Login))
	mux.Handle("POST /login", http.HandlerFunc(s.AuthH.Login))
	mux.Handle("GET /invite/{token}", http.HandlerFunc(s.AuthH.Invite))
	mux.Handle("POST /invite/{token}", http.HandlerFunc(s.AuthH.Invite))

	mux.Handle("GET /reset/{token}", http.HandlerFunc(s.AuthH.ResetPassword))
	mux.Handle("POST /reset/{token}", http.HandlerFunc(s.AuthH.ResetPassword))

	// Static assets.
	mux.Handle("GET /static/", http.StripPrefix("/static/", s.staticHandler()))

	// PWA plumbing: the service worker must live at the site root to get
	// a "/" scope; the manifest tells Android/Chrome how to install the
	// app. Both are anonymous and always revalidated.
	mux.HandleFunc("GET /sw.js", func(w http.ResponseWriter, r *http.Request) {
		s.staticFile(w, "sw.js", "text/javascript; charset=utf-8")
	})
	mux.HandleFunc("GET /manifest.webmanifest", func(w http.ResponseWriter, r *http.Request) {
		s.staticFile(w, "manifest.webmanifest", "application/manifest+json")
	})
	// The share target is handled by the service worker; this only catches
	// a share that arrives before the worker is running.
	mux.HandleFunc("POST /share", func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, "/add?shared=1", http.StatusSeeOther)
	})

	// Authenticated app.
	authed := auth.RequireUser
	mux.Handle("GET /{$}", authed(http.HandlerFunc(s.dashboard)))
	mux.Handle("POST /logout", http.HandlerFunc(s.AuthH.Logout))
	mux.Handle("GET /account", authed(http.HandlerFunc(s.AuthH.Account)))
	mux.Handle("POST /account/name", authed(http.HandlerFunc(s.AuthH.UpdateName)))
	mux.Handle("POST /account/password", authed(http.HandlerFunc(s.AuthH.ChangePassword)))
	mux.Handle("GET /groups", authed(http.HandlerFunc(s.GroupH.List)))
	mux.Handle("POST /groups", authed(http.HandlerFunc(s.GroupH.Create)))
	mux.Handle("GET /groups/{id}", authed(http.HandlerFunc(s.GroupH.Detail)))
	mux.Handle("POST /groups/{id}/members", authed(http.HandlerFunc(s.GroupH.AddMember)))
	mux.Handle("POST /groups/{id}/invites/{invite}/renew", authed(http.HandlerFunc(s.GroupH.RenewInvite)))
	mux.Handle("POST /groups/{id}/invites/{invite}/revoke", authed(http.HandlerFunc(s.GroupH.RevokeInvite)))
	mux.Handle("POST /groups/{id}/settings", authed(http.HandlerFunc(s.GroupH.Settings)))
	mux.Handle("GET /groups/{id}/settings", authed(http.HandlerFunc(s.GroupH.SettingsPage)))
	mux.Handle("POST /groups/{id}/archive", authed(s.GroupH.Archive(true)))
	mux.Handle("POST /groups/{id}/unarchive", authed(s.GroupH.Archive(false)))
	mux.Handle("POST /groups/{id}/leave", authed(http.HandlerFunc(s.GroupH.Leave)))
	mux.Handle("POST /groups/{id}/delete", authed(http.HandlerFunc(s.GroupH.DeleteGroup)))
	mux.Handle("POST /groups/{id}/members/{user}/remove", authed(http.HandlerFunc(s.GroupH.RemoveMember)))
	mux.Handle("POST /guests/{id}/link", authed(http.HandlerFunc(s.linkGuest)))
	mux.Handle("POST /groups/{id}/settle", authed(http.HandlerFunc(s.GroupH.Settle)))
	mux.Handle("GET /groups/{id}/export.csv", authed(http.HandlerFunc(s.exportCSV)))
	mux.Handle("GET /groups/{id}/expenses/new", authed(http.HandlerFunc(s.ExpenseH.New)))
	mux.Handle("GET /drafts/{id}", authed(http.HandlerFunc(s.ExpenseH.ViewDraft)))
	mux.Handle("PUT /drafts/{id}", authed(http.HandlerFunc(s.ExpenseH.SaveDraftForm)))
	mux.Handle("POST /drafts/{id}/clear", authed(http.HandlerFunc(s.ExpenseH.ClearDraft)))
	mux.Handle("POST /drafts/{id}/discard", authed(http.HandlerFunc(s.ExpenseH.DiscardDraft)))
	mux.Handle("POST /drafts/{id}/submit", authed(http.HandlerFunc(s.ExpenseH.SubmitDraft)))
	mux.Handle("GET /expenses/{id}", authed(http.HandlerFunc(s.ExpenseH.Detail)))
	mux.Handle("GET /expenses/{id}/edit", authed(http.HandlerFunc(s.ExpenseH.Edit)))
	mux.Handle("POST /expenses/{id}/edit", authed(http.HandlerFunc(s.ExpenseH.Edit)))
	mux.Handle("POST /expenses/{id}/delete", authed(http.HandlerFunc(s.ExpenseH.Delete)))
	mux.Handle("POST /expenses/{id}/restore", authed(http.HandlerFunc(s.ExpenseH.Restore)))
	mux.Handle("GET /friends", authed(http.HandlerFunc(s.friendsList)))
	mux.Handle("POST /friends", authed(http.HandlerFunc(s.friendsAdd)))
	mux.Handle("GET /friends/{id}", authed(http.HandlerFunc(s.friendDetail)))
	mux.Handle("POST /friends/{id}", authed(http.HandlerFunc(s.friendOpen)))
	mux.Handle("POST /friends/{id}/invite", authed(http.HandlerFunc(s.friendInvite)))
	mux.Handle("POST /friends/{id}/invite/revoke", authed(http.HandlerFunc(s.friendInviteRevoke)))
	mux.Handle("GET /activity", authed(s.ActivityH))
	mux.Handle("GET /add", authed(http.HandlerFunc(s.addExpense)))

	if s.Push != nil {
		mux.Handle("POST /devices", authed(http.HandlerFunc(s.Push.Register)))
	}

	admin := func(h http.HandlerFunc) http.Handler { return authed(auth.RequireAdmin(h)) }
	mux.Handle("GET /admin", admin(s.adminPage))
	mux.Handle("POST /admin/users/{id}/{action}", admin(s.adminAction))
	mux.Handle("POST /receipts", authed(http.HandlerFunc(s.ReceiptH.Upload)))
	mux.Handle("POST /receipts/{file}/analyze", authed(http.HandlerFunc(s.ReceiptH.Analyze)))
	mux.Handle("GET /receipts/{file}", authed(http.HandlerFunc(s.ReceiptH.Serve)))

	return s.chain(mux)
}

// staticFile serves one file from the embedded static FS (or -static-dir in
// dev) with an explicit content type and no caching, so the browser always
// revalidates the service worker and manifest. The query string is ignored,
// which is what lets /sw.js?v=... bust worker updates per build.
func (s *Server) staticFile(w http.ResponseWriter, name, contentType string) {
	w.Header().Set("Content-Type", contentType)
	w.Header().Set("Cache-Control", "no-cache")
	var f fs.File
	var err error
	if s.Cfg.StaticDir != "" {
		f, err = os.Open(filepath.Join(s.Cfg.StaticDir, name))
	} else {
		f, err = web.Static().Open(name)
	}
	if err != nil {
		http.Error(w, "not found", http.StatusNotFound)
		return
	}
	defer f.Close()
	io.Copy(w, f)
}

// staticHandler serves assets from -static-dir when set (dev), else the
// embedded FS.
func (s *Server) staticHandler() http.Handler {
	if s.Cfg.StaticDir != "" {
		fs := http.FileServer(http.Dir(s.Cfg.StaticDir))
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Cache-Control", "no-store")
			fs.ServeHTTP(w, r)
		})
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// Immutable content: the embedded files never change for a binary.
		w.Header().Set("Cache-Control", "public, max-age=31536000, immutable")
		http.FileServerFS(web.Static()).ServeHTTP(w, r)
	})
}

// --- shared helpers -----------------------------------------------------------

// directPosition computes what a owes b and b owes a within one pair's
// ledger. Net is additive, so the flat share rows form one synthetic
// expense for the balance engine.
func directPosition(brows []expense.BalanceRow, a, b int64) (aOwesB, bOwesA int64) {
	var shares []balance.Share
	for _, br := range brows {
		shares = append(shares, balance.Share{UserID: br.UserID, Paid: br.Paid, Owed: br.Owed})
	}
	for _, d := range balance.Pairwise([]balance.Expense{{Shares: shares}}) {
		switch {
		case d.From == a && d.To == b:
			aOwesB += d.Amount
		case d.From == b && d.To == a:
			bOwesA += d.Amount
		}
	}
	return aOwesB, bOwesA
}

// --- friends ------------------------------------------------------------------

type friendRow struct {
	User    user.User
	YouOwe  int64
	OwesYou int64
}

func (s *Server) friendsList(w http.ResponseWriter, r *http.Request) {
	u := auth.UserFrom(r)
	friends, err := s.Groups.Friends(u.ID)
	if err != nil {
		slog.Error("friends list", "error", err)
		http.Error(w, "database error", http.StatusInternalServerError)
		return
	}
	var rows []friendRow
	for _, f := range friends {
		row := friendRow{User: f}
		if g, err := s.Groups.DirectBetween(u.ID, f.ID); err == nil {
			if brows, err := s.Expenses.BalanceRows(g.ID); err == nil {
				row.YouOwe, row.OwesYou = directPosition(brows, u.ID, f.ID)
			}
		}
		rows = append(rows, row)
	}
	s.Render.Render(w, http.StatusOK, "friends.html", struct {
		render.Common
		Friends []friendRow
	}{Common: s.Render.CommonFrom(r, &render.User{Name: u.Name, IsGuest: u.IsGuest}), Friends: rows})
}

func (s *Server) friendDetail(w http.ResponseWriter, r *http.Request) {
	u := auth.UserFrom(r)
	friendID, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil || friendID == u.ID {
		http.Redirect(w, r, "/friends", http.StatusSeeOther)
		return
	}
	// Only existing friends: anything more would let any user look up everyone
	// on the instance by counting through ids.
	g, err := s.Groups.FindDirect(u.ID, friendID)
	if errors.Is(err, group.ErrNotFound) {
		s.notFound(w, r)
		return
	}
	if err != nil {
		slog.Error("direct ledger", "error", err)
		http.Error(w, "database error", http.StatusInternalServerError)
		return
	}
	friend, err := s.Users.ByID(friendID)
	if err != nil {
		slog.Error("load friend", "error", err)
		http.Error(w, "database error", http.StatusInternalServerError)
		return
	}
	expenses, err := s.Expenses.ListForGroup(g.ID)
	if err != nil {
		slog.Error("friend expenses", "error", err)
		http.Error(w, "database error", http.StatusInternalServerError)
		return
	}
	bexp := group.BalanceExpenses(expenses)
	var youOwe, owesYou int64
	for _, d := range balance.Pairwise(bexp) {
		if d.From == u.ID && d.To == friendID {
			youOwe = d.Amount
		}
		if d.From == friendID && d.To == u.ID {
			owesYou = d.Amount
		}
	}

	names := map[int64]string{u.ID: u.Name, friend.ID: friend.Name}
	debts := balance.Simplify(bexp)

	var invite *auth.Invite
	if friend.IsGuest && friend.Email != "" {
		inv, found, err := s.Invites.PendingForFriend(friend.Email, u.ID)
		if err != nil {
			slog.Error("friend invite", "error", err)
		} else if found {
			invite = &inv
		}
	}

	s.Render.Render(w, http.StatusOK, "friend.html", struct {
		render.Common
		Friend    user.User
		GroupID   int64
		YouOwe    int64
		OwesYou   int64
		Settle    group.SettleForm
		SettleURL string
		Link      group.LinkForm
		Invite    *auth.Invite // the user's pending invite for this friend
		Receipt   group.Receipt
		Activity  []activity.Entry
	}{
		Common:  s.Render.CommonFrom(r, &render.User{Name: u.Name, IsGuest: u.IsGuest}),
		Friend:  friend,
		GroupID: g.ID,
		YouOwe:  youOwe,
		OwesYou: owesYou,
		Settle: group.NewSettleForm(g.ID, u.ID, []user.User{*u, friend},
			debts, r.URL.Query()),
		SettleURL: group.YourSettleURL(g.ID, u.ID, debts),
		Link:      group.LinkForm{GuestID: friend.ID, Name: friend.Name, Email: friend.Email},
		Invite:    invite,
		Receipt:   group.NewReceipt(expenses, names, u.ID, r.URL.Query().Has("all")),
		Activity:  s.groupActivity(g.ID),
	})
}

// friendOpen serves POST /friends/{id}: start a direct ledger with someone
// from a shared group, or open the existing one.
func (s *Server) friendOpen(w http.ResponseWriter, r *http.Request) {
	u := auth.UserFrom(r)
	friendID, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil || friendID == u.ID {
		s.notFound(w, r)
		return
	}
	shared, err := s.Groups.ShareGroup(u.ID, friendID)
	if err == nil && shared {
		_, err = s.Groups.DirectBetween(u.ID, friendID)
	}
	if err != nil {
		slog.Error("open direct ledger", "error", err)
		http.Error(w, "database error", http.StatusInternalServerError)
		return
	}
	// Without a shared group this only leads anywhere for existing friends.
	http.Redirect(w, r, fmt.Sprintf("/friends/%d", friendID), http.StatusSeeOther)
}

func (s *Server) groupActivity(groupID int64) []activity.Entry {
	entries, err := s.Activity.ForGroup(groupID, 30)
	if err != nil {
		slog.Error("activity", "error", err)
		return nil
	}
	return entries
}

// --- CSV export ---------------------------------------------------------------

// exportCSV serves GET /groups/{id}/export.csv in a Splitwise-like shape:
// one row per expense/payment, one paid+owed column pair per member.
func (s *Server) exportCSV(w http.ResponseWriter, r *http.Request) {
	u := auth.UserFrom(r)
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil {
		s.notFound(w, r)
		return
	}
	g, err := s.Groups.ByID(id)
	if err != nil {
		s.notFound(w, r)
		return
	}
	if ok, _ := s.Groups.IsMember(g.ID, u.ID); !ok {
		s.notFound(w, r)
		return
	}
	members, err := s.Expenses.People(g.ID)
	if err != nil {
		http.Error(w, "database error", http.StatusInternalServerError)
		return
	}
	expenses, err := s.Expenses.ListForGroup(g.ID)
	if err != nil {
		http.Error(w, "database error", http.StatusInternalServerError)
		return
	}

	name, err := s.Expenses.GroupName(g.ID, u.ID)
	if err != nil {
		http.Error(w, "database error", http.StatusInternalServerError)
		return
	}

	w.Header().Set("Content-Type", "text/csv; charset=utf-8")
	w.Header().Set("Content-Disposition",
		fmt.Sprintf(`attachment; filename="%s-export.csv"`, slugify(name)))
	w.Header().Set("Cache-Control", "no-store")

	cw := csv.NewWriter(w)
	header := []string{"Date", "Description", "Category", "Notes", "Currency"}
	for _, m := range members {
		header = append(header, m.Name+" paid", m.Name+" owed")
	}
	cw.Write(header)

	for _, e := range expenses {
		row := []string{e.Date, e.Description, e.Category, e.Notes, s.Cfg.Currency}
		for _, m := range members {
			var paid, owed string
			for _, sh := range e.Shares {
				if sh.UserID == m.ID {
					paid = formatMinor(sh.Paid)
					owed = formatMinor(sh.Owed)
				}
			}
			row = append(row, paid, owed)
		}
		cw.Write(row)
	}
	cw.Flush()
}

func formatMinor(v int64) string {
	sign := ""
	if v < 0 {
		sign = "-"
		v = -v
	}
	return fmt.Sprintf("%s%d.%02d", sign, v/100, v%100)
}

func slugify(s string) string {
	var b strings.Builder
	for _, r := range strings.ToLower(s) {
		switch {
		case r >= 'a' && r <= 'z' || r >= '0' && r <= '9':
			b.WriteRune(r)
		case r == ' ' || r == '-' || r == '_':
			b.WriteRune('-')
		}
	}
	if b.Len() == 0 {
		return "group"
	}
	return b.String()
}

func (s *Server) notFound(w http.ResponseWriter, r *http.Request) {
	s.Render.Render(w, http.StatusNotFound, "error.html", struct {
		render.Common
		Message string
	}{Common: s.Render.CommonFrom(r, nil), Message: "That page doesn't exist, or you don't have access to it."})
}

// friendsAdd serves POST /friends: resolve an identity to a user and open
// (or reuse) the direct ledger with them. An email that belongs to an
// account links straight away; an unknown email gets an invite link — the
// pending friend is created as an email-named placeholder that the invite
// upgrades in place once claimed. Anything else becomes a name-only guest.
func (s *Server) friendsAdd(w http.ResponseWriter, r *http.Request) {
	u := auth.UserFrom(r)
	ident := strings.TrimSpace(r.PostFormValue("identity"))
	if ident == "" {
		redirectFlash(w, r, "/friends", "Enter an email or name.", "error")
		return
	}

	known, isKnown, err := s.Groups.KnownPerson(u.ID, ident)
	if err != nil {
		slog.Error("known people", "error", err)
		http.Error(w, "database error", http.StatusInternalServerError)
		return
	}
	var friend user.User
	if isKnown {
		friend = known
	} else if strings.Contains(ident, "@") {
		email := strings.ToLower(ident)
		existing, err := s.Users.ByEmail(email)
		switch {
		case err == nil && existing.ID == u.ID:
			redirectFlash(w, r, "/friends", "That's your own email address.", "error")
			return
		case err == nil && !existing.IsGuest:
			friend = existing
		default:
			if err != nil && !errors.Is(err, user.ErrNotFound) {
				http.Error(w, "database error", http.StatusInternalServerError)
				return
			}
			s.inviteFriend(w, r, u, email)
			return
		}
	} else {
		guest, err := s.findOrCreateGuest(ident, u.ID)
		if err != nil {
			http.Error(w, "database error", http.StatusInternalServerError)
			return
		}
		friend = guest
	}

	if _, err := s.Groups.DirectBetween(u.ID, friend.ID); err != nil {
		slog.Error("direct ledger", "error", err)
		http.Error(w, "database error", http.StatusInternalServerError)
		return
	}
	http.Redirect(w, r, fmt.Sprintf("/friends/%d", friend.ID), http.StatusSeeOther)
}

// inviteFriend opens the ledger with a not-yet-registered email and shows an
// invite link for it. Re-adding the same email replaces the link (e.g. when
// the first one was lost) without duplicating the friend.
func (s *Server) inviteFriend(w http.ResponseWriter, r *http.Request, u *user.User, email string) {
	friend, err := s.findOrCreateInvitedGuest(email, u.ID)
	if err != nil {
		http.Error(w, "database error", http.StatusInternalServerError)
		return
	}
	ledger, err := s.Groups.DirectBetween(u.ID, friend.ID)
	if err != nil {
		slog.Error("direct ledger", "error", err)
		http.Error(w, "database error", http.StatusInternalServerError)
		return
	}
	if s.createFriendInvite(w, r, u, friend) {
		s.Activity.Append(ledger.ID, 0, u.ID, activity.MemberAdded, u.Name+" invited "+email)
	}
}

func (s *Server) replaceFriendInvite(email string, createdBy int64) (token string, err error) {
	if err := s.Invites.RevokeEmail(email, 0, createdBy); err != nil {
		return "", err
	}
	return s.Invites.Create(email, 0, createdBy)
}

// createFriendInvite replaces any earlier invite the user made for the friend
// and redirects to the friend page showing the new link.
func (s *Server) createFriendInvite(w http.ResponseWriter, r *http.Request, u *user.User, friend user.User) bool {
	token, err := s.replaceFriendInvite(friend.Email, u.ID)
	if err != nil {
		slog.Error("create friend invite", "error", err)
		http.Error(w, "database error", http.StatusInternalServerError)
		return false
	}
	render.RedirectInvite(w, r, fmt.Sprintf("/friends/%d", friend.ID), friend.Email, token)
	return true
}

// invitedFriend resolves the {id} of an invited friend who hasn't joined yet.
func (s *Server) invitedFriend(w http.ResponseWriter, r *http.Request, u *user.User) (user.User, bool) {
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil {
		s.notFound(w, r)
		return user.User{}, false
	}
	friends, err := s.Groups.Friends(u.ID)
	if err != nil {
		slog.Error("friend invite", "error", err)
		http.Error(w, "database error", http.StatusInternalServerError)
		return user.User{}, false
	}
	for _, f := range friends {
		if f.ID == id && f.IsGuest && f.Email != "" {
			return f, true
		}
	}
	s.notFound(w, r)
	return user.User{}, false
}

// friendInvite serves POST /friends/{id}/invite: a fresh link for a friend
// who hasn't joined yet.
func (s *Server) friendInvite(w http.ResponseWriter, r *http.Request) {
	u := auth.UserFrom(r)
	if friend, ok := s.invitedFriend(w, r, u); ok {
		s.createFriendInvite(w, r, u, friend)
	}
}

// friendInviteRevoke serves POST /friends/{id}/invite/revoke.
func (s *Server) friendInviteRevoke(w http.ResponseWriter, r *http.Request) {
	u := auth.UserFrom(r)
	friend, ok := s.invitedFriend(w, r, u)
	if !ok {
		return
	}
	if err := s.Invites.RevokeEmail(friend.Email, 0, u.ID); err != nil {
		slog.Error("revoke friend invite", "error", err)
		http.Error(w, "database error", http.StatusInternalServerError)
		return
	}
	redirectFlash(w, r, fmt.Sprintf("/friends/%d", friend.ID), "Invite revoked. The link no longer works.", "ok")
}

// findOrCreateInvitedGuest resolves the placeholder friend for an invited
// email, creating one named by the email if needed. Claiming the invite
// later upgrades this same row to a full account, keeping the ledger.
func (s *Server) findOrCreateInvitedGuest(email string, invitedBy int64) (user.User, error) {
	existing, err := s.Users.ByEmail(email)
	if err == nil {
		return existing, nil
	}
	if !errors.Is(err, user.ErrNotFound) {
		return user.User{}, err
	}
	g := user.User{Name: email, Email: email, IsGuest: true,
		InvitedBy: sql.NullInt64{Int64: invitedBy, Valid: true}}
	if err := s.Users.Create(&g); err != nil {
		return user.User{}, err
	}
	return g, nil
}

// findOrCreateGuest resolves a guest by name among the user's own friends and
// the guests they added, creating one if needed.
func (s *Server) findOrCreateGuest(name string, invitedBy int64) (user.User, error) {
	friends, err := s.Groups.Friends(invitedBy)
	if err != nil {
		return user.User{}, err
	}
	for _, f := range friends {
		if f.IsGuest && strings.EqualFold(f.Name, name) {
			return f, nil
		}
	}
	guest, found, err := s.Users.GuestByName(name, invitedBy)
	if err != nil {
		return user.User{}, err
	}
	if found {
		return guest, nil
	}
	g := user.User{Name: name, IsGuest: true,
		InvitedBy: sql.NullInt64{Int64: invitedBy, Valid: true}}
	if err := s.Users.Create(&g); err != nil {
		return user.User{}, err
	}
	return g, nil
}

// redirectFlash mirrors the auth/group helpers without an import cycle.
func redirectFlash(w http.ResponseWriter, r *http.Request, path, flash, kind string) {
	http.Redirect(w, r, path+"?flash="+url.QueryEscape(flash)+"&flash-kind="+kind, http.StatusSeeOther)
}
