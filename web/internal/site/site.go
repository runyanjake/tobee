package site

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"embed"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"html/template"
	"io/fs"
	"log/slog"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/runyanjake/tobee/internal/store"
	"github.com/runyanjake/tobee/internal/users"
)

//go:embed templates/*.html assets/*
var files embed.FS

const (
	cookieName = "tobee_session"
	sessionTTL = 7 * 24 * time.Hour
)

type Config struct {
	Users *users.Service

	SecureCookie bool

	SignupDisabled bool

	SignupCode string

	TrustProxy bool

	// Public application ID, not a secret; empty hides the install link.
	DiscordApplicationID string
}

type Server struct {
	cfg      Config
	pages    map[string]*template.Template
	mux      *http.ServeMux
	throttle *throttle
}

func New(cfg Config) (*Server, error) {
	s := &Server{cfg: cfg, pages: map[string]*template.Template{}, mux: http.NewServeMux(), throttle: newThrottle()}
	for page := range titles {
		t, err := template.New("").Funcs(funcs).ParseFS(files, "templates/layout.html", "templates/"+page+".html")
		if err != nil {
			return nil, err
		}
		s.pages[page] = t
	}
	assets, _ := fs.Sub(files, "assets")
	s.mux.Handle("GET /assets/", http.StripPrefix("/assets/", http.FileServerFS(assets)))
	s.mux.HandleFunc("GET /healthz", s.healthz)
	s.mux.HandleFunc("GET /login", s.loginPage)
	s.mux.HandleFunc("POST /login", s.login)
	s.mux.HandleFunc("POST /logout", s.authed(s.logout))
	s.mux.HandleFunc("GET /signup", s.signupPage)
	s.mux.HandleFunc("POST /signup", s.signup)

	s.mux.HandleFunc("GET /{$}", s.authed(s.home))
	for _, item := range settingsNav {
		s.mux.HandleFunc("GET "+item.Path, s.authed(s.showPage(item.Page)))
	}
	s.mux.HandleFunc("POST /settings/user", s.authed(s.updateSettings))
	s.mux.HandleFunc("POST /settings/password", s.authed(s.setPassword))
	s.mux.HandleFunc("POST /settings/link", s.authed(s.startLink))
	s.mux.HandleFunc("POST /settings/integrations/{iid}/delete", s.authed(s.unlink))
	s.mux.HandleFunc("POST /settings/integrations/discord/channels", s.authed(s.addChannel))
	s.mux.HandleFunc("POST /settings/integrations/discord/channels/{cid}/delete", s.authed(s.removeChannel))
	s.mux.HandleFunc("POST /settings/features/{key}", s.authed(s.setFeature))
	s.mux.HandleFunc("POST /settings/delete", s.authed(s.deleteAccount))
	return s, nil
}

func (s *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	h := w.Header()
	h.Set("Content-Security-Policy", "default-src 'self'; form-action 'self'; frame-ancestors 'none'")
	h.Set("X-Content-Type-Options", "nosniff")
	h.Set("Referrer-Policy", "same-origin")
	s.mux.ServeHTTP(w, r)
}

func (s *Server) Serve(ctx context.Context, addr string) error {
	srv := &http.Server{Addr: addr, Handler: s, ReadHeaderTimeout: 10 * time.Second}
	go func() {
		<-ctx.Done()
		shut, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		srv.Shutdown(shut)
	}()
	slog.Info("web: listening", "addr", addr)
	if err := srv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
		return err
	}
	return nil
}

func (s *Server) healthz(w http.ResponseWriter, r *http.Request) {
	if err := s.cfg.Users.DB.Ping(r.Context()); err != nil {
		slog.Error("web: health check failed", "err", err)
		http.Error(w, "database unavailable", http.StatusServiceUnavailable)
		return
	}
	w.Write([]byte("ok\n"))
}

const (
	pageUser         = "settings_user"
	pageGeneral      = "settings_general"
	pageIntegrations = "settings_integrations"
	pageFeatures     = "settings_features"
)

// Each page's <title> and its single <h1>.
var titles = map[string]string{
	"login":          "Sign in",
	"signup":         "Create your account",
	pageUser:         "User Settings",
	pageGeneral:      "Settings",
	pageIntegrations: "Integrations",
	pageFeatures:     "Features",
}

type navItem struct{ Page, Path string }

