package site

import (
	"context"
	"errors"
	"html/template"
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
	"time"

	"github.com/runyanjake/tobee/internal/sandboxfs"
	"github.com/runyanjake/tobee/internal/store"
	"github.com/runyanjake/tobee/internal/users"
	"github.com/runyanjake/tobee/web/internal/backend"
)

func init() { users.Iterations = 1000 }

type site struct {
	t   *testing.T
	srv *httptest.Server
	svc *users.Service
	app *Server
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
	if cfg.Backend == nil {
		cfg.Backend = fakeBackend{err: backend.ErrNotConfigured}
	}
	s, err := New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(s)
	t.Cleanup(srv.Close)
	return &site{t: t, srv: srv, svc: svc, app: s}
}

type fakeBackend struct {
	install backend.Install
	err     error
}

func (f fakeBackend) DiscordInstall(context.Context) (backend.Install, error) {
	return f.install, f.err
}

func email(name string) string { return name + "@example.com" }

func (s *site) user(name string) store.User {
	u, err := s.svc.Create(context.Background(), users.NewUser{Email: email(name), FirstName: name, Password: "correct horse"})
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

func (s *site) signIn(name string) *browser { return s.signInWith(name, "correct horse") }

func (s *site) signInWith(name, password string) *browser {
	b := s.newBrowser()
	code, body := b.post("/login", url.Values{"email": {email(name)}, "password": {password}})
	if code != http.StatusOK || !strings.Contains(body, "Sign out") {
		s.t.Fatalf("sign-in as %s: %d\n%s", name, code, body)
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

// noFollow returns where a request redirects to, without following it.
func (b *browser) noFollow(method, path string, form url.Values) (int, string) {
	c := *b.c
	c.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	var body io.Reader
	if form != nil {
		form.Set("csrf", b.csrf)
		body = strings.NewReader(form.Encode())
	}
	req, _ := http.NewRequest(method, b.s.srv.URL+path, body)
	if form != nil {
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	}
	resp, err := c.Do(req)
	if err != nil {
		b.s.t.Fatal(err)
	}
	resp.Body.Close()
	return resp.StatusCode, resp.Header.Get("Location")
}

var titleRe = regexp.MustCompile(`<title>([^<]*)</title>`)

func titleOf(body string) string {
	m := titleRe.FindStringSubmatch(body)
	if m == nil {
		return ""
	}
	return m[1]
}

func TestSignInRequiredAndWrongPasswordRefused(t *testing.T) {
	s := newSite(t)
	s.user("jake")
	b := s.newBrowser()
	_, body := b.get("/settings")
	if !strings.Contains(body, "Sign in") || strings.Contains(body, "no value") {
		t.Fatalf("unauthenticated page served:\n%s", body)
	}
	if !strings.Contains(body, `type="email" name="email"`) || strings.Contains(body, `name="login"`) {
		t.Fatalf("sign-in page doesn't ask for an email:\n%s", body)
	}
	code, body := b.post("/login", url.Values{"email": {"jake@example.com"}, "password": {"nope"}})
	if code != http.StatusUnauthorized || !strings.Contains(body, "Wrong email or password") || !strings.Contains(body, `value="jake@example.com"`) {
		t.Fatalf("wrong password: %d\n%s", code, body)
	}
}

func TestSignUpCreatesAndSignsIn(t *testing.T) {
	s := newSite(t)
	b := s.newBrowser()
	if _, body := b.get("/login"); !strings.Contains(body, `href="/signup"`) {
		t.Fatal("sign-in page has no sign-up link")
	}
	if _, body := b.get("/signup"); !strings.Contains(body, `name="first_name"`) || !strings.Contains(body, `name="last_name"`) ||
		!strings.Contains(body, `type="email" name="email"`) || strings.Contains(body, `name="login"`) {
		t.Fatalf("sign-up form:\n%s", body)
	}
	form := url.Values{"email": {"jake@example.com"}, "first_name": {"Jake"}, "last_name": {"Runyan"},
		"password": {"correct horse"}, "confirm": {"different"}}
	code, body := b.post("/signup", form)
	if code != http.StatusBadRequest || !strings.Contains(body, "don&#39;t match") ||
		!strings.Contains(body, `value="jake@example.com"`) || !strings.Contains(body, `value="Runyan"`) {
		t.Fatalf("mismatched passwords: %d\n%s", code, body)
	}
	form.Set("confirm", "correct horse")
	code, body = b.post("/signup", form)
	if code != http.StatusOK || !strings.Contains(body, "Your account is ready") || !strings.Contains(body, "Sign out") {
		t.Fatalf("sign-up: %d\n%s", code, body)
	}
	u, err := s.svc.DB.Admin().UserByEmail(context.Background(), "jake@example.com")
	if err != nil || u.FirstName != "Jake" || u.LastName != "Runyan" {
		t.Fatalf("user not stored: %+v, %v", u, err)
	}
	if !s.svc.Memory.DirExists("users/" + u.ID) {
		t.Fatal("no memory folder for a signed-up user")
	}
	other := s.newBrowser()
	code, body = other.post("/signup", url.Values{"email": {"JAKE@example.com"}, "first_name": {"Other"},
		"password": {"another one"}, "confirm": {"another one"}})
	if code != http.StatusConflict || !strings.Contains(body, "already in use") {
		t.Fatalf("taken email: %d\n%s", code, body)
	}
	code, body = other.post("/signup", url.Values{"email": {"not-an-email"}, "first_name": {"Other"},
		"password": {"another one"}, "confirm": {"another one"}})
	if code != http.StatusBadRequest || !strings.Contains(body, "valid email") {
		t.Fatalf("bad email: %d\n%s", code, body)
	}
}

func TestSignUpCanBeClosedOrNeedACode(t *testing.T) {
	closed := newSiteWith(t, Config{SignupDisabled: true})
	b := closed.newBrowser()
	if code, _ := b.get("/signup"); code != http.StatusNotFound {
		t.Fatalf("closed sign-up page: %d", code)
	}
	if code, _ := b.post("/signup", url.Values{"email": {"x@example.com"}, "first_name": {"X"}, "password": {"correct horse"}, "confirm": {"correct horse"}}); code != http.StatusNotFound {
		t.Fatalf("closed sign-up post: %d", code)
	}
	if _, body := b.get("/login"); strings.Contains(body, "/signup") {
		t.Fatal("closed sign-up still linked")
	}

	coded := newSiteWith(t, Config{SignupCode: "tuna"})
	b = coded.newBrowser()
	form := url.Values{"email": {"jake@example.com"}, "first_name": {"Jake"}, "password": {"correct horse"}, "confirm": {"correct horse"}, "code": {"kibble"}}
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
	for _, path := range []string{"/settings/user", "/settings/integrations"} {
		if _, body := b.get(path); strings.Contains(body, "other") || strings.Contains(body, ">2<") {
			t.Fatalf("%s shows another user:\n%s", path, body)
		}
	}
	b.get("/settings/user")
	code, body := b.post("/settings/user", url.Values{
		"version": {"1"}, "first_name": {"Jake"}, "last_name": {"R"}, "timezone": {"Asia/Tokyo"}, "locale": {"en-GB"},
	})
	if code != http.StatusOK || !strings.Contains(body, "Settings saved") {
		t.Fatalf("save: %d\n%s", code, body)
	}
	got, _ := s.svc.DB.For(me.ID).Get(context.Background())
	if got.Timezone != "Asia/Tokyo" || got.Name() != "Jake R" || got.Version != 2 {
		t.Fatalf("stored: %+v", got)
	}
	if o, _ := s.svc.DB.For(other.ID).Get(context.Background()); o.Version != 1 {
		t.Fatalf("other user changed: %+v", o)
	}

	code, body = b.post("/settings/user", url.Values{"version": {"1"}, "first_name": {"Stale"}, "timezone": {"UTC"}, "locale": {"en-US"}})
	if code != http.StatusConflict || !strings.Contains(body, "changed somewhere else") {
		t.Fatalf("stale save: %d\n%s", code, body)
	}

	code, body = b.post("/settings/user", url.Values{"version": {"2"}, "first_name": {"Typed"}, "timezone": {"Mars/Base"}, "locale": {"en-US"}})
	if code != http.StatusBadRequest || !strings.Contains(body, "Unknown time zone") || !strings.Contains(body, `value="Typed"`) {
		t.Fatalf("bad zone: %d\n%s", code, body)
	}

	links, _ := s.svc.DB.For(other.ID).Integrations(context.Background())
	if code, _ = b.post("/settings/integrations/"+strconv.FormatInt(links[0].ID, 10)+"/delete", url.Values{}); code != http.StatusNotFound {
		t.Fatalf("unlink other's account: %d", code)
	}
}

func TestPostsNeedTheCSRFToken(t *testing.T) {
	s := newSite(t)
	me := s.user("jake")
	c, _ := s.svc.AddDiscordChannel(context.Background(), me.ID, "123456789012345678", "")
	b := s.signIn("jake")
	code, _ := b.post("/settings/user", url.Values{"csrf": {"forged"}, "version": {"1"}, "first_name": {"x"}})
	if code != http.StatusForbidden {
		t.Fatalf("forged csrf: %d", code)
	}
	for _, path := range []string{
		"/settings/features/discord",
		"/settings/integrations/discord/channels",
		"/settings/integrations/discord/channels/" + strconv.FormatInt(c.ID, 10) + "/delete",
	} {
		form := url.Values{"enabled": {"off"}, "channel_id": {"223456789012345678"}}
		if code, _ := b.post(path, url.Values{"csrf": {""}, "enabled": form["enabled"], "channel_id": form["channel_id"]}); code != http.StatusForbidden {
			t.Fatalf("%s without csrf: %d", path, code)
		}
		if code, loc := s.newBrowser().noFollow(http.MethodPost, path, form); code != http.StatusSeeOther || loc != "/login" {
			t.Fatalf("%s without a session: %d %q", path, code, loc)
		}
	}
	u, _ := s.svc.DB.For(me.ID).Get(context.Background())
	if !users.Enabled(u, "discord") || len(u.DiscordChannels) != 1 || u.DiscordChannels[0] != c.ChannelID {
		t.Fatalf("a refused post changed something: %+v", u)
	}
}

func TestFeaturesToggle(t *testing.T) {
	s := newSite(t)
	me := s.user("jake")
	b := s.signIn("jake")
	h := s.svc.DB.For(me.ID)
	ctx := context.Background()

	_, body := b.get("/settings/features")
	for _, want := range []string{"Discord", "Talk to tobee in Discord DMs", `action="/settings/features/discord"`,
		`name="enabled" value="off"`, "Turn off", "Email", "Coming soon"} {
		if !strings.Contains(body, want) {
			t.Fatalf("features page lacks %q:\n%s", want, body)
		}
	}
	if strings.Contains(body, `action="/settings/features/email"`) {
		t.Fatalf("unavailable feature has a toggle:\n%s", body)
	}

	before, _ := h.Get(ctx)
	if code, loc := b.noFollow(http.MethodPost, "/settings/features/discord", url.Values{"enabled": {"off"}}); code != http.StatusSeeOther || loc != "/settings/features?ok=feature_off" {
		t.Fatalf("turn off: %d %q", code, loc)
	}
	u, _ := h.Get(ctx)
	if users.Enabled(u, "discord") || u.Version != before.Version+1 {
		t.Fatalf("after off: %+v", u)
	}
	_, body = b.get("/settings/features?ok=feature_off")
	if !strings.Contains(body, "Feature turned off") || !strings.Contains(body, `name="enabled" value="on"`) {
		t.Fatalf("off state not shown:\n%s", body)
	}
	if code, loc := b.noFollow(http.MethodPost, "/settings/features/discord", url.Values{"enabled": {"on"}}); code != http.StatusSeeOther || loc != "/settings/features?ok=feature_on" {
		t.Fatalf("turn on: %d %q", code, loc)
	}
	if u, _ = h.Get(ctx); !users.Enabled(u, "discord") || u.Version != before.Version+2 {
		t.Fatalf("after on: %+v", u)
	}

	code, body := b.post("/settings/features/email", url.Values{"enabled": {"on"}})
	if code != http.StatusBadRequest || !strings.Contains(body, "Email isn&#39;t available yet.") {
		t.Fatalf("enable email: %d\n%s", code, body)
	}
	if after, _ := h.Get(ctx); users.Enabled(after, "email") || after.Version != u.Version {
		t.Fatalf("email enable changed something: %+v", after)
	}

	if code, _ := b.post("/settings/features/nope", url.Values{"enabled": {"on"}}); code != http.StatusNotFound {
		t.Fatalf("unknown feature: %d", code)
	}
}

func TestDiscordInstallSteps(t *testing.T) {
	const install = "https://discord.com/oauth2/authorize?client_id=123456789012345678&scope=bot&permissions=274877975616"
	steps := []string{"Add tobee to a server you manage", "Link your Discord account by DMing tobee the code below",
		"Add the channels tobee should answer in"}

	s := newSiteWith(t, Config{Backend: fakeBackend{install: backend.Install{ApplicationID: "123456789012345678", InstallURL: install}}})
	s.user("jake")
	code, body := s.signIn("jake").get("/settings/integrations")
	if code != http.StatusOK || !strings.Contains(body, `href="`+template.HTMLEscapeString(install)+`"`) ||
		!strings.Contains(body, "Add tobee to a Discord server") || strings.Contains(body, "Ask the operator") {
		t.Fatalf("install link missing (%d):\n%s", code, body)
	}
	for _, st := range steps {
		if !strings.Contains(body, st) {
			t.Fatalf("step %q missing:\n%s", st, body)
		}
	}

	for name, err := range map[string]error{"not configured": backend.ErrNotConfigured, "backend error": errors.New("backend: status 502")} {
		s = newSiteWith(t, Config{Backend: fakeBackend{err: err}})
		s.user("jake")
		code, body = s.signIn("jake").get("/settings/integrations")
		if code != http.StatusOK || strings.Contains(body, "discord.com/oauth2") || !strings.Contains(body, "Ask the operator to add tobee to your server") {
			t.Fatalf("%s (%d):\n%s", name, code, body)
		}
		for _, st := range steps {
			if !strings.Contains(body, st) {
				t.Fatalf("step %q missing (%s):\n%s", st, name, body)
			}
		}
	}
}

// Deploy independence: the page renders while the agent is down, failing or slow.
func TestIntegrationsRendersWhenBackendFails(t *testing.T) {
	release := make(chan struct{})
	slow := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case <-release:
		case <-r.Context().Done():
		}
	}))
	defer slow.Close()
	defer close(release)
	failing := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, `{"error":"internal"}`, http.StatusInternalServerError)
	}))
	defer failing.Close()
	down := httptest.NewServer(http.NotFoundHandler())
	down.Close()

	for name, base := range map[string]string{"5xx": failing.URL, "unreachable": down.URL, "slow": slow.URL} {
		s := newSiteWith(t, Config{Backend: backend.New(base, nil)})
		s.user("jake")
		b := s.signIn("jake")
		start := time.Now()
		code, body := b.get("/settings/integrations")
		if code != http.StatusOK || !strings.Contains(body, "Ask the operator to add tobee to your server") {
			t.Fatalf("%s (%d):\n%s", name, code, body)
		}
		if d := time.Since(start); d > 3*time.Second {
			t.Fatalf("%s: page took %s", name, d)
		}
	}
}

