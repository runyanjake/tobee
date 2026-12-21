// Package server is the settings web app: sign in, edit your own settings, and,
// as an owner, create, edit, link and delete users. It is a thin HTTP layer;
// every rule about who may change what lives in internal/users.
package server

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
	"slices"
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

// Config is the web app's setup.
type Config struct {
	Users *users.Service
	// SecureCookie marks the login cookie Secure; set it when served over HTTPS.
	SecureCookie bool
}

// Server serves the web app.
type Server struct {
	cfg   Config
	pages map[string]*template.Template
	mux   *http.ServeMux
}

// New parses the templates and builds the routes.
func New(cfg Config) (*Server, error) {
	s := &Server{cfg: cfg, pages: map[string]*template.Template{}, mux: http.NewServeMux()}
	for _, page := range []string{"login", "users", "user"} {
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
	s.mux.HandleFunc("GET /{$}", s.authed(s.home))
	s.mux.HandleFunc("GET /users", s.authed(s.listUsers))
	s.mux.HandleFunc("POST /users", s.authed(s.createUser))
	s.mux.HandleFunc("GET /users/{id}", s.authed(s.showUser))
	s.mux.HandleFunc("POST /users/{id}", s.authed(s.updateUser))
	s.mux.HandleFunc("POST /users/{id}/password", s.authed(s.setPassword))
	s.mux.HandleFunc("POST /users/{id}/delete", s.authed(s.deleteUser))
	s.mux.HandleFunc("POST /users/{id}/integrations", s.authed(s.link))
	s.mux.HandleFunc("POST /users/{id}/integrations/{iid}/delete", s.authed(s.unlink))
	return s, nil
}

func (s *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	h := w.Header()
	h.Set("Content-Security-Policy", "default-src 'self'; form-action 'self'; frame-ancestors 'none'")
	h.Set("X-Content-Type-Options", "nosniff")
	h.Set("Referrer-Policy", "same-origin")
	s.mux.ServeHTTP(w, r)
}

// Serve runs the web app on addr until ctx ends.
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

// healthz answers once the database is readable: what deploys check.
func (s *Server) healthz(w http.ResponseWriter, r *http.Request) {
	if _, err := s.cfg.Users.DB.Admin().CountOwners(r.Context()); err != nil {
		slog.Error("web: health check failed", "err", err)
		http.Error(w, "database unavailable", http.StatusServiceUnavailable)
		return
	}
	w.Write([]byte("ok\n"))
}

// --- auth --------------------------------------------------------------------

type request struct {
	me   store.User
	csrf string
	tok  string // token hash
}

type authedHandler func(w http.ResponseWriter, r *http.Request, rq request)

// authed resolves the signed-in user and checks CSRF on every POST.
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
	s.render(w, http.StatusOK, "login", map[string]any{})
}

func (s *Server) login(w http.ResponseWriter, r *http.Request) {
	login := r.PostFormValue("login")
	u, err := s.cfg.Users.Authenticate(r.Context(), login, r.PostFormValue("password"))
	if err != nil {
		slog.Warn("web: sign-in failed", "login", login)
		s.render(w, http.StatusUnauthorized, "login", map[string]any{"Error": "Wrong login or password.", "Login": login})
		return
	}
	token, csrf := randomToken(), randomToken()
	sess := store.WebSession{UserID: u.ID, CSRF: csrf, Expires: time.Now().Add(sessionTTL)}
	if err := s.cfg.Users.DB.Admin().CreateWebSession(r.Context(), hashToken(token), sess); err != nil {
		s.fail(w, err)
		return
	}
	http.SetCookie(w, &http.Cookie{Name: cookieName, Value: token, Path: "/", Expires: sess.Expires,
		HttpOnly: true, Secure: s.cfg.SecureCookie, SameSite: http.SameSiteLaxMode})
	slog.Info("web: signed in", "user", u.ID)
	http.Redirect(w, r, "/", http.StatusSeeOther)
}

func (s *Server) logout(w http.ResponseWriter, r *http.Request, rq request) {
	s.cfg.Users.DB.Admin().DeleteWebSession(r.Context(), rq.tok)
	http.SetCookie(w, &http.Cookie{Name: cookieName, Value: "", Path: "/", MaxAge: -1,
		HttpOnly: true, Secure: s.cfg.SecureCookie, SameSite: http.SameSiteLaxMode})
	http.Redirect(w, r, "/login", http.StatusSeeOther)
}

// --- pages -------------------------------------------------------------------

func (s *Server) home(w http.ResponseWriter, r *http.Request, rq request) {
	http.Redirect(w, r, "/users/"+rq.me.ID, http.StatusSeeOther)
}