// The settings pages in sub-nav order; New registers a GET route for each.
var settingsNav = []navItem{
	{pageUser, "/settings/user"},
	{pageGeneral, "/settings"},
	{pageIntegrations, "/settings/integrations"},
	{pageFeatures, "/settings/features"},
}

type request struct {
	me   store.User
	csrf string
	tok  string
}

type authedHandler func(w http.ResponseWriter, r *http.Request, rq request)

// Every POST must carry the session's CSRF token.
func (s *Server) authed(h authedHandler) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		c, err := r.Cookie(cookieName)
		if err != nil {
			http.Redirect(w, r, "/login", http.StatusSeeOther)
			return
		}
		tok := hashToken(c.Value)
		admin := s.cfg.Users.DB.Admin()
		sess, err := admin.WebSession(r.Context(), tok)
		if err != nil {
			http.Redirect(w, r, "/login", http.StatusSeeOther)
			return
		}
		me, err := admin.User(r.Context(), sess.UserID)
		if err != nil || me.Status != store.StatusActive {
			admin.DeleteWebSession(r.Context(), tok)
			http.Redirect(w, r, "/login", http.StatusSeeOther)
			return
		}
		if r.Method == http.MethodPost &&
			subtle.ConstantTimeCompare([]byte(r.PostFormValue("csrf")), []byte(sess.CSRF)) != 1 {
			slog.Warn("web: csrf mismatch", "user", me.ID, "path", r.URL.Path)
			http.Error(w, "This form expired. Go back, reload the page and try again.", http.StatusForbidden)
			return
		}
		h(w, r, request{me: me, csrf: sess.CSRF, tok: tok})
	}
}

func (s *Server) loginPage(w http.ResponseWriter, r *http.Request) {
	s.render(w, http.StatusOK, "login", map[string]any{"Signup": !s.cfg.SignupDisabled})
}

func (s *Server) login(w http.ResponseWriter, r *http.Request) {
	email := r.PostFormValue("email")
	login, ip := store.NormalizeEmail(email), clientIP(r, s.cfg.TrustProxy)
	refuse := func() {
		s.render(w, http.StatusUnauthorized, "login", map[string]any{
			"Error": "Wrong email or password.", "Email": email, "Signup": !s.cfg.SignupDisabled})
	}
	// A throttled attempt gets the same answer as a wrong password and its
	// password is never checked, so the limit can't be used as an oracle.
	if by := s.throttle.attempt(login, ip); by != "" {
		slog.Warn("authz: denied", "reason", "rate_limited", "by", by, "ip", ip)
		refuse()
		return
	}
	u, err := s.cfg.Users.Authenticate(r.Context(), email, r.PostFormValue("password"))
	if err != nil {
		slog.Warn("web: sign-in failed", "ip", ip)
		refuse()
		return
	}
	s.throttle.succeeded(login, ip)
	s.startSession(w, r, u.ID, "/settings/user")
}

func (s *Server) startSession(w http.ResponseWriter, r *http.Request, userID, next string) {
	token, csrf := randomToken(), randomToken()
	sess := store.WebSession{UserID: userID, CSRF: csrf, Expires: time.Now().Add(sessionTTL)}
	if err := s.cfg.Users.DB.Admin().CreateWebSession(r.Context(), hashToken(token), sess); err != nil {
		s.fail(w, err)
		return
	}
	http.SetCookie(w, &http.Cookie{Name: cookieName, Value: token, Path: "/", Expires: sess.Expires,
		HttpOnly: true, Secure: s.cfg.SecureCookie, SameSite: http.SameSiteLaxMode})
	slog.Info("web: signed in", "user", userID)
	http.Redirect(w, r, next, http.StatusSeeOther)
}

func (s *Server) signupPage(w http.ResponseWriter, r *http.Request) {
	if s.cfg.SignupDisabled {
		http.NotFound(w, r)
		return
	}
	s.render(w, http.StatusOK, "signup", map[string]any{"NeedCode": s.cfg.SignupCode != ""})
}

