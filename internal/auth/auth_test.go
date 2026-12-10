package auth

import (
	"net/http"
	"testing"
	"time"
)

func TestSafeRedirect(t *testing.T) {
	cases := map[string]string{
		"":                     "/",
		"/groups/1?x=a%20b":    "/groups/1?x=a%20b",
		"/invite/abc":          "/invite/abc",
		"groups":               "/",
		"https://evil.example": "/",
		"//evil.example":       "/",
		`/\evil.example`:       "/",
		`\/evil.example`:       "/",
		"/\t/evil.example":     "/",
		"/\n/evil.example":     "/",
	}
	for in, want := range cases {
		if got := safeRedirect(in); got != want {
			t.Errorf("safeRedirect(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestLoginLimiter(t *testing.T) {
	var l loginLimiter
	now := time.Now()
	for i := range loginMaxFailures {
		if _, ok := l.reserve("a", now); !ok {
			t.Fatalf("attempt %d refused", i)
		}
	}
	if wait, ok := l.reserve("a", now); ok || wait != loginWindow {
		t.Fatalf("over the limit: ok=%v wait=%v", ok, wait)
	}
	if _, ok := l.reserve("b", now); !ok {
		t.Fatal("another client was limited too")
	}
	l.release("a")
	if _, ok := l.reserve("a", now); !ok {
		t.Fatal("released attempt still counted")
	}
	if _, ok := l.reserve("a", now.Add(loginWindow)); !ok {
		t.Fatal("limit outlived its window")
	}
}

func TestClientKey(t *testing.T) {
	cases := map[string]string{
		"192.0.2.1:1234":         "192.0.2.1",
		"192.0.2.1":              "192.0.2.1",
		"[2001:db8::1]:1234":     "2001:db8::/64",
		"2001:db8::2":            "2001:db8::/64",
		"[::ffff:192.0.2.1]:123": "192.0.2.1",
	}
	for in, want := range cases {
		if got := clientKey(&http.Request{RemoteAddr: in}); got != want {
			t.Errorf("clientKey(%q) = %q, want %q", in, got, want)
		}
	}
}
