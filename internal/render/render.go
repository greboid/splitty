// Package render loads the html/template set from the embedded web FS (or a
// developer-supplied override directory) and renders named pages inside the
// shared layout.
//
// Each page template is compiled together with layout.html and the shared
// partials (_*.html) into its own template set, so pages can freely define
// "title", "content" and "scripts" blocks that override the layout's block
// defaults.
package render

import (
	"context"
	"fmt"
	"html/template"
	"io/fs"
	"log/slog"
	"maps"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"
)

// NavGroup and NavFriend are the minimal views of the user's groups and
// friends shown in the sidebar.
type NavGroup struct {
	ID   int64
	Name string
	Net  int64 // the user's balance; positive means they are owed
}

type NavFriend struct {
	ID      int64
	Name    string
	IsGuest bool
	Net     int64
}

// Nav carries the sidebar lists for one request.
type Nav struct {
	Groups     []NavGroup
	Friends    []NavFriend
	NotFriends []string // labels of people to suggest when adding a friend
	IsAdmin    bool     // shows the admin link
}

// navCtxKey is the context key under which the nav middleware attaches the
// sidebar data to authenticated requests.
type navCtxKey struct{}

// WithNav returns ctx carrying the sidebar data for the request.
func WithNav(ctx context.Context, nav Nav) context.Context {
	return context.WithValue(ctx, navCtxKey{}, nav)
}

// Common is embedded in every page's data struct so all templates can rely
// on these fields.
type Common struct {
	CurrentUser User
	LoggedIn    bool
	Currency    string
	Symbol      string
	Numbers     NumberFormat
	ScanEnabled bool
	Path        string
	Flash       string
	FlashKind   string // "ok" or "error"
	InviteLink  string // a just-created invite link to show with the flash
	UndoDelete  int64  // a just-deleted expense the flash offers to restore
	// SecureCookies lets the sign-in pages warn that plain HTTP won't work.
	SecureCookies bool
	PushEnabled   bool   // asks the device to register for notifications
	Nav           Nav    // sidebar lists; empty on anonymous pages
	Version       string // VCS revision of the running binary; empty if unknown
}

func (c Common) numbers() NumberFormat { return c.Numbers }

// User is the minimal view of the logged-in user needed by templates.
type User struct {
	Name    string
	IsGuest bool
}

type localPage struct {
	name    string
	numbers NumberFormat
}

// Renderer holds one compiled template set per page plus app-wide settings.
type Renderer struct {
	SecureCookies bool // set by main from -cookie-secure
	PushEnabled   bool // set by main when APNs is configured

	pages       map[string]*template.Template // never executed, so they can be cloned
	mu          sync.Mutex
	local       map[localPage]*template.Template
	currency    string
	symbol      string
	scanEnabled bool
	version     string
}

// New parses layout.html, all partials (_*.html) and each page (*.html) into
// per-page template sets. assetVersion, when non-empty, is appended to
// /static URLs via the "static" template func so browsers can cache assets
// immutably and still pick up new versions after a rebuild. version, when
// non-empty, is shown at the bottom of the sidebar.
func New(fsys fs.FS, currency, symbol string, scanEnabled bool, assetVersion, version string) (*Renderer, error) {
	funcs := template.FuncMap{
		"abs":       func(v int64) int64 { return max(v, -v) },
		"list":      func(items ...string) []string { return items },
		"join":      strings.Join,
		"hasPrefix": strings.HasPrefix,
		"title":     capitalize,
		"dateFmt":   formatDate,
		"dayMonth":  formatDay,
		"datetime":  formatDateTime,
		"static": func(p string) string {
			if assetVersion == "" {
				return "/static" + p
			}
			return "/static" + p + "?v=" + assetVersion
		},
	}
	r := &Renderer{
		pages:       map[string]*template.Template{},
		local:       map[localPage]*template.Template{},
		currency:    currency,
		symbol:      symbol,
		scanEnabled: scanEnabled,
		version:     version,
	}

	// Placeholders for parsing; page swaps in the reader's.
	maps.Copy(funcs, r.amountFuncs(NumberFormat{}))

	pages, err := fs.Glob(fsys, "*.html")
	if err != nil {
		return nil, err
	}
	var shared []string
	for _, p := range pages {
		if p == "layout.html" || (len(p) > 0 && p[0] == '_') {
			shared = append(shared, p)
		}
	}
	for _, page := range pages {
		if page == "layout.html" || (len(page) > 0 && page[0] == '_') {
			continue
		}
		files := append([]string{"layout.html"}, shared...)
		files = append(files, page)
		t, err := template.New("layout.html").Funcs(funcs).ParseFS(fsys, files...)
		if err != nil {
			return nil, fmt.Errorf("parse %s: %w", page, err)
		}
		r.pages[page] = t
	}
	return r, nil
}

// Symbol is the install-wide currency symbol.
func (r *Renderer) Symbol() string { return r.symbol }

