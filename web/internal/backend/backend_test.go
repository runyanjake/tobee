package backend

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

const installJSON = `{"application_id":"123456789012345678","install_url":"https://discord.com/oauth2/authorize?client_id=123456789012345678&scope=bot&permissions=274877975616"}`

type api struct {
	srv  *httptest.Server
	hits atomic.Int32
}

func newAPI(t *testing.T, h http.HandlerFunc) *api {
	t.Helper()
	a := &api{}
	a.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		a.hits.Add(1)
		if r.Method != http.MethodGet || r.URL.Path != "/v1/discord/install" {
			t.Errorf("unexpected request %s %s", r.Method, r.URL.Path)
		}
		h(w, r)
	}))
	t.Cleanup(a.srv.Close)
	return a
}

func reply(status int, body string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		w.Write([]byte(body))
	}
}

func captureLogs(t *testing.T) *bytes.Buffer {
	t.Helper()
	var buf bytes.Buffer
	prev := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&buf, nil)))
	t.Cleanup(func() { slog.SetDefault(prev) })
	return &buf
}

type clock struct {
	mu sync.Mutex
	t  time.Time
}

func (c *clock) now() time.Time { c.mu.Lock(); defer c.mu.Unlock(); return c.t }
func (c *clock) add(d time.Duration) {
	c.mu.Lock()
	c.t = c.t.Add(d)
	c.mu.Unlock()
}

func newClient(a *api) (*Client, *clock) {
	c := New(a.srv.URL+"/", nil)
	clk := &clock{t: time.Unix(1_700_000_000, 0)}
	c.now = clk.now
	return c, clk
}

func TestDiscordInstall(t *testing.T) {
	a := newAPI(t, reply(http.StatusOK, installJSON))
	c, _ := newClient(a)
	got, err := c.DiscordInstall(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if got.ApplicationID != "123456789012345678" || !strings.HasPrefix(got.InstallURL, "https://discord.com/oauth2/authorize?client_id=123456789012345678&") {
		t.Fatalf("got %+v", got)
	}
}

func TestNotConfigured(t *testing.T) {
	logs := captureLogs(t)
	a := newAPI(t, reply(http.StatusNotFound, `{"error":"discord_not_configured"}`))
	c, _ := newClient(a)
	if _, err := c.DiscordInstall(context.Background()); !errors.Is(err, ErrNotConfigured) {
		t.Fatalf("err = %v", err)
	}
	if strings.Contains(logs.String(), "backend: request failed") {
		t.Fatalf("not configured logged as a failure:\n%s", logs)
	}
}

func TestFailuresAreLoggedAndNotCached(t *testing.T) {
	cases := map[string]http.HandlerFunc{
		"5xx":       reply(http.StatusBadGateway, `{"error":"bad_gateway"}`),
		"other 404": reply(http.StatusNotFound, `{"error":"not_found"}`),
		"bad json":  reply(http.StatusOK, `not json`),
	}
	for name, h := range cases {
		t.Run(name, func(t *testing.T) {
			logs := captureLogs(t)
			a := newAPI(t, h)
			c, _ := newClient(a)
			for range 2 {
				if _, err := c.DiscordInstall(context.Background()); err == nil || errors.Is(err, ErrNotConfigured) {
					t.Fatalf("err = %v", err)
				}
			}
			if n := a.hits.Load(); n != 2 {
				t.Fatalf("errors cached: %d requests, want 2", n)
			}
			if n := strings.Count(logs.String(), "backend: request failed"); n != 2 {
				t.Fatalf("logged %d failures, want 2:\n%s", n, logs)
			}
		})
	}
}

func TestUnreachable(t *testing.T) {
	logs := captureLogs(t)
	a := newAPI(t, reply(http.StatusOK, installJSON))
	a.srv.Close()
	c, _ := newClient(a)
	if _, err := c.DiscordInstall(context.Background()); err == nil {
		t.Fatal("no error from a closed server")
	}
	if !strings.Contains(logs.String(), "backend: request failed") {
		t.Fatalf("failure not logged:\n%s", logs)
	}
}

func TestTimeout(t *testing.T) {
	logs := captureLogs(t)
	release := make(chan struct{})
	a := newAPI(t, func(w http.ResponseWriter, r *http.Request) {
		select {
		case <-release:
		case <-r.Context().Done():
		}
	})
	defer close(release)
	c, _ := newClient(a)
	start := time.Now()
	_, err := c.DiscordInstall(context.Background())
	if err == nil {
		t.Fatal("no error from a slow server")
	}
	if d := time.Since(start); d < requestTimeout || d > requestTimeout+time.Second {
		t.Fatalf("returned after %s, want about %s", d, requestTimeout)
	}
	if !strings.Contains(logs.String(), "backend: request failed") {
		t.Fatalf("timeout not logged:\n%s", logs)
	}
}

func TestCache(t *testing.T) {
	for name, h := range map[string]http.HandlerFunc{
		"success":        reply(http.StatusOK, installJSON),
		"not configured": reply(http.StatusNotFound, `{"error":"discord_not_configured"}`),
	} {
		t.Run(name, func(t *testing.T) {
			a := newAPI(t, h)
			c, clk := newClient(a)
			ctx := context.Background()
			c.DiscordInstall(ctx)
			clk.add(59 * time.Second)
			c.DiscordInstall(ctx)
			if n := a.hits.Load(); n != 1 {
				t.Fatalf("%d requests within 60s, want 1", n)
			}
			clk.add(time.Second)
			c.DiscordInstall(ctx)
			if n := a.hits.Load(); n != 2 {
				t.Fatalf("%d requests after 60s, want 2", n)
			}
		})
	}
}

func TestConcurrentLoadsShareOneRequest(t *testing.T) {
	release := make(chan struct{})
	a := newAPI(t, func(w http.ResponseWriter, r *http.Request) {
		<-release
		reply(http.StatusOK, installJSON)(w, r)
	})
	c, _ := newClient(a)

	const n = 10
	var wg sync.WaitGroup
	errs := make(chan error, n)
	for range n {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, err := c.DiscordInstall(context.Background())
			errs <- err
		}()
	}
	deadline := time.Now().Add(time.Second)
	for a.hits.Load() == 0 && time.Now().Before(deadline) {
		time.Sleep(time.Millisecond)
	}
	time.Sleep(20 * time.Millisecond)
	close(release)
	wg.Wait()
	close(errs)
	for err := range errs {
		if err != nil {
			t.Fatal(err)
		}
	}
	if got := a.hits.Load(); got != 1 {
		t.Fatalf("%d requests for %d concurrent loads, want 1", got, n)
	}
}

func TestCallerCancelDoesNotFailOthers(t *testing.T) {
	release := make(chan struct{})
	a := newAPI(t, func(w http.ResponseWriter, r *http.Request) {
		<-release
		reply(http.StatusOK, installJSON)(w, r)
	})
	c, _ := newClient(a)

	first, cancel := context.WithCancel(context.Background())
	firstErr := make(chan error, 1)
	go func() { _, err := c.DiscordInstall(first); firstErr <- err }()
	for a.hits.Load() == 0 {
		time.Sleep(time.Millisecond)
	}
	second := make(chan error, 1)
	go func() { _, err := c.DiscordInstall(context.Background()); second <- err }()
	cancel()
	if err := <-firstErr; !errors.Is(err, context.Canceled) {
		t.Fatalf("first: %v", err)
	}
	close(release)
	if err := <-second; err != nil {
		t.Fatalf("second failed with the first caller's cancellation: %v", err)
	}
}
