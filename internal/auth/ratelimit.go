package auth

import (
	"net"
	"net/http"
	"net/netip"
	"sync"
	"time"
)

const (
	loginMaxFailures = 10
	loginWindow      = 15 * time.Minute
)

// loginLimiter counts failed logins per client address in fixed windows. It
// is in-memory only, so a restart resets it. The zero value is ready to use.
type loginLimiter struct {
	mu        sync.Mutex
	clients   map[string]loginAttempts
	nextSweep time.Time
}

type loginAttempts struct {
	count   int
	expires time.Time
}

// reserve counts an attempt up front, so concurrent guesses can't all pass
// the check before the first one fails. When the client is over the limit it
// returns how long until it may try again.
func (l *loginLimiter) reserve(client string, now time.Time) (wait time.Duration, ok bool) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.clients == nil {
		l.clients = map[string]loginAttempts{}
	}
	if now.After(l.nextSweep) {
		for k, a := range l.clients {
			if !now.Before(a.expires) {
				delete(l.clients, k)
			}
		}
		l.nextSweep = now.Add(loginWindow)
	}
	a := l.clients[client]
	if !now.Before(a.expires) {
		a = loginAttempts{expires: now.Add(loginWindow)}
	}
	if a.count >= loginMaxFailures {
		return a.expires.Sub(now), false
	}
	a.count++
	l.clients[client] = a
	return 0, true
}

// release hands back a reserved attempt that turned out not to be a failure.
// Earlier failures still count, so an attacker can't reset the limit by
// logging in to an account of their own.
func (l *loginLimiter) release(client string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if a, ok := l.clients[client]; ok && a.count > 0 {
		a.count--
		l.clients[client] = a
	}
}

// clientKey identifies the client for rate limiting. IPv6 clients are grouped
// by /64, since one host typically controls that whole range.
func clientKey(r *http.Request) string {
	// RemoteAddr has no port when it came from X-Forwarded-For.
	host := r.RemoteAddr
	if h, _, err := net.SplitHostPort(host); err == nil {
		host = h
	}
	addr, err := netip.ParseAddr(host)
	if err != nil {
		return host
	}
	addr = addr.Unmap().WithZone("")
	if addr.Is6() {
		if p, err := addr.Prefix(64); err == nil {
			return p.String()
		}
	}
	return addr.String()
}