// CommonFrom builds the common template fields for a request. currentUser is
// nil on anonymous pages (login, setup, invite).
func (r *Renderer) CommonFrom(req *http.Request, currentUser *User) Common {
	c := Common{
		Currency:    r.currency,
		Symbol:      r.symbol,
		Numbers:     numberFormat(req.Header.Get("Accept-Language")),
		ScanEnabled: r.scanEnabled,
		Path:        req.URL.Path,
		Version:     r.version,

		SecureCookies: r.SecureCookies,
		PushEnabled:   r.PushEnabled,
	}
	if currentUser != nil {
		c.CurrentUser = *currentUser
		c.LoggedIn = true
	}
	if nav, ok := req.Context().Value(navCtxKey{}).(Nav); ok {
		c.Nav = nav
	}
	c.Flash = req.URL.Query().Get("flash")
	c.FlashKind = req.URL.Query().Get("flash-kind")
	if c.FlashKind != "error" {
		c.FlashKind = "ok"
	}
	if token := req.URL.Query().Get("invite"); inviteTokenRe.MatchString(token) {
		c.InviteLink = BaseURL(req) + "/invite/" + token
	}
	c.UndoDelete, _ = strconv.ParseInt(req.URL.Query().Get("undo"), 10, 64)
	return c
}

var inviteTokenRe = regexp.MustCompile(`^[0-9a-f]{64}$`)

// RedirectFlash redirects to a page that shows a message.
func RedirectFlash(w http.ResponseWriter, r *http.Request, path, flash string) {
	http.Redirect(w, r, path+"?"+url.Values{"flash": {flash}}.Encode(), http.StatusSeeOther)
}

// RedirectDeleted redirects to a page that offers to restore an expense.
func RedirectDeleted(w http.ResponseWriter, r *http.Request, path, flash string, expenseID int64) {
	q := url.Values{"flash": {flash}, "undo": {strconv.FormatInt(expenseID, 10)}}
	http.Redirect(w, r, path+"?"+q.Encode(), http.StatusSeeOther)
}

// RedirectInvite redirects to a page that shows a new invite link. Only the
// token's hash is stored, so this is the one time the link can be shown.
func RedirectInvite(w http.ResponseWriter, r *http.Request, path, email, token string) {
	q := url.Values{
		"flash":  {"Invite link for " + email + ". Send it to them yourself: it won't be shown again."},
		"invite": {token},
	}
	http.Redirect(w, r, path+"?"+q.Encode(), http.StatusSeeOther)
}

// BaseURL is the site's address as the browser reached it.
func BaseURL(r *http.Request) string {
	scheme := "https"
	if r.TLS == nil {
		scheme = "http"
	}
	if fwd := r.Header.Get("X-Forwarded-Proto"); fwd != "" {
		scheme = fwd
	}
	return scheme + "://" + r.Host
}

// amountFuncs are the template functions that depend on the reader's locale.
func (r *Renderer) amountFuncs(n NumberFormat) template.FuncMap {
	plus := func(v int64) string {
		if v > 0 {
			return "+"
		}
		return ""
	}
	stored := amountRe(r.symbol)
	return template.FuncMap{
		"money":       func(v int64) string { return n.format(v, r.symbol) },
		"moneySigned": func(v int64) string { return plus(v) + n.format(v, r.symbol) },
		// signed and amount are for columns of figures, which leave the currency out.
		"signed":       func(v int64) string { return plus(v) + n.format(v, "") },
		"amount":       func(v int64) string { return n.format(v, "") },
		"localAmounts": func(text string) string { return n.reformat(stored, r.symbol, text) },
	}
}

// page returns the named page's templates for a number format. There are few
// distinct formats, so each one's set is kept.
func (r *Renderer) page(name string, n NumberFormat) (*template.Template, error) {
	base, ok := r.pages[name]
	if !ok {
		return nil, fmt.Errorf("unknown template %q", name)
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	key := localPage{name, n}
	if t, ok := r.local[key]; ok {
		return t, nil
	}
	t, err := base.Clone()
	if err != nil {
		return nil, err
	}
	r.local[key] = t.Funcs(r.amountFuncs(n))
	return t, nil
}

// Render writes the named page (e.g. "dashboard.html") wrapped in the
// layout. data must include render.Common (usually via struct embedding).
func (r *Renderer) Render(w http.ResponseWriter, status int, name string, data any) {
	numbers := numberFormat("")
	if d, ok := data.(interface{ numbers() NumberFormat }); ok {
		numbers = d.numbers()
	}
	t, err := r.page(name, numbers)
	if err != nil {
		slog.Error("load template", "template", name, "error", err)
		http.Error(w, "template not found", http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(status)
	if err := t.ExecuteTemplate(w, "layout.html", data); err != nil {
		slog.Error("render template", "template", name, "error", err)
	}
}

// Pages reports the set of compiled page names (used by tests).
func (r *Renderer) Pages() []string {
	out := make([]string, 0, len(r.pages))
	for k := range r.pages {
		out = append(out, k)
	}
	return out
}

func capitalize(s string) string {
	if s == "" {
		return s
	}
	return strings.ToUpper(s[:1]) + s[1:]
}

func formatDate(v any) string {
	switch t := v.(type) {
	case string:
		if d, err := time.Parse("2006-01-02", t); err == nil {
			return d.Format("2 Jan 2006")
		}
		return t
	case time.Time:
		return t.Format("2 Jan 2006")
	}
	return fmt.Sprint(v)
}

// formatDay leaves the year out when it is the current one.
func formatDay(date string) string {
	d, err := time.Parse(time.DateOnly, date)
	if err != nil {
		return date
	}
	if d.Year() == time.Now().Year() {
		return d.Format("2 Jan")
	}
	return d.Format("2 Jan 2006")
}

func formatDateTime(v any) string {
	switch t := v.(type) {
	case time.Time:
		return t.Format("2 Jan 2006, 15:04")
	case string:
		if d, err := time.Parse(time.RFC3339, t); err == nil {
			return d.Format("2 Jan 2006, 15:04")
		}
		return t
	}
	return fmt.Sprint(v)
}
