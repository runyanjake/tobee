package backend

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"strings"
	"sync"
	"time"
)

const (
	requestTimeout = 2 * time.Second
	cacheTTL       = 60 * time.Second
)

var ErrNotConfigured = errors.New("backend: discord not configured")

type Install struct {
	ApplicationID, InstallURL string
}

type Client struct {
	base string
	http *http.Client
	now  func() time.Time

	mu       sync.Mutex
	cached   *result
	inflight *call
}

type result struct {
	install Install
	err     error
	at      time.Time
}

type call struct {
	done chan struct{}
	res  result
}

func New(baseURL string, httpClient *http.Client) *Client {
	if httpClient == nil {
		httpClient = &http.Client{}
	}
	return &Client{base: strings.TrimRight(baseURL, "/"), http: httpClient, now: time.Now}
}

// Successes and ErrNotConfigured are cached; other errors are not, so the next load retries.
func (c *Client) DiscordInstall(ctx context.Context) (Install, error) {
	c.mu.Lock()
	if r := c.cached; r != nil && c.now().Sub(r.at) < cacheTTL {
		c.mu.Unlock()
		return r.install, r.err
	}
	cl := c.inflight
	if cl == nil {
		cl = &call{done: make(chan struct{})}
		c.inflight = cl
		go c.run(ctx, cl)
	}
	c.mu.Unlock()

	select {
	case <-cl.done:
		return cl.res.install, cl.res.err
	case <-ctx.Done():
		return Install{}, ctx.Err()
	}
}

// The shared request is detached from the first caller's cancellation so one
// closed page load doesn't fail the others waiting on it.
func (c *Client) run(ctx context.Context, cl *call) {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), requestTimeout)
	defer cancel()
	install, err := c.fetch(ctx)
	if err != nil && !errors.Is(err, ErrNotConfigured) {
		slog.Warn("backend: request failed", "path", "/v1/discord/install", "err", err)
	}
	cl.res = result{install: install, err: err, at: c.now()}

	c.mu.Lock()
	if err == nil || errors.Is(err, ErrNotConfigured) {
		c.cached = &cl.res
	}
	c.inflight = nil
	c.mu.Unlock()
	close(cl.done)
}

func (c *Client) fetch(ctx context.Context) (Install, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.base+"/v1/discord/install", nil)
	if err != nil {
		return Install{}, fmt.Errorf("backend: build request: %w", err)
	}
	resp, err := c.http.Do(req)
	if err != nil {
		return Install{}, fmt.Errorf("backend: %w", err)
	}
	defer resp.Body.Close()

	var body struct {
		ApplicationID string `json:"application_id"`
		InstallURL    string `json:"install_url"`
		Error         string `json:"error"`
	}
	decodeErr := json.NewDecoder(resp.Body).Decode(&body)
	switch {
	case resp.StatusCode == http.StatusNotFound && body.Error == "discord_not_configured":
		return Install{}, ErrNotConfigured
	case resp.StatusCode != http.StatusOK:
		return Install{}, fmt.Errorf("backend: status %d", resp.StatusCode)
	case decodeErr != nil:
		return Install{}, fmt.Errorf("backend: decode: %w", decodeErr)
	case body.InstallURL == "":
		return Install{}, errors.New("backend: empty install_url")
	}
	return Install{ApplicationID: body.ApplicationID, InstallURL: body.InstallURL}, nil
}
