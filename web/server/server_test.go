package server

import (
	"context"
	"io"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"regexp"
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

func newSite(t *testing.T) *site {
	t.Helper()
	dir := t.TempDir()
	db, err := store.Open(filepath.Join(dir, "tobee.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	mem, _ := sandboxfs.NewFS(filepath.Join(dir, "memory"), 64*1024)
	svc := &users.Service{DB: db, Memory: mem, DefaultTimezone: "UTC"}
	s, err := New(Config{Users: svc})
	if err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(s)
	t.Cleanup(srv.Close)
	return &site{t: t, srv: srv, svc: svc}
}

func (s *site) user(login, role string) store.User {
	u, err := s.svc.Create(context.Background(), users.NewUser{Login: login, Role: role, Password: "correct horse"})
	if err != nil {
		s.t.Fatal(err)
	}
	return u
}

// browser is a signed-in client that remembers the page's CSRF token.
type browser struct {
	s    *site
	c    *http.Client
	csrf string
}

func (s *site) signIn(login string) *browser {
	jar, _ := cookiejar.New(nil)
	b := &browser{s: s, c: &http.Client{Jar: jar}}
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
	s.user("jake", "")
	jar, _ := cookiejar.New(nil)
	b := &browser{s: s, c: &http.Client{Jar: jar}}
	if _, body := b.get("/users"); !strings.Contains(body, "Sign in") || strings.Contains(body, "no value") {
		t.Fatalf("unauthenticated page served:\n%s", body)
	}
	code, body := b.post("/login", url.Values{"login": {"jake"}, "password": {"nope"}})
	if code != http.StatusUnauthorized || !strings.Contains(body, "Wrong login or password") {
		t.Fatalf("wrong password: %d\n%s", code, body)
	}
}

func TestMemberEditsOwnSettingsOnly(t *testing.T) {
	s := newSite(t)
	s.user("owner", store.RoleOwner)
	other := s.user("other", "")
	me := s.user("jake", "")
	b := s.signIn("jake")

	if code, _ := b.get("/users"); code != http.StatusForbidden {
		t.Fatalf("member saw the user list: %d", code)
	}
	if code, _ := b.get("/users/" + other.ID); code != http.StatusForbidden {
		t.Fatalf("member saw another user: %d", code)
	}
	b.get("/users/" + me.ID)
	code, body := b.post("/users/"+me.ID, url.Values{
		"version": {"1"}, "display_name": {"Jake R"}, "timezone": {"Asia/Tokyo"}, "locale": {"en-GB"},
		"role": {"owner"}, "status": {"active"},
	})
	if code != http.StatusOK || !strings.Contains(body, "Settings saved") {
		t.Fatalf("save: %d\n%s", code, body)
	}
	got, _ := s.svc.DB.For(me.ID).Get(context.Background())
	if got.Timezone != "Asia/Tokyo" || got.DisplayName != "Jake R" || got.Role != store.RoleMember || got.Version != 2 {
		t.Fatalf("stored: %+v", got)
	}

	// The same form submitted again carries an old version and is refused.
	code, body = b.post("/users/"+me.ID, url.Values{
		"version": {"1"}, "display_name": {"Stale"}, "timezone": {"UTC"}, "locale": {"en-US"},
	})
	if code != http.StatusConflict || !strings.Contains(body, "changed somewhere else") {
		t.Fatalf("stale save: %d\n%s", code, body)
	}
	// A bad zone is explained and the form keeps what was typed.
	code, body = b.post("/users/"+me.ID, url.Values{
		"version": {"2"}, "display_name": {"Typed"}, "timezone": {"Mars/Base"}, "locale": {"en-US"},
	})
	if code != http.StatusBadRequest || !strings.Contains(body, "Unknown time zone") || !strings.Contains(body, `value="Typed"`) {
		t.Fatalf("bad zone: %d\n%s", code, body)
	}
}

func TestPostsNeedTheCSRFToken(t *testing.T) {
	s := newSite(t)
	me := s.user("jake", "")
	b := s.signIn("jake")
	code, _ := b.post("/users/"+me.ID, url.Values{"csrf": {"forged"}, "version": {"1"}, "display_name": {"x"}})
	if code != http.StatusForbidden {
		t.Fatalf("forged csrf: %d", code)
	}
}

func TestOwnerManagesUsers(t *testing.T) {
	s := newSite(t)
	s.user("owner", store.RoleOwner)
	b := s.signIn("owner")
	b.get("/users")

	code, body := b.post("/users", url.Values{"login": {"newbie"}, "display_name": {"New Person"}, "role": {"member"}})
	if code != http.StatusOK || !strings.Contains(body, "User created") {
		t.Fatalf("create: %d\n%s", code, body)
	}
	u, err := s.svc.DB.Admin().UserByLogin(context.Background(), "newbie")
	if err != nil {
		t.Fatal(err)
	}
	if code, body = b.post("/users", url.Values{"login": {"newbie"}}); code != http.StatusConflict || !strings.Contains(body, "already in use") {
		t.Fatalf("duplicate login: %d\n%s", code, body)
	}

	if code, body = b.post("/users/"+u.ID+"/integrations", url.Values{"connector": {"discord"}, "account": {"42"}}); !strings.Contains(body, "Account linked") {
		t.Fatalf("link: %d\n%s", code, body)
	}
	if id, _ := s.svc.DB.Admin().Resolve(context.Background(), "discord", "42"); id != u.ID {
		t.Fatalf("link not stored: %q", id)
	}

	if code, body = b.post("/users/"+u.ID+"/delete", url.Values{"confirm_login": {"wrong"}}); code != http.StatusBadRequest {
		t.Fatalf("delete with wrong confirmation: %d\n%s", code, body)
	}
	if code, body = b.post("/users/"+u.ID+"/delete", url.Values{"confirm_login": {"newbie"}}); code != http.StatusOK || strings.Contains(body, "New Person") {
		t.Fatalf("delete: %d\n%s", code, body)
	}
}

func TestPasswordChangeSignsOut(t *testing.T) {
	s := newSite(t)
	me := s.user("jake", "")
	b := s.signIn("jake")
	b.get("/users/" + me.ID)
	if code, body := b.post("/users/"+me.ID+"/password", url.Values{"password": {"a new password"}, "confirm": {"different"}}); code != http.StatusBadRequest {
		t.Fatalf("mismatch: %d\n%s", code, body)
	}
	_, body := b.post("/users/"+me.ID+"/password", url.Values{"password": {"a new password"}, "confirm": {"a new password"}})
	if !strings.Contains(body, "Sign in") {
		t.Fatalf("still signed in after a password change:\n%s", body)
	}
	if _, err := s.svc.Authenticate(context.Background(), "jake", "a new password"); err != nil {
		t.Fatal("new password not stored")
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