func TestDiscordChannels(t *testing.T) {
	s := newSite(t)
	me := s.user("jake")
	other := s.user("other")
	ctx := context.Background()
	theirs, _ := s.svc.AddDiscordChannel(ctx, other.ID, "999999999999999999", "theirs")
	b := s.signIn("jake")

	_, body := b.get("/settings/integrations")
	if !strings.Contains(body, `action="/settings/integrations/discord/channels"`) || !strings.Contains(body, "No channels yet") ||
		strings.Contains(body, "999999999999999999") {
		t.Fatalf("empty channel list:\n%s", body)
	}

	if code, loc := b.noFollow(http.MethodPost, "/settings/integrations/discord/channels", url.Values{"channel_id": {" 123456789012345678 "}, "label": {"general"}}); code != http.StatusSeeOther || loc != "/settings/integrations?ok=channel_added" {
		t.Fatalf("add: %d %q", code, loc)
	}
	_, body = b.get("/settings/integrations?ok=channel_added")
	if !strings.Contains(body, "Channel added.") || !strings.Contains(body, ">general<") || !strings.Contains(body, ">123456789012345678<") {
		t.Fatalf("added channel not listed:\n%s", body)
	}

	code, body := b.post("/settings/integrations/discord/channels", url.Values{"channel_id": {"not-a-channel"}, "label": {"typed"}})
	if code != http.StatusBadRequest || !strings.Contains(body, "That doesn&#39;t look like a Discord channel ID.") ||
		!strings.Contains(body, `value="not-a-channel"`) || !strings.Contains(body, `value="typed"`) {
		t.Fatalf("bad id: %d\n%s", code, body)
	}
	code, body = b.post("/settings/integrations/discord/channels", url.Values{"channel_id": {"123456789012345678"}})
	if code != http.StatusBadRequest || !strings.Contains(body, "That channel is already added.") {
		t.Fatalf("duplicate: %d\n%s", code, body)
	}

	if code, _ := b.post("/settings/integrations/discord/channels/"+strconv.FormatInt(theirs.ID, 10)+"/delete", url.Values{}); code != http.StatusNotFound {
		t.Fatalf("remove other's channel: %d", code)
	}
	if cs, _ := s.svc.DB.For(other.ID).DiscordChannels(ctx); len(cs) != 1 {
		t.Fatalf("other's channel removed: %+v", cs)
	}

	mine, _ := s.svc.DB.For(me.ID).DiscordChannels(ctx)
	if code, loc := b.noFollow(http.MethodPost, "/settings/integrations/discord/channels/"+strconv.FormatInt(mine[0].ID, 10)+"/delete", url.Values{}); code != http.StatusSeeOther || loc != "/settings/integrations?ok=channel_removed" {
		t.Fatalf("remove: %d %q", code, loc)
	}
	if cs, _ := s.svc.DB.For(me.ID).DiscordChannels(ctx); len(cs) != 0 {
		t.Fatalf("not removed: %+v", cs)
	}
	if _, body = b.get("/settings/integrations?ok=channel_removed"); !strings.Contains(body, "Channel removed.") {
		t.Fatal("removed notice missing")
	}
}

