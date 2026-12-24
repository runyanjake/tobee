package discord

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/bwmarrin/discordgo"

	"github.com/runyanjake/tobee/internal/event"
	"github.com/runyanjake/tobee/internal/scope"
	"github.com/runyanjake/tobee/internal/store"
	"github.com/runyanjake/tobee/server/internal/llm"
	"github.com/runyanjake/tobee/server/internal/mcphost"
)

func host(t *testing.T) *mcphost.Host {
	t.Helper()
	b, err := New(Config{Token: "test"})
	if err != nil {
		t.Fatal(err)
	}
	return hostFor(t, b)
}

func hostFor(t *testing.T, b *Bot) *mcphost.Host {
	t.Helper()
	h := mcphost.New()
	t.Cleanup(h.Close)
	if err := h.ConnectInProcess(context.Background(), b.Server("")); err != nil {
		t.Fatal(err)
	}
	return h
}

func TestSendMessageRefusesCurrentConversation(t *testing.T) {
	h := host(t)
	ctx := scope.With(context.Background(), scope.UserScope{Connector: Name, Channel: "123", User: "u"})
	res, err := h.Call(ctx, "discord_send_message", json.RawMessage(`{"channel_id":"123","text":"hi"}`))
	if err != nil || !res.IsError || !strings.Contains(res.Text, "call reply instead") {
		t.Fatalf("res = %+v, err = %v", res, err)
	}
}

func TestSendMessageIsExternal(t *testing.T) {
	for _, tool := range host(t).Tools() {
		if tool.Name == "discord_send_message" && tool.Category != llm.CategoryExternal {
			t.Fatalf("category = %q", tool.Category)
		}
	}
}

func msg(content string) *discordgo.MessageCreate {
	return &discordgo.MessageCreate{Message: &discordgo.Message{
		GuildID:   "g1",
		ChannelID: "c1",
		Content:   content,
	}}
}

func TestAddressedInMessage(t *testing.T) {
	const self = "botid"

	reply := msg("what about milk")
	reply.ReferencedMessage = &discordgo.Message{ID: "m0", Author: &discordgo.User{ID: self}}

	replyToSomeoneElse := msg("what about milk")
	replyToSomeoneElse.ReferencedMessage = &discordgo.Message{ID: "m0", Author: &discordgo.User{ID: "other"}}

	mentioned := msg("hey <@botid> hi")
	mentioned.Mentions = []*discordgo.User{{ID: self}}

	dm := msg("start a shopping list")
	dm.GuildID = ""

	tests := []struct {
		name string
		m    *discordgo.MessageCreate
		ok   bool
		why  string
	}{
		{"dm needs no mention", dm, true, "dm"},
		{"user mention", mentioned, true, "mention"},
		{"raw mention token only", msg("hey <@botid> hi"), true, "mention"},
		{"legacy nickname token", msg("hey <@!botid> hi"), true, "mention"},
		{"reply to the bot", reply, true, "reply"},
		{"bare name", msg("tobee, add milk"), true, "name"},
		{"plain-text at-name", msg("Hey @TOBEE please start a list"), true, "name"},
		{"reply to someone else", replyToSomeoneElse, false, ""},
		{"ambient chatter", msg("milk is expensive"), false, ""},
		{"name inside a word", msg("octobeer is great"), false, ""},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			ok, why := addressedInMessage(tc.m, self)
			if ok != tc.ok || why != tc.why {
				t.Fatalf("addressedInMessage() = (%v, %q), want (%v, %q)", ok, why, tc.ok, tc.why)
			}
		})
	}
}

func TestPingsRole(t *testing.T) {
	own := map[string]bool{"role-tobee": true}
	tests := []struct {
		name   string
		pinged []string
		want   bool
	}{
		{"the bot's own role", []string{"role-tobee"}, true},
		{"among other roles", []string{"role-mods", "role-tobee"}, true},
		{"someone else's role", []string{"role-mods"}, false},
		{"everyone is not addressing", []string{"g1"}, false},
		{"no roles pinged", nil, false},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := pingsRole(tc.pinged, "g1", own); got != tc.want {
				t.Fatalf("pingsRole(%v) = %v, want %v", tc.pinged, got, tc.want)
			}
		})
	}
}

