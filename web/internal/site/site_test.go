package site

import (
	"context"
	"io"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"testing"

	"github.com/runyanjake/tobee/internal/sandboxfs"
	"github.com/runyanjake/tobee/internal/store"
	"github.com/runyanjake/tobee/internal/users"
)

func init() { users.Iterations = 1000 }

type site struct {
	t   *testing.T
	srv *httptest.Server
	svc *users.Service
}

func newSite(t *testing.T) *site { return newSiteWith(t, Config{}) }

func newSiteWith(t *testing.T, cfg Config) *site {
	t.Helper()
	dir := t.TempDir()
	db, err := store.Open(filepath.Join(dir, "tobee.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	mem, _ := sandboxfs.NewFS(filepath.Join(dir, "memory"), 64*1024)
	svc := &users.Service{DB: db, Memory: mem, DefaultTimezone: "UTC"}
	cfg.Users = svc
	s, err := New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(s)
	t.Cleanup(srv.Close)
	return &site{t: t, srv: srv, svc: svc}
}

func (s *site) user(login string) store.User {
	u, err := s.svc.Create(context.Background(), users.NewUser{Login: login, Password: "correct horse"})
	if err != nil {
		s.t.Fatal(err)
	}
	return u
}

type browser struct {
	s    *site
	c    *http.Client
	csrf string
}

func (s *site) newBrowser() *browser {
	jar, _ := cookiejar.New(nil)
	return &browser{s: s, c: &http.Client{Jar: jar}}
}

func (s *site) signIn(login string) *browser {
	b := s.newBrowser()
	code, body := b.post("/login", url.Values{"login": {login}, "password": {"correct horse"}})
	if code != http.StatusOK || !strings.Contains(body, "Sign out") {
		s.t.Fatalf("sign-in as %s: %d\n%s", login, code, body)
	}
	return b
}

var csrfRe = regexp.MustCompile(`name="csrf" value="([^"]+)"`)

func (b *browser) do(req *http.Request) (int, string) {
	resp, err := b.c.Do(req)
	if err != nil {
		b.s.t.Fatal(err)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(resp.Body)
	if m := csrfRe.FindSubmatch(body); m != nil {
		b.csrf = string(m[1])
	}
	return resp.StatusCode, string(body)
}

func (b *browser) get(path string) (int, string) {
	req, _ := http.NewRequest(http.MethodGet, b.s.srv.URL+path, nil)
	return b.do(req)
}

func (b *browser) post(path string, form url.Values) (int, string) {
	if _, ok := form["csrf"]; !ok && b.csrf != "" {
		form.Set("csrf", b.csrf)
	}
	req, _ := http.NewRequest(http.MethodPost, b.s.srv.URL+path, strings.NewReader(form.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	return b.do(req)
}

func TestSignInRequiredAndWrongPasswordRefused(t *testing.T) {
	s := newSite(t)
	s.user("jake")
	b := s.newBrowser()
	if _, body := b.get("/settings"); !strings.Contains(body, "Sign in") || strings.Contains(body, "no value") {
		t.Fatalf("unauthenticated page served:\n%s", body)
	}
	code, body := b.post("/login", url.Values{"login": {"jake"}, "password": {"nope"}})
	if code != http.StatusUnauthorized || !strings.Contains(body, "Wrong login or password") {
		t.Fatalf("wrong password: %d\n%s", code, body)
	}
}

func TestSignUpCreatesAndSignsIn(t *testing.T) {
	s := newSite(t)
	b := s.newBrowser()
	if _, body := b.get("/login"); !strings.Contains(body, `href="/signup"`) {
		t.Fatal("sign-in page has no sign-up link")
	}
	code, body := b.post("/signup", url.Values{"login": {"jake"}, "display_name": {"Jake"},
		"password": {"correct horse"}, "confirm": {"different"}})
	if code != http.StatusBadRequest || !strings.Contains(body, "don&#39;t match") || !strings.Contains(body, `value="jake"`) {
		t.Fatalf("mismatched passwords: %d\n%s", code, body)
	}
	code, body = b.post("/signup", url.Values{"login": {"jake"}, "display_name": {"Jake"},
		"password": {"correct horse"}, "confirm": {"correct horse"}})
	if code != http.StatusOK || !strings.Contains(body, "Your account is ready") || !strings.Contains(body, "Sign out") {
		t.Fatalf("sign-up: %d\n%s", code, body)
	}
	u, err := s.svc.DB.Admin().UserByLogin(context.Background(), "jake")
	if err != nil || u.DisplayName != "Jake" {
		t.Fatalf("user not stored: %+v, %v", u, err)
	}
	if !s.svc.Memory.DirExists("users/" + u.ID) {
		t.Fatal("no memory folder for a signed-up user")
	}
	other := s.newBrowser()
	code, body = other.post("/signup", url.Values{"login": {"JAKE"}, "password": {"another one"}, "confirm": {"another one"}})
	if code != http.StatusConflict || !strings.Contains(body, "already in use") {
		t.Fatalf("taken login: %d\n%s", code, body)
	}
}

func TestSignUpCanBeClosedOrNeedACode(t *testing.T) {
	closed := newSiteWith(t, Config{SignupDisabled: true})
	b := closed.newBrowser()
	if code, _ := b.get("/signup"); code != http.StatusNotFound {
		t.Fatalf("closed sign-up page: %d", code)
	}
	if code, _ := b.post("/signup", url.Values{"login": {"x"}, "password": {"correct horse"}, "confirm": {"correct horse"}}); code != http.StatusNotFound {
		t.Fatalf("closed sign-up post: %d", code)
	}
	if _, body := b.get("/login"); strings.Contains(body, "/signup") {
		t.Fatal("closed sign-up still linked")
	}

	coded := newSiteWith(t, Config{SignupCode: "tuna"})
	b = coded.newBrowser()
	form := url.Values{"login": {"jake"}, "password": {"correct horse"}, "confirm": {"correct horse"}, "code": {"kibble"}}
	if code, _ := b.post("/signup", form); code != http.StatusForbidden {
		t.Fatalf("wrong code: %d", code)
	}
	form.Set("code", "tuna")
	if code, body := b.post("/signup", form); code != http.StatusOK || !strings.Contains(body, "Your account is ready") {
		t.Fatalf("right code: %d\n%s", code, body)
	}
}

func TestSettingsAreOwnOnly(t *testing.T) {
	s := newSite(t)
	other := s.user("other")
	me := s.user("jake")
	s.svc.Link(context.Background(), other.ID, "discord", "2")
	b := s.signIn("jake")

	for _, path := range []string{"/users", "/users/" + other.ID} {
		if code, _ := b.get(path); code != http.StatusNotFound {
			t.Fatalf("%s: %d", path, code)
		}
	}
	_, body := b.get("/settings")
	if strings.Contains(body, "other") || strings.Contains(body, ">2<") {
		t.Fatalf("settings page shows another user:\n%s", body)
	}
	code, body := b.post("/settings", url.Values{
		"version": {"1"}, "display_name": {"Jake R"}, "timezone": {"Asia/Tokyo"}, "locale": {"en-GB"}, "turns_per_hour": {"20"},
	})
	if code != http.StatusOK || !strings.Contains(body, "Settings saved") {
		t.Fatalf("save: %d\n%s", code, body)
	}
	got, _ := s.svc.DB.For(me.ID).Get(context.Background())
	if got.Timezone != "Asia/Tokyo" || got.DisplayName != "Jake R" || got.TurnsPerHour != 20 || got.Version != 2 {
		t.Fatalf("stored: %+v", got)
	}
	if o, _ := s.svc.DB.For(other.ID).Get(context.Background()); o.Version != 1 {
		t.Fatalf("other user changed: %+v", o)
	}

	code, body = b.post("/settings", url.Values{"version": {"1"}, "display_name": {"Stale"}, "timezone": {"UTC"}, "locale": {"en-US"}, "turns_per_hour": {"60"}})
	if code != http.StatusConflict || !strings.Contains(body, "changed somewhere else") {
		t.Fatalf("stale save: %d\n%s", code, body)
	}

	code, body = b.post("/settings", url.Values{"version": {"2"}, "display_name": {"Typed"}, "timezone": {"Mars/Base"}, "locale": {"en-US"}, "turns_per_hour": {"60"}})
	if code != http.StatusBadRequest || !strings.Contains(body, "Unknown time zone") || !strings.Contains(body, `value="Typed"`) {
		t.Fatalf("bad zone: %d\n%s", code, body)
	}
	code, body = b.post("/settings", url.Values{"version": {"2"}, "display_name": {"Jake R"}, "timezone": {"UTC"}, "locale": {"en-US"}, "turns_per_hour": {"many"}})
	if code != http.StatusBadRequest || !strings.Contains(body, "Messages per hour must be") {
		t.Fatalf("bad rate limit: %d\n%s", code, body)
	}

	links, _ := s.svc.DB.For(other.ID).Integrations(context.Background())
	if code, _ = b.post("/settings/integrations/"+strconv.FormatInt(links[0].ID, 10)+"/delete", url.Values{}); code != http.StatusNotFound {
		t.Fatalf("unlink other's account: %d", code)
	}
}

func TestPostsNeedTheCSRFToken(t *testing.T) {
	s := newSite(t)
	s.user("jake")
	b := s.signIn("jake")
	code, _ := b.post("/settings", url.Values{"csrf": {"forged"}, "version": {"1"}, "display_name": {"x"}})
	if code != http.StatusForbidden {
		t.Fatalf("forged csrf: %d", code)
	}
}

func TestPasswordChangeNeedsTheCurrentOneAndSignsOut(t *testing.T) {
	s := newSite(t)
	s.user("jake")
	b := s.signIn("jake")
	form := url.Values{"current": {"wrong"}, "password": {"a new password"}, "confirm": {"a new password"}}
	if code, _ := b.post("/settings/password", form); code != http.StatusBadRequest {
		t.Fatalf("wrong current password: %d", code)
	}
	form.Set("current", "correct horse")
	_, body := b.post("/settings/password", form)
	if !strings.Contains(body, "Sign in") {
		t.Fatalf("still signed in after a password change:\n%s", body)
	}
	if _, err := s.svc.Authenticate(context.Background(), "jake", "a new password"); err != nil {
		t.Fatal("new password not stored")
	}
}

func TestDeleteOwnAccount(t *testing.T) {
	s := newSite(t)
	me := s.user("jake")
	b := s.signIn("jake")
	if code, _ := b.post("/settings/delete", url.Values{"confirm_login": {"someone"}}); code != http.StatusBadRequest {
		t.Fatalf("wrong confirmation: %d", code)
	}
	if _, body := b.post("/settings/delete", url.Values{"confirm_login": {"jake"}}); !strings.Contains(body, "Sign in") {
		t.Fatalf("not signed out after deleting:\n%s", body)
	}
	if _, err := s.svc.DB.Admin().User(context.Background(), me.ID); err == nil {
		t.Fatal("account not deleted")
	}
}

func TestHealthz(t *testing.T) {
	s := newSite(t)
	resp, err := http.Get(s.srv.URL + "/healthz")
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("healthz = %d", resp.StatusCode)
	}
}
