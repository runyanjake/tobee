package api

import (
	"context"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

const appID = "123456789012345678"

func get(t *testing.T, h http.Handler, method, path string) (int, string, http.Header) {
	t.Helper()
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(method, path, nil))
	return rec.Code, rec.Body.String(), rec.Header()
}

func TestRoutes(t *testing.T) {
	configured := New(Config{DiscordApplicationID: appID}).Handler()
	unset := New(Config{}).Handler()
	invalid := New(Config{DiscordApplicationID: "not-a-snowflake"}).Handler()
	short := New(Config{DiscordApplicationID: "1234567890"}).Handler()

	cases := []struct {
		name         string
		h            http.Handler
		method, path string
		status       int
		body         string
	}{
		{"healthz", unset, http.MethodGet, "/healthz", 200, `{"status":"ok"}`},
		{"install", configured, http.MethodGet, "/v1/discord/install", 200,
			`{"application_id":"123456789012345678","install_url":"https://discord.com/oauth2/authorize?client_id=123456789012345678&scope=bot&permissions=274877975616"}`},
		{"install unset", unset, http.MethodGet, "/v1/discord/install", 404, `{"error":"discord_not_configured"}`},
		{"install invalid", invalid, http.MethodGet, "/v1/discord/install", 404, `{"error":"discord_not_configured"}`},
		{"install too short", short, http.MethodGet, "/v1/discord/install", 404, `{"error":"discord_not_configured"}`},
		{"unknown path", configured, http.MethodGet, "/nope", 404, `{"error":"not_found"}`},
		{"root", configured, http.MethodGet, "/", 404, `{"error":"not_found"}`},
		{"wrong method", configured, http.MethodPost, "/v1/discord/install", 405, `{"error":"method_not_allowed"}`},
		{"wrong method healthz", configured, http.MethodDelete, "/healthz", 405, `{"error":"method_not_allowed"}`},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			status, body, hdr := get(t, tc.h, tc.method, tc.path)
			if status != tc.status {
				t.Errorf("status = %d, want %d", status, tc.status)
			}
			if body != tc.body+"\n" {
				t.Errorf("body = %q, want %q", body, tc.body)
			}
			if ct := hdr.Get("Content-Type"); ct != "application/json" {
				t.Errorf("Content-Type = %q", ct)
			}
		})
	}
}

func TestWrongMethodListsAllow(t *testing.T) {
	_, _, hdr := get(t, New(Config{}).Handler(), http.MethodPost, "/healthz")
	if got := hdr.Get("Allow"); got != http.MethodGet {
		t.Errorf("Allow = %q, want GET", got)
	}
}

func TestInstallURLIsExact(t *testing.T) {
	const want = "https://discord.com/oauth2/authorize?client_id=123456789012345678&scope=bot&permissions=274877975616"
	if got := discordInstallURL(appID); got != want {
		t.Errorf("url = %q, want %q", got, want)
	}
}

func TestApplicationIDTrimmed(t *testing.T) {
	if got := validApplicationID("  " + appID + "\n"); got != appID {
		t.Errorf("id = %q", got)
	}
}

func TestServeStopsOnCancel(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	s := New(Config{DiscordApplicationID: appID})
	s.Serve(ctx, ln)

	resp, err := http.Get("http://" + ln.Addr().String() + "/healthz")
	if err != nil {
		t.Fatal(err)
	}
	io.Copy(io.Discard, resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d", resp.StatusCode)
	}

	cancel()
	stopped := make(chan struct{})
	go func() { s.Wait(); close(stopped) }()
	select {
	case <-stopped:
	case <-time.After(shutdownTimeout + time.Second):
		t.Fatal("server still running after ctx cancel")
	}
	if _, err := net.DialTimeout("tcp", ln.Addr().String(), time.Second); err == nil {
		t.Error("listener still accepting after shutdown")
	}
}

func TestShutdownDeadlineWithOpenRequest(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	s := New(Config{})
	s.Serve(ctx, ln)

	// An idle keep-alive connection must not hold shutdown open.
	conn, err := net.Dial("tcp", ln.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	conn.Write([]byte("GET /healthz HTTP/1.1\r\nHost: x\r\n\r\n"))
	buf := make([]byte, 512)
	conn.Read(buf)

	start := time.Now()
	cancel()
	s.Wait()
	if d := time.Since(start); d > shutdownTimeout {
		t.Errorf("shutdown took %s", d)
	}
}

func TestStartFailsOnTakenPort(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	if err := New(Config{Addr: ln.Addr().String()}).Start(context.Background()); err == nil {
		t.Error("Start on a taken port returned nil")
	}
}