func TestIntegrationsSaysWhenDiscordIsOff(t *testing.T) {
	s := newSite(t)
	me := s.user("jake")
	b := s.signIn("jake")
	if _, body := b.get("/settings/integrations"); strings.Contains(body, "Discord is turned off") {
		t.Fatalf("notice shown while on:\n%s", body)
	}
	s.svc.SetFeature(context.Background(), me.ID, "discord", false)
	_, body := b.get("/settings/integrations")
	if !strings.Contains(body, "Discord is turned off — turn it on in") || !strings.Contains(body, `href="/settings/features"`) {
		t.Fatalf("off notice missing:\n%s", body)
	}
	if code, loc := b.noFollow(http.MethodPost, "/settings/integrations/discord/channels", url.Values{"channel_id": {"123456789012345678"}}); code != http.StatusSeeOther || loc != "/settings/integrations?ok=channel_added" {
		t.Fatalf("add while off: %d %q", code, loc)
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
	if _, err := s.svc.Authenticate(context.Background(), "jake@example.com", "a new password"); err != nil {
		t.Fatal("new password not stored")
	}
}

func TestDeleteOwnAccount(t *testing.T) {
	s := newSite(t)
	me := s.user("jake")
	b := s.signIn("jake")
	if code, _ := b.post("/settings/delete", url.Values{"confirm_email": {"someone@example.com"}}); code != http.StatusBadRequest {
		t.Fatalf("wrong confirmation: %d", code)
	}
	if _, body := b.post("/settings/delete", url.Values{"confirm_email": {" Jake@Example.com"}}); !strings.Contains(body, "Sign in") {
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

var linkCodeRe = regexp.MustCompile(`TOBEE-[A-Z0-9]{4}-[A-Z0-9]{4}`)

func TestStartLinkShowsACodeOnce(t *testing.T) {
	s := newSite(t)
	me := s.user("jake")
	b := s.signIn("jake")
	if _, body := b.get("/settings/integrations"); !strings.Contains(body, "Link an account") {
		t.Fatalf("no link form:\n%s", body)
	}
	if code, _ := b.post("/settings/link", url.Values{"csrf": {"wrong"}}); code != http.StatusForbidden {
		t.Fatalf("link without csrf: %d", code)
	}
	code, body := b.post("/settings/link", url.Values{})
	linkCode := linkCodeRe.FindString(body)
	if code != http.StatusOK || linkCode == "" {
		t.Fatalf("start link: %d\n%s", code, body)
	}
	_, body = b.get("/settings/integrations")
	if strings.Contains(body, linkCode) || !strings.Contains(body, "A link code is waiting until") {
		t.Fatalf("reload should show only that a code is pending:\n%s", body)
	}
	if _, err := s.svc.ConfirmLink(context.Background(), "discord", "77", linkCode); err != nil {
		t.Fatal(err)
	}
	_, body = b.get("/settings/integrations")
	if !strings.Contains(body, "<td>77</td>") || strings.Contains(body, "by the operator") || strings.Contains(body, "waiting until") {
		t.Fatalf("linked account not shown as verified:\n%s", body)
	}
	s.svc.Link(context.Background(), me.ID, "email", "jake@example.com")
	if _, body = b.get("/settings/integrations"); !strings.Contains(body, "by the operator") {
		t.Fatalf("backend link not marked:\n%s", body)
	}
}

func TestPagesHaveTheirTitleAndNoNameHeading(t *testing.T) {
	s := newSite(t)
	s.user("jake")
	anon := s.newBrowser()
	for path, title := range map[string]string{"/login": "Sign in", "/signup": "Create your account"} {
		code, body := anon.get(path)
		if code != http.StatusOK || titleOf(body) != title+" · tobee" || !strings.Contains(body, "<h1>"+title+"</h1>") {
			t.Fatalf("%s: %d %q\n%s", path, code, titleOf(body), body)
		}
	}

	b := s.signIn("jake")
	pages := []struct{ path, title string }{
		{"/settings/user", "User Settings"},
		{"/settings", "Settings"},
		{"/settings/integrations", "Integrations"},
		{"/settings/features", "Features"},
	}
	for _, p := range pages {
		code, body := b.get(p.path)
		if code != http.StatusOK || titleOf(body) != p.title+" · tobee" {
			t.Fatalf("%s: %d %q", p.path, code, titleOf(body))
		}
		if strings.Count(body, "<h1>") != 1 || !strings.Contains(body, "<h1>"+p.title+"</h1>") {
			t.Fatalf("%s: h1 isn't the title:\n%s", p.path, body)
		}
		if strings.Contains(body, "<h1>jake") || strings.Contains(body, "<small>") {
			t.Fatalf("%s: names the user in a heading:\n%s", p.path, body)
		}
		for _, q := range pages {
			link := `href="` + q.path + `"`
			current := link + ` aria-current="page"`
			if !strings.Contains(body, link) || strings.Contains(body, current) != (q == p) {
				t.Fatalf("%s: sub-nav entry for %s wrong:\n%s", p.path, q.path, body)
			}
		}
	}
	if _, body := b.get("/settings"); !strings.Contains(body, "No settings here yet.") {
		t.Fatalf("general settings empty state missing:\n%s", body)
	}
	if _, body := b.get("/settings/user"); !strings.Contains(body, `action="/settings/user"`) ||
		!strings.Contains(body, `action="/settings/password"`) || !strings.Contains(body, `action="/settings/delete"`) {
		t.Fatalf("user settings forms:\n%s", body)
	}
}

func TestRedirectsLandOnTheirPage(t *testing.T) {
	s := newSite(t)
	me := s.user("jake")
	b := s.newBrowser()
	if code, loc := b.noFollow(http.MethodPost, "/login", url.Values{"email": {email("jake")}, "password": {"correct horse"}}); code != http.StatusSeeOther || loc != "/settings/user" {
		t.Fatalf("after sign-in: %d %q", code, loc)
	}
	b.get("/settings/user")
	if code, loc := b.noFollow(http.MethodGet, "/", nil); code != http.StatusSeeOther || loc != "/settings/user" {
		t.Fatalf("home: %d %q", code, loc)
	}
	if code, loc := b.noFollow(http.MethodPost, "/settings/user", url.Values{"version": {"1"}, "first_name": {"Jake"}, "timezone": {"UTC"}, "locale": {"en-US"}}); code != http.StatusSeeOther || loc != "/settings/user?ok=saved" {
		t.Fatalf("save: %d %q", code, loc)
	}
	if _, body := b.get("/settings/user?ok=saved"); !strings.Contains(body, "Settings saved") {
		t.Fatal("saved notice not shown on user settings")
	}

	s.svc.Link(context.Background(), me.ID, "discord", "77")
	links, _ := s.svc.DB.For(me.ID).Integrations(context.Background())
	if code, loc := b.noFollow(http.MethodPost, "/settings/integrations/"+strconv.FormatInt(links[0].ID, 10)+"/delete", url.Values{}); code != http.StatusSeeOther || loc != "/settings/integrations?ok=unlinked" {
		t.Fatalf("unlink: %d %q", code, loc)
	}
	if _, body := b.get("/settings/integrations?ok=unlinked"); !strings.Contains(body, "Account unlinked") {
		t.Fatal("unlinked notice not shown on integrations")
	}
	if code, body := b.post("/settings/link", url.Values{}); code != http.StatusOK || titleOf(body) != "Integrations · tobee" || linkCodeRe.FindString(body) == "" {
		t.Fatalf("link code page: %d %q", code, titleOf(body))
	}

	if code, loc := b.noFollow(http.MethodPost, "/settings/password", url.Values{"current": {"correct horse"}, "password": {"a new password"}, "confirm": {"a new password"}}); code != http.StatusSeeOther || loc != "/settings/user" {
		t.Fatalf("password: %d %q", code, loc)
	}

	b = s.signInWith("jake", "a new password")
	if code, loc := b.noFollow(http.MethodPost, "/settings/delete", url.Values{"confirm_email": {email("jake")}}); code != http.StatusSeeOther || loc != "/settings/user" {
		t.Fatalf("delete: %d %q", code, loc)
	}
}

func TestSignUpLandsOnUserSettings(t *testing.T) {
	s := newSite(t)
	b := s.newBrowser()
	b.get("/signup")
	code, loc := b.noFollow(http.MethodPost, "/signup", url.Values{"email": {email("jake")}, "first_name": {"Jake"},
		"password": {"correct horse"}, "confirm": {"correct horse"}})
	if code != http.StatusSeeOther || loc != "/settings/user?ok=welcome" {
		t.Fatalf("after sign-up: %d %q", code, loc)
	}
}

func TestLocaleDropdown(t *testing.T) {
	s := newSite(t)
	me := s.user("jake")
	b := s.signIn("jake")
	_, body := b.get("/settings/user")
	if !strings.Contains(body, `<select name="locale"`) || !strings.Contains(body, `<option value="en-US" selected>English (United States)</option>`) {
		t.Fatalf("no locale select with en-US selected:\n%s", body)
	}
	if strings.Contains(body, "(current)") {
		t.Fatalf("listed locale shown as extra option:\n%s", body)
	}

	code, body := b.post("/settings/user", url.Values{"version": {"1"}, "first_name": {"Jake"}, "timezone": {"UTC"}, "locale": {"xx-YY"}})
	if code != http.StatusBadRequest || !strings.Contains(body, "Pick a locale from the list.") {
		t.Fatalf("forged locale: %d\n%s", code, body)
	}
	if code, body = b.post("/settings/user", url.Values{"version": {"1"}, "first_name": {"Jake"}, "timezone": {"UTC"}, "locale": {"fr-CA"}}); code != http.StatusOK {
		t.Fatalf("listed locale: %d\n%s", code, body)
	}
	if !strings.Contains(body, `<option value="fr-CA" selected>French (Canada)</option>`) {
		t.Fatalf("saved locale not selected:\n%s", body)
	}

	ctx := context.Background()
	u, err := s.svc.DB.For(me.ID).Get(ctx)
	if err != nil {
		t.Fatal(err)
	}
	set := u.Settings
	set.Locale = "en-ZZ"
	if _, err := s.svc.DB.For(me.ID).UpdateSettings(ctx, u.Version, set); err != nil {
		t.Fatal(err)
	}
	_, body = b.get("/settings/user")
	if !strings.Contains(body, `<option value="en-ZZ" selected>en-ZZ (current)</option>`) {
		t.Fatalf("unlisted stored locale not offered:\n%s", body)
	}
	if code, _ = b.post("/settings/user", url.Values{"version": {"3"}, "first_name": {"Jacob"}, "timezone": {"UTC"}, "locale": {"en-ZZ"}}); code != http.StatusOK {
		t.Fatalf("save with unlisted stored locale: %d", code)
	}
	if got, err := s.svc.DB.For(me.ID).Get(ctx); err != nil || got.FirstName != "Jacob" || got.Locale != "en-ZZ" {
		t.Fatalf("stored: %+v, %v", got, err)
	}
}
