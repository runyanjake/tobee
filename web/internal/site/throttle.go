package site

import (
	"net"
	"net/http"
	"strings"
	"sync"
	"time"
)

const (
	freePerLogin = 5
	freePerIP    = 20
	firstDelay   = time.Second
	maxDelay     = 15 * time.Minute
	forgetAfter  = time.Hour
	sweepEvery   = time.Minute
	// firstDelay<<maxDelayShift already exceeds maxDelay; capping the shift
	// keeps it from overflowing.
	maxDelayShift = 10
)

type strike struct {
	count int
	last  time.Time
}

type throttle struct {
	mu    sync.Mutex
	now   func() time.Time
	login map[string]*strike
	ip    map[string]*strike
	swept time.Time
}

func newThrottle() *throttle {
	return &throttle{now: time.Now, login: map[string]*strike{}, ip: map[string]*strike{}}
}

// attempt counts an attempt before the password is checked, so concurrent
// guesses can't all slip past the limit. It returns which key is locked, or "".
func (t *throttle) attempt(login, ip string) string {
	t.mu.Lock()
	defer t.mu.Unlock()
	now := t.now()
	t.sweep(now)
	switch {
	case locked(t.login[login], freePerLogin, now):
		return "login"
	case locked(t.ip[ip], freePerIP, now):
		return "ip"
	}
	bump(t.login, login, now)
	bump(t.ip, ip, now)
	return ""
}

// succeeded clears the login's count and takes back the IP's attempt, so a
// user's own sign-in never counts against the address they share.
func (t *throttle) succeeded(login, ip string) {
	t.mu.Lock()
	defer t.mu.Unlock()
	delete(t.login, login)
	if s := t.ip[ip]; s != nil {
		if s.count--; s.count <= 0 {
			delete(t.ip, ip)
		}
	}
}

func locked(s *strike, free int, now time.Time) bool {
	if s == nil || s.count < free || now.Sub(s.last) > forgetAfter {
		return false
	}
	return now.Before(s.last.Add(delay(s.count - free)))
}

func delay(over int) time.Duration {
	if over >= maxDelayShift {
		return maxDelay
	}
	return min(firstDelay<<over, maxDelay)
}

func bump(m map[string]*strike, key string, now time.Time) {
	s := m[key]
	if s == nil || now.Sub(s.last) > forgetAfter {
		s = &strike{}
		m[key] = s
	}
	s.count++
	s.last = now
}

func (t *throttle) sweep(now time.Time) {
	if now.Sub(t.swept) < sweepEvery {
		return
	}
	t.swept = now
	for _, m := range []map[string]*strike{t.login, t.ip} {
		for k, s := range m {
			if now.Sub(s.last) > forgetAfter {
				delete(m, k)
			}
		}
	}
}

// clientIP is the TCP peer, or with trustProxy the address the reverse proxy
// appended last to X-Forwarded-For. Earlier entries come from the client and
// can be forged.
func clientIP(r *http.Request, trustProxy bool) string {
	if trustProxy {
		if xff := r.Header.Values("X-Forwarded-For"); len(xff) > 0 {
			last := xff[len(xff)-1]
			if ip := strings.TrimSpace(last[strings.LastIndex(last, ",")+1:]); ip != "" {
				return ip
			}
		}
	}
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		return r.RemoteAddr
	}
	return host
}