type sentMessages struct {
	mu   sync.Mutex
	urls []string
}

func (s *sentMessages) RoundTrip(req *http.Request) (*http.Response, error) {
	s.mu.Lock()
	s.urls = append(s.urls, req.URL.Path)
	s.mu.Unlock()
	return &http.Response{StatusCode: http.StatusOK, Header: http.Header{"Content-Type": {"application/json"}},
		Body: io.NopCloser(strings.NewReader(`{"id":"sent-1"}`)), Request: req}, nil
}

func offlineBot(t *testing.T) (*Bot, *sentMessages, *[]event.Event) {
	t.Helper()
	b, err := New(Config{Token: "test"})
	if err != nil {
		t.Fatal(err)
	}
	b.session.State.User = &discordgo.User{ID: "botid"}
	sent := &sentMessages{}
	b.session.Client = &http.Client{Transport: sent}
	b.online.Store(true)
	var got []event.Event
	b.emit = func(ev event.Event) { got = append(got, ev) }
	return b, sent, &got
}

func TestMessageRooms(t *testing.T) {
	b, _, got := offlineBot(t)
	b.cacheChannel("c1", channelInfo{at: time.Now()})
	b.cacheChannel("thread-1", channelInfo{isThread: true, parentID: "c1", at: time.Now()})

	dm := msg("hi")
	dm.GuildID = ""
	dm.ChannelID = "dm-channel"
	inChannel := msg("tobee, hi")
	inThread := msg("tobee, hi")
	inThread.ChannelID = "thread-1"
	for i, m := range []*discordgo.MessageCreate{dm, inChannel, inThread} {
		m.ID = fmt.Sprintf("m%d", i)
		m.Author = &discordgo.User{ID: "111", Username: "jake"}
		b.onMessageCreate(b.session, m)
	}

	want := [][]string{nil, {"c1"}, {"thread-1", "c1"}}
	if len(*got) != len(want) {
		t.Fatalf("emitted %d events, want %d", len(*got), len(want))
	}
	for i, ev := range *got {
		if !slices.Equal(ev.Rooms, want[i]) {
			t.Fatalf("event %d Rooms = %v, want %v", i, ev.Rooms, want[i])
		}
	}
}

func TestLinkCodeDMIsInterceptedBeforeEmit(t *testing.T) {
	b, sent, got := offlineBot(t)
	var linked []string
	b.SetLinker(func(_ context.Context, account, text string, private bool) (string, bool) {
		if !strings.Contains(text, "CODE") {
			return "", false
		}
		linked = append(linked, fmt.Sprintf("%s private=%v", account, private))
		return "Linked.", true
	})

	m := msg("CODE")
	m.ID = "m1"
	m.GuildID = ""
	m.ChannelID = "dm-channel"
	m.Author = &discordgo.User{ID: "999", Username: "newcomer"}
	b.onMessageCreate(b.session, m)

	if len(*got) != 0 {
		t.Fatalf("emitted %v, want the link code kept from admission", *got)
	}
	if !slices.Equal(linked, []string{"999 private=true"}) {
		t.Fatalf("linker calls = %v", linked)
	}
	if len(sent.urls) != 1 || !strings.Contains(sent.urls[0], "/channels/dm-channel/messages") {
		t.Fatalf("sent = %v, want one reply in the DM", sent.urls)
	}
}

func TestMentionUsesTheUserID(t *testing.T) {
	b, err := New(Config{Token: "test"})
	if err != nil {
		t.Fatal(err)
	}
	if got := b.Mention("264301820258680834"); got != "<@264301820258680834>" {
		t.Fatalf("Mention() = %q", got)
	}
	if got := b.Mention(""); got != "" {
		t.Fatalf("Mention(\"\") = %q, want empty", got)
	}

	m := msg("hi")
	m.Author = &discordgo.User{ID: "264301820258680834", GlobalName: "jake"}
	if b.Mention(m.Author.ID) != "<@264301820258680834>" {
		t.Fatal("Mention() does not match the inbound author ID")
	}
}