func (s *Server) signup(w http.ResponseWriter, r *http.Request) {
	if s.cfg.SignupDisabled {
		http.NotFound(w, r)
		return
	}
	n := users.NewUser{
		Email:     r.PostFormValue("email"),
		FirstName: r.PostFormValue("first_name"),
		LastName:  r.PostFormValue("last_name"),
		Password:  r.PostFormValue("password"),
	}
	again := func(code int, msg string) {
		s.render(w, code, "signup", map[string]any{"Error": msg, "NeedCode": s.cfg.SignupCode != "",
			"Email": n.Email, "FirstName": n.FirstName, "LastName": n.LastName})
	}
	if s.cfg.SignupCode != "" &&
		subtle.ConstantTimeCompare([]byte(r.PostFormValue("code")), []byte(s.cfg.SignupCode)) != 1 {
		slog.Warn("web: sign-up refused", "reason", "wrong code")
		again(http.StatusForbidden, "That invite code isn't right.")
		return
	}
	if n.Password != r.PostFormValue("confirm") {
		again(http.StatusBadRequest, "The passwords don't match.")
		return
	}
	u, err := s.cfg.Users.SignUp(r.Context(), n)
	if err != nil {
		again(statusFor(err), userError(err))
		return
	}
	s.startSession(w, r, u.ID, "/settings/user?ok=welcome")
}

func (s *Server) logout(w http.ResponseWriter, r *http.Request, rq request) {
	s.cfg.Users.DB.Admin().DeleteWebSession(r.Context(), rq.tok)
	http.SetCookie(w, &http.Cookie{Name: cookieName, Value: "", Path: "/", MaxAge: -1,
		HttpOnly: true, Secure: s.cfg.SecureCookie, SameSite: http.SameSiteLaxMode})
	http.Redirect(w, r, "/login", http.StatusSeeOther)
}

func (s *Server) home(w http.ResponseWriter, r *http.Request, rq request) {
	http.Redirect(w, r, "/settings/user", http.StatusSeeOther)
}

func (s *Server) showPage(page string) authedHandler {
	return func(w http.ResponseWriter, r *http.Request, rq request) {
		s.settingsPage(w, r, rq, page, http.StatusOK, "", nil)
	}
}

// Only these fixed messages can be shown after a redirect, so nothing from the
// query string is echoed into the page.
var notices = map[string]string{
	"welcome":         "Welcome to tobee. Your account is ready.",
	"saved":           "Settings saved. tobee uses them from your next message.",
	"unlinked":        "Account unlinked.",
	"feature_on":      "Feature turned on. tobee uses it from your next message.",
	"feature_off":     "Feature turned off. tobee stops using it from your next message.",
	"channel_added":   "Channel added.",
	"channel_removed": "Channel removed.",
}

func (s *Server) settingsPage(w http.ResponseWriter, r *http.Request, rq request, page string, code int, msg string, form *store.Settings) {
	data, err := s.settingsData(r, rq, page)
	if err != nil {
		s.fail(w, err)
		return
	}
	if form != nil {
		// Only the user page re-renders a rejected form.
		u := data["User"].(*store.User)
		data["Locales"] = localeOptions(u.Locale, form.Locale)
		u.Settings = *form
	}
	data["Error"] = msg
	s.render(w, code, page, data)
}

// Each settings page loads only what it shows.
func (s *Server) settingsData(r *http.Request, rq request, page string) (map[string]any, error) {
	data := map[string]any{"Me": rq.me, "CSRF": rq.csrf, "Notice": notices[r.URL.Query().Get("ok")]}
	if page == pageGeneral {
		return data, nil
	}
	h := s.cfg.Users.DB.For(rq.me.ID)
	u, err := h.Get(r.Context())
	if err != nil {
		return nil, err
	}
	data["User"] = &u
	switch page {
	case pageUser:
		data["Locales"] = localeOptions(u.Locale, u.Locale)
	case pageFeatures:
		data["Features"] = featureRows(u)
	case pageIntegrations:
		if data["Links"], err = h.Integrations(r.Context()); err != nil {
			return nil, err
		}
		if data["Channels"], err = h.DiscordChannels(r.Context()); err != nil {
			return nil, err
		}
		if exp, ok := s.cfg.Users.PendingLink(r.Context(), u.ID); ok {
			data["PendingUntil"] = exp.In(users.Location(u, time.Local))
		}
		data["DiscordOn"] = users.Enabled(u, discordFeature)
		data["InstallURL"] = discordInstallURL(s.cfg.DiscordApplicationID)
	}
	return data, nil
}

type localeOption struct {
	Tag, Name string
	Selected  bool
}

// A stored locale missing from the list stays an option, so saving other fields keeps it.
func localeOptions(stored, selected string) []localeOption {
	opts := make([]localeOption, 0, len(users.Locales)+1)
	if stored != "" && !users.IsLocale(stored) {
		opts = append(opts, localeOption{stored, stored + " (current)", stored == selected})
	}
	for _, l := range users.Locales {
		opts = append(opts, localeOption{l.Tag, l.Name, l.Tag == selected})
	}
	return opts
}

