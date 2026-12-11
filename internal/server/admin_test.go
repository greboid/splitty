package server

import (
	"database/sql"
	"html"
	"io"
	"maps"
	"net/http"
	"net/http/cookiejar"
	"regexp"
	"strings"
	"testing"

	"github.com/greboid/splitty/internal/auth"
)

// createLogin plants a full account that can log in with password123.
func (a *app) createLogin(t *testing.T, name, email string) int64 {
	t.Helper()
	hash, err := auth.HashPassword("password123")
	if err != nil {
		t.Fatal(err)
	}
	var id int64
	if err := a.db.QueryRow(`INSERT INTO users (name, email, password_hash) VALUES (?, ?, ?) RETURNING id`,
		name, email, hash).Scan(&id); err != nil {
		t.Fatal(err)
	}
	return id
}

// otherClient is the same app seen from a second browser.
func (a *app) otherClient() *app {
	b := *a
	jar, _ := cookiejar.New(nil)
	b.client = &http.Client{Jar: jar, CheckRedirect: a.client.CheckRedirect}
	return &b
}

func TestAdminAccess(t *testing.T) {
	a := newApp(t)
	a.setupUser(t, "Alice", "alice@example.com", "password123")
	bobID := a.createLogin(t, "Bob", "bob@example.com")
	bob := a.otherClient()
	bob.loginAs(t, bobID)

	code, body := a.get(t, "/admin")
	if code != 200 || !strings.Contains(body, "bob@example.com") || !strings.Contains(body, `href="/admin"`) {
		t.Fatalf("admin page for setup account: %d", code)
	}
	if code, _ := bob.get(t, "/admin"); code != 404 {
		t.Fatalf("admin page for non-admin: %d, want 404", code)
	}
	if _, body := bob.get(t, "/"); strings.Contains(body, `href="/admin"`) {
		t.Error("non-admin sees the admin link")
	}
	if resp := bob.post(t, "/admin/users/1/disable", ""); resp.StatusCode != 404 {
		t.Fatalf("non-admin action: %d, want 404", resp.StatusCode)
	}

	a.postOK(t, "/admin/users/2/promote", "")
	if code, _ := bob.get(t, "/admin"); code != 200 {
		t.Fatalf("promoted admin: %d", code)
	}
	a.postOK(t, "/admin/users/2/demote", "")
	if code, _ := bob.get(t, "/admin"); code != 404 {
		t.Fatalf("demoted admin: %d, want 404", code)
	}

	// No admin can lock themselves out.
	for _, action := range []string{"demote", "disable", "remove"} {
		a.postOK(t, "/admin/users/1/"+action, "")
	}
	if code, _ := a.get(t, "/admin"); code != 200 {
		t.Fatalf("admin after self-actions: %d", code)
	}
}

func TestAdminDisableAndRemove(t *testing.T) {
	a := newApp(t)
	a.setupUser(t, "Alice", "alice@example.com", "password123")
	bobID := a.createLogin(t, "Bob", "bob@example.com")
	bob := a.otherClient()
	bob.loginAs(t, bobID)

	a.postOK(t, "/groups", "name=Flat")
	a.postOK(t, "/groups/1/members", "identity=bob@example.com")
	draft := a.openDraft(t, 1)
	a.postOK(t, draft+"/submit", "description=Milk&date=2026-08-30&split_mode=even&payer_id_0=1&payer_amount_0=10.00&participant_1=on&participant_2=on")
	before := a.nets(t, 1)

	login := func() int {
		return bob.post(t, "/login", "email=bob@example.com&password=password123").StatusCode
	}

	a.postOK(t, "/admin/users/2/disable", "")
	if resp := bob.get2(t, "/"); resp.StatusCode != http.StatusSeeOther {
		t.Fatalf("disabled account kept its session: %d", resp.StatusCode)
	}
	if code := login(); code != http.StatusForbidden {
		t.Fatalf("disabled login: %d, want 403", code)
	}
	a.postOK(t, "/admin/users/2/enable", "")
	if code := login(); code != http.StatusSeeOther {
		t.Fatalf("re-enabled login: %d, want 303", code)
	}

	// The reset link is shown, not put in a redirect, and works.
	resp := a.post(t, "/admin/users/2/reset", "")
	if resp.StatusCode != 200 {
		t.Fatalf("reset: %d", resp.StatusCode)
	}
	_, page := a.get(t, "/admin") // the plain page carries no link
	if strings.Contains(page, "/reset/") {
		t.Error("admin page shows a reset link without a request")
	}

	a.postOK(t, "/admin/users/2/remove", "")
	var isGuest bool
	var email sql.NullString
	if err := a.db.QueryRow(`SELECT is_guest, email FROM users WHERE id = 2`).Scan(&isGuest, &email); err != nil {
		t.Fatal(err)
	}
	if !isGuest || email.Valid {
		t.Errorf("removed account: guest=%v email=%v", isGuest, email)
	}
	if code := login(); code != http.StatusUnprocessableEntity {
		t.Fatalf("removed login: %d, want 422", code)
	}
	if after := a.nets(t, 1); !maps.Equal(after, before) || after[bobID] != -500 {
		t.Errorf("balances after removal: %v, before %v", after, before)
	}
	if code, _ := a.get(t, "/admin/users/2/reset"); code != 404 && code != 405 {
		t.Errorf("GET admin action: %d", code)
	}
	if resp := a.post(t, "/admin/users/2/disable", ""); resp.StatusCode != 404 {
		t.Errorf("action on a guest: %d, want 404", resp.StatusCode)
	}
}

func TestAdminResetLink(t *testing.T) {
	a := newApp(t)
	a.setupUser(t, "Alice", "alice@example.com", "password123")
	a.createLogin(t, "Bob", "bob@example.com")

	req, _ := http.NewRequest(http.MethodPost, a.srv.URL+"/admin/users/2/reset", nil)
	req.Header.Set("Sec-Fetch-Site", "same-origin")
	resp, err := a.client.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(resp.Body)
	m := regexp.MustCompile(`/reset/([0-9a-f]+)`).FindStringSubmatch(html.UnescapeString(string(body)))
	if m == nil {
		t.Fatal("no reset link on the page")
	}
	if code, _ := a.otherClient().get(t, "/reset/"+m[1]); code != 200 {
		t.Fatalf("reset link: %d", code)
	}
}