type fakeGateway struct {
	opens, closes atomic.Int32
}

func (g *fakeGateway) Open() error  { g.opens.Add(1); return nil }
func (g *fakeGateway) Close() error { g.closes.Add(1); return nil }

type wantSwitch struct {
	mu   sync.Mutex
	want bool
	err  error
}

func (w *wantSwitch) set(want bool, err error) {
	w.mu.Lock()
	w.want, w.err = want, err
	w.mu.Unlock()
}

func (w *wantSwitch) Wanted(context.Context) (bool, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.want, w.err
}

type syncBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (s *syncBuffer) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.buf.Write(p)
}

func (s *syncBuffer) count(sub string) int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return strings.Count(s.buf.String(), sub)
}

func captureLogs(t *testing.T) *syncBuffer {
	t.Helper()
	buf := &syncBuffer{}
	prev := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(buf, nil)))
	t.Cleanup(func() { slog.SetDefault(prev) })
	return buf
}

const testPoll = 5 * time.Millisecond

// gatedBot starts Run with a fake gateway; stop cancels it and returns Run's error.
func gatedBot(t *testing.T, w *wantSwitch) (b *Bot, gw *fakeGateway, stop func() error) {
	t.Helper()
	b, err := New(Config{Token: "test", Wanted: w.Wanted, Poll: testPoll})
	if err != nil {
		t.Fatal(err)
	}
	gw = &fakeGateway{}
	b.gateway = gw
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- b.Run(ctx, func(event.Event) {}) }()
	var stopped bool
	stop = func() error {
		if stopped {
			return nil
		}
		stopped = true
		cancel()
		select {
		case err := <-done:
			return err
		case <-time.After(time.Second):
			t.Fatal("Run did not return after cancel")
			return nil
		}
	}
	t.Cleanup(func() { _ = stop() })
	return b, gw, stop
}

func eventually(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(time.Millisecond)
	}
}

// Several polls pass: the loop must still be running and the gateway untouched.
func settle() { time.Sleep(10 * testPoll) }

func TestRunStaysIdleWhileNotWanted(t *testing.T) {
	logs := captureLogs(t)
	_, gw, stop := gatedBot(t, &wantSwitch{})

	eventually(t, "idle log", func() bool { return logs.count(idleLog) > 0 })
	settle()
	if n := gw.opens.Load(); n != 0 {
		t.Fatalf("opens = %d, want 0", n)
	}
	if n := logs.count(idleLog); n != 1 {
		t.Fatalf("idle logged %d times, want once", n)
	}
	if err := stop(); err != nil {
		t.Fatalf("Run() = %v", err)
	}
	if n := gw.closes.Load(); n != 0 {
		t.Fatalf("closes = %d, want 0 when idle", n)
	}
}

func TestRunFollowsWanted(t *testing.T) {
	logs := captureLogs(t)
	w := &wantSwitch{}
	b, gw, stop := gatedBot(t, w)
	eventually(t, "idle log", func() bool { return logs.count(idleLog) == 1 })

	w.set(true, nil)
	eventually(t, "connected", func() bool { return logs.count("discord: connected") == 1 })
	if !b.online.Load() || gw.opens.Load() != 1 {
		t.Fatalf("online = %v, opens = %d", b.online.Load(), gw.opens.Load())
	}

	w.set(false, nil)
	eventually(t, "close", func() bool { return gw.closes.Load() == 1 })
	eventually(t, "second idle log", func() bool { return logs.count(idleLog) == 2 })

	w.set(true, nil)
	eventually(t, "reopen", func() bool { return gw.opens.Load() == 2 })
	settle()
	if n := logs.count(idleLog); n != 2 {
		t.Fatalf("idle logged %d times, want 2 (one per transition)", n)
	}
	if err := stop(); err != nil {
		t.Fatalf("Run() = %v", err)
	}
	if n := gw.closes.Load(); n != 2 {
		t.Fatalf("closes = %d, want 2 (cancel closes the open gateway)", n)
	}
}