func (s *Server) listUsers(w http.ResponseWriter, r *http.Request, rq request) {
	s.usersPage(w, r, rq, http.StatusOK, "", nil)
}

func (s *Server) usersPage(w http.ResponseWriter, r *http.Request, rq request, code int, msg string, form map[string]string) {
	if rq.me.Role != store.RoleOwner {
		s.forbidden(w)
		return
	}
	list, err := s.cfg.Users.DB.Admin().Users(r.Context())
	if err != nil {
		s.fail(w, err)
		return
	}
	s.render(w, code, "users", map[string]any{"Me": rq.me, "CSRF": rq.csrf, "Users": list, "Error": msg, "Form": form})
}

func (s *Server) createUser(w http.ResponseWriter, r *http.Request, rq request) {
	if rq.me.Role != store.RoleOwner {
		s.forbidden(w)
		return
	}
	n := users.NewUser{
		Login:       r.PostFormValue("login"),
		DisplayName: r.PostFormValue("display_name"),
		Role:        r.PostFormValue("role"),
		Password:    r.PostFormValue("password"),
	}
	u, err := s.cfg.Users.Create(r.Context(), n)
	if err != nil {
		form := map[string]string{"login": n.Login, "display_name": n.DisplayName, "role": n.Role}
		s.usersPage(w, r, rq, statusFor(err), userError(err), form)
		return
	}
	http.Redirect(w, r, "/users/"+u.ID+"?ok=created", http.StatusSeeOther)
}

func (s *Server) showUser(w http.ResponseWriter, r *http.Request, rq request) {
	s.userPage(w, r, rq, http.StatusOK, "", nil)
}

// notices are the only success messages a redirect can ask for, so nothing
// from the query string is echoed into the page.
var notices = map[string]string{
	"created":  "User created.",
	"saved":    "Settings saved. tobee uses them from your next message.",
	"password": "Password changed. Other browsers were signed out.",
	"linked":   "Account linked.",
	"unlinked": "Account unlinked.",
}

// userPage shows one user. form, when set, is a rejected edit to show again.
func (s *Server) userPage(w http.ResponseWriter, r *http.Request, rq request, code int, msg string, form *store.User) {
	id := r.PathValue("id")
	if rq.me.Role != store.RoleOwner && rq.me.ID != id {
		s.forbidden(w)
		return
	}
	h := s.cfg.Users.DB.For(id)
	u, err := h.Get(r.Context())
	if errors.Is(err, store.ErrNotFound) {
		http.NotFound(w, r)
		return
	}
	if err != nil {
		s.fail(w, err)
		return
	}
	links, err := h.Integrations(r.Context())
	if err != nil {
		s.fail(w, err)
		return
	}
	shown := u
	if form != nil {
		shown = *form
		shown.Version = u.Version
	}
	s.render(w, code, "user", map[string]any{
		"Me": rq.me, "CSRF": rq.csrf, "User": shown, "Links": links,
		"IsOwner": rq.me.Role == store.RoleOwner, "IsSelf": rq.me.ID == id,
		"Error": msg, "Notice": notices[r.URL.Query().Get("ok")],
	})
}

func (s *Server) updateUser(w http.ResponseWriter, r *http.Request, rq request) {
	id := r.PathValue("id")
	version, _ := strconv.ParseInt(r.PostFormValue("version"), 10, 64)
	set := store.Settings{
		DisplayName:  r.PostFormValue("display_name"),
		Role:         r.PostFormValue("role"),
		Status:       r.PostFormValue("status"),
		Timezone:     strings.TrimSpace(r.PostFormValue("timezone")),
		Locale:       strings.TrimSpace(r.PostFormValue("locale")),
		FeatureFlags: parseFlags(r.PostFormValue("feature_flags")),
	}
	_, err := s.cfg.Users.Update(r.Context(), rq.me, id, version, set)
	switch {
	case err == nil:
		http.Redirect(w, r, "/users/"+id+"?ok=saved", http.StatusSeeOther)
	case errors.Is(err, store.ErrStale):
		s.userPage(w, r, rq, http.StatusConflict,
			"These settings were changed somewhere else after you opened this page. This is the current version; make your change again.", nil)
	default:
		form := store.User{ID: id, Settings: set}
		if cur, gerr := s.cfg.Users.DB.For(id).Get(r.Context()); gerr == nil {
			form.Login = cur.Login
			if rq.me.Role != store.RoleOwner {
				form.Role, form.Status, form.FeatureFlags = cur.Role, cur.Status, cur.FeatureFlags
			}
		}
		s.userPage(w, r, rq, statusFor(err), userError(err), &form)
	}
}