type featureRow struct {
	users.Feature
	On bool
}

func featureRows(u store.User) []featureRow {
	rows := make([]featureRow, len(users.Features))
	for i, f := range users.Features {
		rows[i] = featureRow{f, users.Enabled(u, f.Key)}
	}
	return rows
}

const discordFeature = "discord"

// Least privilege for what the bot calls: View Channels 1024, Send Messages 2048,
// Add Reactions 64, Read Message History 65536, Send Messages in Threads 274877906944.
const discordInstallPermissions = "274877975616"

func discordInstallURL(appID string) string {
	if appID == "" {
		return ""
	}
	return "https://discord.com/oauth2/authorize?client_id=" + url.QueryEscape(appID) +
		"&scope=bot&permissions=" + discordInstallPermissions
}

// The code is shown only in this response: it is stored hashed, and a redirect
// would put it in a URL.
func (s *Server) startLink(w http.ResponseWriter, r *http.Request, rq request) {
	code, _, err := s.cfg.Users.StartLink(r.Context(), rq.me.ID)
	if err != nil {
		s.fail(w, err)
		return
	}
	data, err := s.settingsData(r, rq, pageIntegrations)
	if err != nil {
		s.fail(w, err)
		return
	}
	data["LinkCode"] = code
	data["LinkMinutes"] = int(users.LinkCodeTTL.Minutes())
	w.Header().Set("Cache-Control", "no-store")
	s.render(w, http.StatusOK, pageIntegrations, data)
}

func (s *Server) updateSettings(w http.ResponseWriter, r *http.Request, rq request) {
	version, _ := strconv.ParseInt(r.PostFormValue("version"), 10, 64)
	set := store.Settings{
		FirstName: r.PostFormValue("first_name"),
		LastName:  r.PostFormValue("last_name"),
		Timezone:  r.PostFormValue("timezone"),
		Locale:    r.PostFormValue("locale"),
	}
	_, err := s.cfg.Users.Update(r.Context(), rq.me.ID, version, set)
	switch {
	case err == nil:
		http.Redirect(w, r, "/settings/user?ok=saved", http.StatusSeeOther)
	case errors.Is(err, store.ErrStale):
		s.settingsPage(w, r, rq, pageUser, http.StatusConflict,
			"Your settings were changed somewhere else after you opened this page. This is the current version; make your change again.", nil)
	default:
		s.settingsPage(w, r, rq, pageUser, statusFor(err), userError(err), &set)
	}
}

func (s *Server) setPassword(w http.ResponseWriter, r *http.Request, rq request) {
	if !s.cfg.Users.VerifyPassword(r.Context(), rq.me.Email, r.PostFormValue("current")) {
		s.settingsPage(w, r, rq, pageUser, http.StatusBadRequest, "Your current password isn't right.", nil)
		return
	}
	if r.PostFormValue("password") != r.PostFormValue("confirm") {
		s.settingsPage(w, r, rq, pageUser, http.StatusBadRequest, "The new passwords don't match.", nil)
		return
	}
	if err := s.cfg.Users.SetPassword(r.Context(), rq.me.ID, r.PostFormValue("password")); err != nil {
		s.settingsPage(w, r, rq, pageUser, statusFor(err), userError(err), nil)
		return
	}
	// Changing the password ends every session, so this lands on sign-in.
	http.Redirect(w, r, "/settings/user", http.StatusSeeOther)
}

func (s *Server) unlink(w http.ResponseWriter, r *http.Request, rq request) {
	iid, _ := strconv.ParseInt(r.PathValue("iid"), 10, 64)
	if err := s.cfg.Users.Unlink(r.Context(), rq.me.ID, iid); err != nil {
		s.settingsPage(w, r, rq, pageIntegrations, statusFor(err), userError(err), nil)
		return
	}
	http.Redirect(w, r, "/settings/integrations?ok=unlinked", http.StatusSeeOther)
}

