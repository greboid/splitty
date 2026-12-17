package server

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"encoding/pem"
	"net/http"
	"strings"
	"testing"

	"github.com/greboid/splitty/internal/push"
)

func withPush(t *testing.T) func(*Server) {
	return func(s *Server) {
		key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
		if err != nil {
			t.Fatal(err)
		}
		der, err := x509.MarshalPKCS8PrivateKey(key)
		if err != nil {
			t.Fatal(err)
		}
		s.Push, err = push.New(s.Users.DB, push.Config{
			Key:   string(pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: der})),
			KeyID: "key", TeamID: "team", Topic: "topic", Environment: "development",
		})
		if err != nil {
			t.Fatal(err)
		}
		s.Render.PushEnabled = true
	}
}

func TestPushDisabled(t *testing.T) {
	a := newApp(t)
	a.setupUser(t, "Alice", "alice@example.com", "password123")
	if _, body := a.get(t, "/"); strings.Contains(body, "data-push") {
		t.Error("the page offers push registration")
	}
	if resp := a.post(t, "/devices", "token="+strings.Repeat("ab", 32)); resp.StatusCode != http.StatusNotFound {
		t.Errorf("POST /devices: %d, want 404", resp.StatusCode)
	}
}

func TestPushRegistration(t *testing.T) {
	token := strings.Repeat("ab", 32)
	a := newApp(t, withPush(t))
	a.setupUser(t, "Alice", "alice@example.com", "password123")
	registered := func() int { return a.count(t, `SELECT COUNT(*) FROM push_devices`) }
	register := func() {
		t.Helper()
		if resp := a.post(t, "/devices", "token="+token); resp.StatusCode != http.StatusNoContent {
			t.Fatalf("POST /devices: %d, want 204", resp.StatusCode)
		}
		if n := registered(); n != 1 {
			t.Fatalf("%d devices, want 1", n)
		}
	}

	if _, body := a.get(t, "/"); !strings.Contains(body, " data-push>") {
		t.Error("the page doesn't offer push registration")
	}
	for _, bad := range []string{"", "../../x", "ABCD", strings.Repeat("a", 500)} {
		if resp := a.post(t, "/devices", "token="+bad); resp.StatusCode != http.StatusBadRequest {
			t.Errorf("token %q: %d, want 400", bad, resp.StatusCode)
		}
	}
	register()
	register()

	a.postOK(t, "/account/password", "current=password123&password=password456")
	if n := registered(); n != 0 {
		t.Errorf("%d devices after a password change", n)
	}
	register()

	a.postOK(t, "/logout", "")
	if n := registered(); n != 0 {
		t.Errorf("%d devices after logout", n)
	}
	if resp := a.post(t, "/devices", "token="+token); resp.StatusCode != http.StatusSeeOther || registered() != 0 {
		t.Errorf("anonymous POST /devices: %d", resp.StatusCode)
	}
	if _, body := a.get(t, "/login"); strings.Contains(body, "data-push") {
		t.Error("the login page offers push registration")
	}

	// The same phone, now used by someone else, moves to their session.
	a.postOK(t, "/login", "email=alice@example.com&password=password456")
	register()
	b := a.otherClient()
	b.loginAs(t, b.createAccount(t, "Bob", "bob@example.com"))
	if resp := b.post(t, "/devices", "token="+token); resp.StatusCode != http.StatusNoContent {
		t.Fatalf("POST /devices as Bob: %d", resp.StatusCode)
	}
	if n := a.count(t, `SELECT COUNT(*) FROM push_devices d JOIN sessions s ON s.token_hash = d.session_hash WHERE s.user_id = 2`); n != 1 || registered() != 1 {
		t.Errorf("device didn't move to Bob (%d of %d)", n, registered())
	}
}
