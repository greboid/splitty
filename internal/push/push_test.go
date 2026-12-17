package push

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"crypto/x509"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"math/big"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/greboid/splitty/internal/activity"
	"github.com/greboid/splitty/internal/testdb"
)

func newKey(t *testing.T) (*ecdsa.PrivateKey, string) {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	der, err := x509.MarshalPKCS8PrivateKey(key)
	if err != nil {
		t.Fatal(err)
	}
	return key, string(pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: der}))
}

func testConfig(key string) Config {
	return Config{Key: key, KeyID: "KEY1", TeamID: "TEAM1", Topic: "com.example.splitty", Environment: "development"}
}

type sent struct {
	device  string
	header  http.Header
	payload notification
}

// newService is a Service talking to a fake APNs, which answers with
// status[device], defaulting to 200.
func newService(t *testing.T, db *sql.DB, status map[string]int) (*Service, *ecdsa.PrivateKey, chan sent) {
	t.Helper()
	got := make(chan sent, 10)
	apns := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.ProtoMajor != 2 {
			t.Errorf("got %s, APNs needs HTTP/2", r.Proto)
		}
		s := sent{device: strings.TrimPrefix(r.URL.Path, "/3/device/"), header: r.Header}
		if err := json.NewDecoder(r.Body).Decode(&s.payload); err != nil {
			t.Error(err)
		}
		if code, ok := status[s.device]; ok {
			w.WriteHeader(code)
			w.Write([]byte(`{"reason":"Nope"}`))
		}
		got <- s
	}))
	apns.EnableHTTP2 = true
	apns.StartTLS()
	t.Cleanup(apns.Close)

	key, pemKey := newKey(t)
	s, err := New(db, testConfig(pemKey))
	if err != nil {
		t.Fatal(err)
	}
	s.client.host, s.client.http = apns.URL, apns.Client()
	return s, key, got
}

func exec(t *testing.T, db *sql.DB, query string, args ...any) {
	t.Helper()
	if _, err := db.Exec(query, args...); err != nil {
		t.Fatal(err)
	}
}

// seed creates Alice (1), Bob (2), Cat (3) and the outsider Dan (4), each with
// a device named after them, and the group Trip (1) holding the first three.
func seed(t *testing.T) *sql.DB {
	t.Helper()
	db := testdb.Open(t)
	for i, name := range []string{"alice", "bob", "cat", "dan"} {
		exec(t, db, `INSERT INTO users (id, name, email) VALUES (?, ?, ?)`, i+1, name, name+"@example.com")
		exec(t, db, `INSERT INTO sessions (token_hash, user_id, expires_at) VALUES (?, ?, ?)`, name, i+1, time.Now().Add(time.Hour))
		exec(t, db, `INSERT INTO push_devices (token, session_hash) VALUES (?, ?)`, name, name)
	}
	exec(t, db, `INSERT INTO groups (id, name, created_by) VALUES (1, 'Trip', 1)`)
	for id := 1; id <= 3; id++ {
		exec(t, db, `INSERT INTO memberships (group_id, user_id) VALUES (1, ?)`, id)
	}
	return db
}

func devices(t *testing.T, got chan sent) map[string]sent {
	t.Helper()
	out := map[string]sent{}
	for {
		select {
		case s := <-got:
			out[s.device] = s
		default:
			return out
		}
	}
}

func TestDeliver(t *testing.T) {
	db := seed(t)
	s, key, got := newService(t, db, nil)
	if err := s.deliver(t.Context(), 1, 7, 1, activity.ExpenseAdded, "alice added “Dinner”"); err != nil {
		t.Fatal(err)
	}
	all := devices(t, got)
	if len(all) != 2 || all["bob"].device == "" || all["cat"].device == "" {
		t.Fatalf("sent to %v, want bob and cat", all)
	}
	bob := all["bob"]
	want := notification{
		APS:  aps{Alert: alert{Title: "Trip", Body: "alice added “Dinner”"}, Sound: "default", ThreadID: "group-1"},
		Path: "/expenses/7",
	}
	if bob.payload != want {
		t.Errorf("payload %+v, want %+v", bob.payload, want)
	}
	if topic, kind := bob.header.Get("apns-topic"), bob.header.Get("apns-push-type"); topic != "com.example.splitty" || kind != "alert" {
		t.Errorf("topic %q, push type %q", topic, kind)
	}
	checkProviderToken(t, &key.PublicKey, bob.header.Get("authorization"))
}

