package site

import (
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"
)

type clock struct{ t time.Time }

func newClock() *clock { return &clock{t: time.Unix(1e9, 0)} }

func (c *clock) now() time.Time          { return c.t }
func (c *clock) advance(d time.Duration) { c.t = c.t.Add(d) }

func (s *site) freezeClock() *clock {
	c := newClock()
	s.app.throttle.now = c.now
	return c
}

func signInAs(b *browser, login, pw string) (int, string) {
	return b.post("/login", url.Values{"email": {login}, "password": {pw}})
}

func TestSignInLockedAfterRepeatedFailures(t *testing.T) {
	s := newSite(t)
	s.user("jake")
	c := s.freezeClock()
	b := s.newBrowser()
	for i := 0; i < freePerLogin; i++ {
		if code, _ := signInAs(b, "jake@example.com", "nope"); code != http.StatusUnauthorized {
			t.Fatalf("failure %d: %d", i, code)
		}
	}
	code, body := signInAs(b, "JAKE@example.com", "correct horse")
	if code != http.StatusUnauthorized || !strings.Contains(body, "Wrong email or password") || strings.Contains(body, "Sign out") {
		t.Fatalf("locked login signed in: %d\n%s", code, body)
	}
	c.advance(firstDelay)
	if code, _ := signInAs(b, "jake@example.com", "nope"); code != http.StatusUnauthorized {
		t.Fatalf("after delay: %d", code)
	}
	c.advance(firstDelay)
	if code, _ := signInAs(b, "jake@example.com", "correct horse"); code != http.StatusUnauthorized {
		t.Fatalf("delay didn't double: %d", code)
	}
	c.advance(firstDelay)
	if code, body := signInAs(b, "jake@example.com", "correct horse"); code != http.StatusOK || !strings.Contains(body, "Sign out") {
		t.Fatalf("after backoff: %d\n%s", code, body)
	}
	b = s.newBrowser()
	for i := 0; i < freePerLogin; i++ {
		signInAs(b, "jake@example.com", "nope")
	}
	if code, _ := signInAs(b, "jake@example.com", "nope"); code != http.StatusUnauthorized {
		t.Fatalf("success didn't reset: %d", code)
	}
}

func TestSignInLockedPerIPAcrossLogins(t *testing.T) {
	s := newSite(t)
	s.user("jake")
	s.freezeClock()
	b := s.newBrowser()
	for i := 0; i < freePerIP; i++ {
		signInAs(b, email(strings.Repeat("x", i+1)), "nope")
	}
	if code, body := signInAs(b, "jake@example.com", "correct horse"); code != http.StatusUnauthorized || strings.Contains(body, "Sign out") {
		t.Fatalf("IP not throttled: %d", code)
	}
}

func TestOwnSignInDoesNotCountAgainstIP(t *testing.T) {
	s := newSite(t)
	s.user("jake")
	s.freezeClock()
	for i := 0; i < freePerIP+1; i++ {
		s.signIn("jake")
	}
}

func TestBackoffForgottenAfterAnHour(t *testing.T) {
	th := newThrottle()
	c := newClock()
	th.now = c.now
	for i := 0; i < freePerLogin+10; i++ {
		c.advance(maxDelay)
		th.attempt("a", "ip")
	}
	c.advance(maxDelay - time.Second)
	if by := th.attempt("a", "ip"); by != "login" {
		t.Fatalf("not locked at the cap: %q", by)
	}
	c.advance(forgetAfter + time.Second)
	if by := th.attempt("a", "ip"); by != "" {
		t.Fatalf("not forgotten: %q", by)
	}
	if len(th.login) != 1 || th.login["a"].count != 1 {
		t.Fatalf("stale count kept: %+v", th.login["a"])
	}
}

func TestClientIPTrustsProxyOnlyWhenTold(t *testing.T) {
	r := httptest.NewRequest(http.MethodPost, "/login", nil)
	r.RemoteAddr = "10.0.0.2:5555"
	r.Header.Add("X-Forwarded-For", "6.6.6.6, 1.2.3.4")
	if got := clientIP(r, false); got != "10.0.0.2" {
		t.Fatalf("untrusted: %s", got)
	}
	if got := clientIP(r, true); got != "1.2.3.4" {
		t.Fatalf("trusted: %s", got)
	}
	r.Header.Del("X-Forwarded-For")
	if got := clientIP(r, true); got != "10.0.0.2" {
		t.Fatalf("no header: %s", got)
	}
}