func (s *Server) setPassword(w http.ResponseWriter, r *http.Request, rq request) {
	id := r.PathValue("id")
	if r.PostFormValue("password") != r.PostFormValue("confirm") {
		s.userPage(w, r, rq, http.StatusBadRequest, "The passwords don't match.", nil)
		return
	}
	if err := s.cfg.Users.SetPassword(r.Context(), rq.me, id, r.PostFormValue("password")); err != nil {
		s.userPage(w, r, rq, statusFor(err), userError(err), nil)
		return
	}
	if id == rq.me.ID {
		// Changing your password signs out every browser, this one included.
		http.Redirect(w, r, "/login", http.StatusSeeOther)
		return
	}
	http.Redirect(w, r, "/users/"+id+"?ok=password", http.StatusSeeOther)
}

func (s *Server) deleteUser(w http.ResponseWriter, r *http.Request, rq request) {
	id := r.PathValue("id")
	if r.PostFormValue("confirm_login") == "" {
		s.userPage(w, r, rq, http.StatusBadRequest, "Type the login to confirm deleting this user.", nil)
		return
	}
	u, err := s.cfg.Users.DB.Admin().User(r.Context(), id)
	if err == nil && !strings.EqualFold(strings.TrimSpace(r.PostFormValue("confirm_login")), u.Login) {
		s.userPage(w, r, rq, http.StatusBadRequest, "The login you typed doesn't match this user.", nil)
		return
	}
	if err == nil {
		err = s.cfg.Users.Delete(r.Context(), rq.me, id)
	}
	if err != nil {
		s.userPage(w, r, rq, statusFor(err), userError(err), nil)
		return
	}
	http.Redirect(w, r, "/users", http.StatusSeeOther)
}

func (s *Server) link(w http.ResponseWriter, r *http.Request, rq request) {
	id := r.PathValue("id")
	_, err := s.cfg.Users.Link(r.Context(), rq.me, id, r.PostFormValue("connector"), r.PostFormValue("account"))
	if err != nil {
		s.userPage(w, r, rq, statusFor(err), userError(err), nil)
		return
	}
	http.Redirect(w, r, "/users/"+id+"?ok=linked", http.StatusSeeOther)
}

func (s *Server) unlink(w http.ResponseWriter, r *http.Request, rq request) {
	id := r.PathValue("id")
	iid, _ := strconv.ParseInt(r.PathValue("iid"), 10, 64)
	if err := s.cfg.Users.Unlink(r.Context(), rq.me, id, iid); err != nil {
		s.userPage(w, r, rq, statusFor(err), userError(err), nil)
		return
	}
	http.Redirect(w, r, "/users/"+id+"?ok=unlinked", http.StatusSeeOther)
}

// --- helpers -----------------------------------------------------------------

func (s *Server) render(w http.ResponseWriter, code int, page string, data map[string]any) {
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.WriteHeader(code)
	if err := s.pages[page].ExecuteTemplate(w, "layout", data); err != nil {
		slog.Error("web: render failed", "page", page, "err", err)
	}
}

func (s *Server) forbidden(w http.ResponseWriter) {
	http.Error(w, "You don't have access to that page.", http.StatusForbidden)
}

func (s *Server) fail(w http.ResponseWriter, err error) {
	slog.Error("web: request failed", "err", err)
	http.Error(w, "Something went wrong on our side.", http.StatusInternalServerError)
}

// userError is the sentence a form shows for a rejected change. Validation
// errors from users.Service are already written for people.
func userError(err error) string {
	switch {
	case errors.Is(err, users.ErrForbidden):
		return "You're not allowed to do that."
	case errors.Is(err, store.ErrConflict):
		return "That login or account is already in use."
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
	case errors.Is(err, users.ErrForbidden):
		return http.StatusForbidden
	case errors.Is(err, store.ErrNotFound):
		return http.StatusNotFound
	case errors.Is(err, store.ErrConflict), errors.Is(err, store.ErrStale):
		return http.StatusConflict
	}
	return http.StatusBadRequest
}

// parseFlags reads enabled flag names separated by commas or whitespace.
func parseFlags(s string) map[string]bool {
	out := map[string]bool{}
	for _, f := range strings.FieldsFunc(s, func(r rune) bool { return r == ',' || r == ' ' || r == '\n' || r == '\r' || r == '\t' }) {
		out[strings.ToLower(f)] = true
	}
	return out
}

var funcs = template.FuncMap{
	"flags": func(m map[string]bool) string {
		var on []string
		for k, v := range m {
			if v {
				on = append(on, k)
			}
		}
		slices.Sort(on)
		return strings.Join(on, ", ")
	},
	"date": func(t time.Time) string { return t.Format("2 Jan 2006") },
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