func checkProviderToken(t *testing.T, key *ecdsa.PublicKey, auth string) {
	t.Helper()
	parts := strings.Split(strings.TrimPrefix(auth, "bearer "), ".")
	if len(parts) != 3 {
		t.Fatalf("authorization %q is not a JWT", auth)
	}
	decode := func(i int) []byte {
		b, err := base64.RawURLEncoding.DecodeString(parts[i])
		if err != nil {
			t.Fatal(err)
		}
		return b
	}
	if h := string(decode(0)); h != `{"alg":"ES256","kid":"KEY1"}` {
		t.Errorf("header %s", h)
	}
	var claims struct {
		Iss string
		Iat int64
	}
	if err := json.Unmarshal(decode(1), &claims); err != nil {
		t.Fatal(err)
	}
	if claims.Iss != "TEAM1" || time.Since(time.Unix(claims.Iat, 0)) > time.Minute {
		t.Errorf("claims %+v", claims)
	}
	sig := decode(2)
	digest := sha256.Sum256([]byte(parts[0] + "." + parts[1]))
	if len(sig) != 64 || !ecdsa.Verify(key, digest[:], new(big.Int).SetBytes(sig[:32]), new(big.Int).SetBytes(sig[32:])) {
		t.Error("bad signature")
	}
}

func TestDeliverSkipsEndedSessions(t *testing.T) {
	db := seed(t)
	exec(t, db, `UPDATE sessions SET expires_at = ? WHERE user_id = 2`, time.Now().Add(-time.Hour))
	exec(t, db, `UPDATE users SET disabled_at = ? WHERE id = 3`, time.Now())
	s, _, got := newService(t, db, nil)
	if err := s.deliver(t.Context(), 1, 0, 1, activity.GroupChanged, "x"); err != nil {
		t.Fatal(err)
	}
	if all := devices(t, got); len(all) != 0 {
		t.Errorf("sent to %v", all)
	}
}

func TestDeliverForgetsUnregisteredDevices(t *testing.T) {
	db := seed(t)
	s, _, got := newService(t, db, map[string]int{"bob": http.StatusGone, "cat": http.StatusServiceUnavailable})
	if err := s.deliver(t.Context(), 1, 0, 1, activity.GroupChanged, "x"); err == nil {
		t.Error("the failure for cat was not reported")
	}
	if all := devices(t, got); len(all) != 2 {
		t.Errorf("sent to %v, want both", all)
	}
	var left int
	if err := db.QueryRow(`SELECT COUNT(*) FROM push_devices WHERE token IN ('bob', 'cat')`).Scan(&left); err != nil {
		t.Fatal(err)
	}
	if left != 1 {
		t.Errorf("%d devices left, want only cat's", left)
	}
}

func TestPaths(t *testing.T) {
	db := seed(t)
	exec(t, db, `UPDATE groups SET kind = 'direct', name = '' WHERE id = 1`)
	s, _, got := newService(t, db, nil)
	if err := s.deliver(t.Context(), 1, 7, 1, activity.ExpenseDeleted, "x"); err != nil {
		t.Fatal(err)
	}
	bob := devices(t, got)["bob"]
	if bob.payload.Path != "/groups/1" || bob.payload.APS.Alert.Title != "" {
		t.Errorf("deleted direct expense: %+v", bob.payload)
	}
}

func TestNotifyFromActivity(t *testing.T) {
	db := seed(t)
	s, _, got := newService(t, db, nil)
	store := activity.NewStore(db)
	store.OnAppend = s.Notify
	if err := store.Append(1, 0, 1, activity.GroupChanged, "alice renamed it"); err != nil {
		t.Fatal(err)
	}
	for range 2 {
		select {
		case n := <-got:
			if n.payload.APS.Alert.Body != "alice renamed it" {
				t.Errorf("payload %+v", n.payload)
			}
		case <-time.After(5 * time.Second):
			t.Fatal("no notification")
		}
	}
}

func TestConfig(t *testing.T) {
	_, pemKey := newKey(t)
	file := filepath.Join(t.TempDir(), "key.p8")
	if err := os.WriteFile(file, []byte(pemKey), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := New(nil, testConfig(file)); err != nil {
		t.Errorf("key from a file: %v", err)
	}
	for name, change := range map[string]func(*Config){
		"missing topic":   func(c *Config) { c.Topic = "" },
		"bad environment": func(c *Config) { c.Environment = "sandbox" },
		"missing file":    func(c *Config) { c.Key = "/nonexistent.p8" },
		"not a key":       func(c *Config) { c.Key = "-----BEGIN nonsense" },
	} {
		cfg := testConfig(pemKey)
		change(&cfg)
		if _, err := New(nil, cfg); err == nil {
			t.Errorf("%s was accepted", name)
		}
	}
}

func TestTruncate(t *testing.T) {
	if got := truncate("££££", 3); got != "££…" {
		t.Errorf("truncate = %q", got)
	}
	if got := truncate("£££", 3); got != "£££" {
		t.Errorf("truncate = %q", got)
	}
}
