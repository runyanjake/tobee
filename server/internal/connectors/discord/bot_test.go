package discord

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/bwmarrin/discordgo"

	"github.com/runyanjake/tobee/internal/event"
	"github.com/runyanjake/tobee/internal/scope"
	"github.com/runyanjake/tobee/server/internal/llm"
	"github.com/runyanjake/tobee/server/internal/mcphost"
)

func host(t *testing.T) *mcphost.Host {
	t.Helper()
	b, err := New(Config{Token: "test"})
	if err != nil {
		t.Fatal(err)
	}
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