func (s *Server) setFeature(w http.ResponseWriter, r *http.Request, rq request) {
	key := r.PathValue("key")
	if _, ok := users.FeatureByKey(key); !ok {
		http.NotFound(w, r)
		return
	}
	on := r.PostFormValue("enabled") == "on"
	if err := s.cfg.Users.SetFeature(r.Context(), rq.me.ID, key, on); err != nil {
		s.settingsPage(w, r, rq, pageFeatures, statusFor(err), userError(err), nil)
		return
	}
	ok := "feature_off"
	if on {
		ok = "feature_on"
	}
	http.Redirect(w, r, "/settings/features?ok="+ok, http.StatusSeeOther)
}

func (s *Server) addChannel(w http.ResponseWriter, r *http.Request, rq request) {
	channelID, label := r.PostFormValue("channel_id"), r.PostFormValue("label")
	_, err := s.cfg.Users.AddDiscordChannel(r.Context(), rq.me.ID, channelID, label)
	if err == nil {
		http.Redirect(w, r, "/settings/integrations?ok=channel_added", http.StatusSeeOther)
		return
	}
	data, derr := s.settingsData(r, rq, pageIntegrations)
	if derr != nil {
		s.fail(w, derr)
		return
	}
	data["Error"], data["ChannelID"], data["Label"] = userError(err), channelID, label
	s.render(w, statusFor(err), pageIntegrations, data)
}

func (s *Server) removeChannel(w http.ResponseWriter, r *http.Request, rq request) {
	cid, _ := strconv.ParseInt(r.PathValue("cid"), 10, 64)
	if err := s.cfg.Users.RemoveDiscordChannel(r.Context(), rq.me.ID, cid); err != nil {
		s.settingsPage(w, r, rq, pageIntegrations, statusFor(err), userError(err), nil)
		return
	}
	http.Redirect(w, r, "/settings/integrations?ok=channel_removed", http.StatusSeeOther)
}

func (s *Server) deleteAccount(w http.ResponseWriter, r *http.Request, rq request) {
	if store.NormalizeEmail(r.PostFormValue("confirm_email")) != rq.me.Email {
		s.settingsPage(w, r, rq, pageUser, http.StatusBadRequest, "Type your email to confirm deleting your account.", nil)
		return
	}
	if err := s.cfg.Users.Delete(r.Context(), rq.me.ID); err != nil {
		s.settingsPage(w, r, rq, pageUser, statusFor(err), userError(err), nil)
		return
	}
	http.SetCookie(w, &http.Cookie{Name: cookieName, Value: "", Path: "/", MaxAge: -1,
		HttpOnly: true, Secure: s.cfg.SecureCookie, SameSite: http.SameSiteLaxMode})
	http.Redirect(w, r, "/settings/user", http.StatusSeeOther)
}

func (s *Server) render(w http.ResponseWriter, code int, page string, data map[string]any) {
	data["Title"], data["Page"] = titles[page], page
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.WriteHeader(code)
	if err := s.pages[page].ExecuteTemplate(w, "layout", data); err != nil {
		slog.Error("web: render failed", "page", page, "err", err)
	}
}

func (s *Server) fail(w http.ResponseWriter, err error) {
	slog.Error("web: request failed", "err", err)
	http.Error(w, "Something went wrong on our side.", http.StatusInternalServerError)
}

func userError(err error) string {
	switch {
	case errors.Is(err, store.ErrConflict):
		return "That email address or account is already in use."
	case errors.Is(err, store.ErrNotFound):
		return "That no longer exists."
	}
	msg := err.Error()
	if i := strings.LastIndex(msg, ": "); i >= 0 && strings.HasPrefix(msg, "store:") {
		msg = msg[i+2:]
	}
	return strings.ToUpper(msg[:1]) + msg[1:] + "."
}

func statusFor(err error) int {
	switch {
	case errors.Is(err, store.ErrNotFound):
		return http.StatusNotFound
	case errors.Is(err, store.ErrConflict), errors.Is(err, store.ErrStale):
		return http.StatusConflict
	}
	return http.StatusBadRequest
}

var funcs = template.FuncMap{
	"date":  func(t time.Time) string { return t.Format("2 Jan 2006") },
	"clock": func(t time.Time) string { return t.Format("15:04 MST") },
	"title": func(page string) string { return titles[page] },
	"nav":   func() []navItem { return settingsNav },
}

func randomToken() string {
	b := make([]byte, 32)
	if _, err := rand.Read(b); err != nil {
		panic(err)
	}
	return base64.RawURLEncoding.EncodeToString(b)
}

func hashToken(t string) string {
	h := sha256.Sum256([]byte(t))
	return hex.EncodeToString(h[:])
}