func TestRunKeepsStateWhenWantedFails(t *testing.T) {
	logs := captureLogs(t)
	w := &wantSwitch{want: true}
	b, gw, _ := gatedBot(t, w)
	eventually(t, "open", func() bool { return gw.opens.Load() == 1 })

	w.set(false, errors.New("db locked"))
	eventually(t, "warning", func() bool { return logs.count("wanted check failed") > 0 })
	settle()
	if gw.closes.Load() != 0 || !b.online.Load() {
		t.Fatalf("closes = %d, online = %v; a failed check must keep the gateway open", gw.closes.Load(), b.online.Load())
	}
}

func TestRunDoesNotReportIdleWhenFirstCheckFails(t *testing.T) {
	logs := captureLogs(t)
	_, gw, _ := gatedBot(t, &wantSwitch{err: errors.New("no such table")})
	eventually(t, "warning", func() bool { return logs.count("wanted check failed") > 0 })
	settle()
	if gw.opens.Load() != 0 || logs.count(idleLog) != 0 {
		t.Fatalf("opens = %d, idle logs = %d; an unknown state is neither", gw.opens.Load(), logs.count(idleLog))
	}
}

func TestReporterShowsIdle(t *testing.T) {
	b, _, _ := gatedBot(t, &wantSwitch{})
	eventually(t, "idle", b.idle.Load)
	if full, _ := b.Reporter().Render(context.Background(), time.Time{}); !strings.Contains(full, "Doing: idle") {
		t.Fatalf("report = %q", full)
	}
}

func TestSendsWhileIdleFail(t *testing.T) {
	b, err := New(Config{Token: "test"})
	if err != nil {
		t.Fatal(err)
	}
	to := event.Address{Connector: Name, Channel: "c1"}
	const want = "discord: not connected (no users have Discord enabled)"
	if _, err := b.Send(context.Background(), to, "hi"); err == nil || err.Error() != want {
		t.Fatalf("Send() err = %v", err)
	}
	if err := b.Edit(context.Background(), to, "m1", "hi"); err == nil || err.Error() != want {
		t.Fatalf("Edit() err = %v", err)
	}
	if err := b.React(context.Background(), to, "m1", "✅", true); err == nil || err.Error() != want {
		t.Fatalf("React() err = %v", err)
	}
}

type fakeUsers map[string]store.User

func (f fakeUsers) Current(_ context.Context, person string) (store.User, bool) {
	u, ok := f[person]
	return u, ok
}

func TestSendMessagePermissions(t *testing.T) {
	const allowed = "111111111111111111"
	dir := fakeUsers{
		"u-on":  {ID: "u-on", Status: store.StatusActive, Features: map[string]bool{"discord": true}, DiscordChannels: []string{allowed}},
		"u-off": {ID: "u-off", Status: store.StatusActive, Features: map[string]bool{"discord": false}, DiscordChannels: []string{allowed}},
	}
	tests := []struct {
		name, person, channel, wantErr string
	}{
		{"allowed channel", "u-on", allowed, ""},
		{"channel not listed", "u-on", "222222222222222222", "not permitted: that channel isn't in your Discord settings"},
		{"feature off", "u-off", allowed, "not permitted: Discord is turned off in your settings"},
		{"unlinked account", "discord:999", allowed, "not permitted: link your Discord account first"},
		{"unknown user", "u-gone", allowed, "not permitted: link your Discord account first"},
		{"current conversation", "u-on", "dm", "that is the current conversation"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			b, sent, _ := offlineBot(t)
			b.users = dir
			h := hostFor(t, b)
			ctx := scope.With(context.Background(), scope.UserScope{Connector: Name, Channel: "dm", User: "999", Person: tc.person})
			res, err := h.Call(ctx, "discord_send_message", json.RawMessage(`{"channel_id":"`+tc.channel+`","text":"hi"}`))
			if err != nil {
				t.Fatal(err)
			}
			if tc.wantErr == "" {
				if res.IsError || len(sent.urls) != 1 {
					t.Fatalf("res = %+v, sent = %v", res, sent.urls)
				}
				return
			}
			if !res.IsError || !strings.Contains(res.Text, tc.wantErr) || len(sent.urls) != 0 {
				t.Fatalf("res = %+v, sent = %v, want %q", res, sent.urls, tc.wantErr)
			}
		})
	}
}
