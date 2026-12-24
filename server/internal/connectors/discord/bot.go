package discord

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"regexp"
	"slices"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/bwmarrin/discordgo"

	"github.com/runyanjake/tobee/internal/authz"
	"github.com/runyanjake/tobee/internal/event"
	"github.com/runyanjake/tobee/internal/scope"
	"github.com/runyanjake/tobee/internal/users"
	"github.com/runyanjake/tobee/server/internal/ingest"
	"github.com/runyanjake/tobee/server/internal/linking"
	"github.com/runyanjake/tobee/server/internal/mcpserver"
)

const Name = "discord"

type Config struct {
	Token string
	// Wanted reports whether anyone needs the gateway (PWS-115 C6). Nil means always.
	Wanted func(ctx context.Context) (bool, error)
	// Poll is how often Wanted is rechecked; zero means DefaultPoll.
	Poll time.Duration
	// Users resolves the caller of send_message; nil refuses every send_message.
	Users authz.Users
}

const (
	DefaultPoll = 10 * time.Second
	idleLog     = "discord: idle (no users have Discord enabled)"
)

var ErrIdle = errors.New("discord: not connected (no users have Discord enabled)")

// send_message refusals, worded by PWS-115 C6.
var (
	errNotLinked        = errors.New("not permitted: link your Discord account first")
	errFeatureOff       = errors.New("not permitted: Discord is turned off in your settings")
	errChannelNotListed = errors.New("not permitted: that channel isn't in your Discord settings")
)

// gateway is the part of the discordgo session Run opens and closes; tests replace it.
type gateway interface {
	Open() error
	Close() error
}

type Bot struct {
	session *discordgo.Session
	gateway gateway
	wanted  func(ctx context.Context) (bool, error)
	poll    time.Duration
	users   authz.Users
	online  atomic.Bool
	idle    atomic.Bool

	emitMu sync.RWMutex
	emit   ingest.Emit

	link linking.Linker

	namesMu sync.RWMutex
	names   map[string]string

	rolesMu sync.RWMutex
	roles   map[string]map[string]bool

	chanMu sync.Mutex
	chans  map[string]channelInfo

	statsMu sync.RWMutex
	rxLog   []rxEvent
	rxHead  int
	rxFill  bool
	lastRx  time.Time
	connect time.Time
}

type rxEvent struct {
	At time.Time
	Ch string
}

type channelInfo struct {
	isThread bool
	parentID string
	botIn    bool
	at       time.Time
}

const channelInfoTTL = 10 * time.Minute

const rxRingSize = 32

func New(cfg Config) (*Bot, error) {
	if cfg.Token == "" {
		return nil, fmt.Errorf("discord token is empty")
	}
	session, err := discordgo.New("Bot " + cfg.Token)
	if err != nil {
		return nil, fmt.Errorf("create discord session: %w", err)
	}

	session.Identify.Intents = discordgo.IntentsAllWithoutPrivileged | discordgo.IntentMessageContent

	poll := cfg.Poll
	if poll <= 0 {
		poll = DefaultPoll
	}
	b := &Bot{
		session: session,
		gateway: session,
		wanted:  cfg.Wanted,
		poll:    poll,
		users:   cfg.Users,
		names:   make(map[string]string),
		roles:   make(map[string]map[string]bool),
		chans:   make(map[string]channelInfo),
		rxLog:   make([]rxEvent, rxRingSize),
	}
	session.AddHandler(b.onReady)
	session.AddHandler(b.onMessageCreate)
	return b, nil
}

func (b *Bot) Name() string { return Name }

// Call before Run.
func (b *Bot) SetLinker(l linking.Linker) { b.link = l }

// Run holds the gateway open only while Wanted is true, rechecking every Poll.
// Going idle or connected never returns, so the engine doesn't restart the source.
func (b *Bot) Run(ctx context.Context, emit ingest.Emit) error {
	b.emitMu.Lock()
	b.emit = emit
	b.emitMu.Unlock()
	defer func() {
		b.idle.Store(false)
		b.emitMu.Lock()
		b.emit = nil
		b.emitMu.Unlock()
	}()

	tick := time.NewTicker(b.poll)
	defer tick.Stop()
	for {
		if want, ok := b.checkWanted(ctx); ok {
			if err := b.apply(want); err != nil {
				return err
			}
		}
		select {
		case <-ctx.Done():
			if b.online.Load() {
				b.disconnect()
				slog.Info("discord: disconnected")
			}
			return nil
		case <-tick.C:
		}
	}
}

// apply moves the gateway to the wanted state, logging only on a transition.
func (b *Bot) apply(want bool) error {
	switch {
	case want && !b.online.Load():
		if err := b.gateway.Open(); err != nil {
			return fmt.Errorf("discord: open gateway: %w", err)
		}
		b.online.Store(true)
		b.idle.Store(false)
		slog.Info("discord: connected")
	case !want && !b.idle.Load():
		if b.online.Load() {
			b.disconnect()
		}
		b.idle.Store(true)
		slog.Info(idleLog)
	}
	return nil
}

// A failed check reports !ok so the caller keeps the current state rather than flapping the gateway.
func (b *Bot) checkWanted(ctx context.Context) (want, ok bool) {
	if b.wanted == nil {
		return true, true
	}
	want, err := b.wanted(ctx)
	if err != nil {
		if ctx.Err() == nil {
			slog.Warn("discord: wanted check failed; keeping current state",
				"connected", b.online.Load(), "err", err)
		}
		return false, false
	}
	return want, true
}

func (b *Bot) disconnect() {
	b.online.Store(false)
	b.statsMu.Lock()
	b.connect = time.Time{}
	b.statsMu.Unlock()
	if err := b.gateway.Close(); err != nil {
		slog.Warn("discord: close failed", "err", err)
	}
}

func (b *Bot) onReady(_ *discordgo.Session, r *discordgo.Ready) {
	b.statsMu.Lock()
	b.connect = time.Now()
	b.statsMu.Unlock()
	b.remember(r.User)
	slog.Info("discord: ready", "user", r.User.Username, "guilds", len(r.Guilds))
}

func (b *Bot) onMessageCreate(s *discordgo.Session, m *discordgo.MessageCreate) {
	if m.Author == nil || m.Author.Bot || m.Author.ID == s.State.User.ID {
		return
	}
	// Ahead of emit: a link code never reaches admission, which would drop an unlinked sender.
	if b.handleLinkCode(s, m) {
		return
	}

	b.remember(m.Author)
	for _, u := range m.Mentions {
		b.remember(u)
	}

	addressed, why := b.isAddressed(s, m)
	if !addressed {
		mentionIDs := make([]string, 0, len(m.Mentions))
		for _, u := range m.Mentions {
			if u != nil {
				mentionIDs = append(mentionIDs, u.ID)
			}
		}
		slog.Debug("discord: ambient (not addressed); dropping",
			"channel", m.ChannelID, "author", displayName(m.Author),
			"self_id", s.State.User.ID, "is_dm", m.GuildID == "",
			"mentions", mentionIDs, "roles", m.MentionRoles, "content", m.Content)
		return
	}

	content := strings.TrimSpace(b.rewriteMentions(b.rewriteRoles(s, m.GuildID, m.Content)))
	if content == "" {
		return
	}

	authorName := displayName(m.Author)
	b.recordRx(m.ChannelID)
	slog.Debug("discord: message received",
		"channel", m.ChannelID, "author", authorName,
		"author_id", m.Author.ID, "is_dm", m.GuildID == "",
		"addressed_by", why, "content", content)

	b.emitMu.RLock()
	emit := b.emit
	b.emitMu.RUnlock()
	if emit == nil {
		return
	}
	ev := event.Event{
		ID:        m.ID,
		Source:    Name,
		Kind:      event.KindMessage,
		Actor:     event.Actor{ID: m.Author.ID, Name: authorName},
		Origin:    event.Address{Connector: Name, Channel: m.ChannelID},
		MessageID: m.ID,
		Content:   content,
		Received:  time.Now(),
		Rooms:     b.rooms(s, m),
	}
	if ref := m.ReferencedMessage; ref != nil && ref.Author != nil && ref.Author.ID == s.State.User.ID {
		ev.InReplyTo = ref.ID
	}
	emit(ev)
}

func (b *Bot) handleLinkCode(s *discordgo.Session, m *discordgo.MessageCreate) bool {
	if b.link == nil {
		return false
	}
	reply, ok := b.link(context.Background(), m.Author.ID, m.Content, m.GuildID == "")
	if !ok {
		return false
	}
	if _, err := b.Send(context.Background(), event.Address{Connector: Name, Channel: m.ChannelID}, reply); err != nil {
		slog.Warn("discord: link reply failed", "channel", m.ChannelID, "err", err)
	}
	return true
}

var nameRe = regexp.MustCompile(`(?i)\btobee\b`)

func (b *Bot) isAddressed(s *discordgo.Session, m *discordgo.MessageCreate) (bool, string) {
	selfID := s.State.User.ID
	if ok, why := addressedInMessage(m, selfID); ok {
		return true, why
	}
	switch {
	case b.mentionsOwnRole(s, m, selfID):
		return true, "role"
	case b.inOwnThread(s, m.ChannelID, selfID):
		return true, "thread"
	}
	return false, ""
}

func addressedInMessage(m *discordgo.MessageCreate, selfID string) (bool, string) {
	switch {
	case m.GuildID == "":
		return true, "dm"
	case mentionsUser(m, selfID):
		return true, "mention"
	case repliesToUser(m, selfID):
		return true, "reply"
	case nameRe.MatchString(m.Content):
		return true, "name"
	}
	return false, ""
}

// A mention can be missing from m.Mentions on a gateway state race, so the raw
// tokens are checked too.
func mentionsUser(m *discordgo.MessageCreate, userID string) bool {
	if userID == "" {
		return false
	}
	for _, u := range m.Mentions {
		if u != nil && u.ID == userID {
			return true
		}
	}
	return strings.Contains(m.Content, "<@"+userID+">") || strings.Contains(m.Content, "<@!"+userID+">")
}

func repliesToUser(m *discordgo.MessageCreate, userID string) bool {
	ref := m.ReferencedMessage
	return userID != "" && ref != nil && ref.Author != nil && ref.Author.ID == userID
}

// "@TOBEE" can resolve to the bot's managed role, sent as <@&id>, which never
// appears in m.Mentions.
func (b *Bot) mentionsOwnRole(s *discordgo.Session, m *discordgo.MessageCreate, selfID string) bool {
	if len(m.MentionRoles) == 0 || m.GuildID == "" {
		return false
	}
	return pingsRole(m.MentionRoles, m.GuildID, b.selfRoles(s, m.GuildID, selfID))
}

func pingsRole(pinged []string, guildID string, own map[string]bool) bool {
	for _, id := range pinged {
		if id != "" && id != guildID && own[id] {
			return true
		}
	}
	return false
}

func (b *Bot) selfRoles(s *discordgo.Session, guildID, selfID string) map[string]bool {
	if selfID == "" {
		return nil
	}
	if member, err := s.State.Member(guildID, selfID); err == nil && member != nil {
		return roleSet(member.Roles)
	}
	b.rolesMu.RLock()
	cached, ok := b.roles[guildID]
	b.rolesMu.RUnlock()
	if ok {
		return cached
	}
	member, err := s.GuildMember(guildID, selfID)
	if err != nil {
		slog.Debug("discord: own guild roles unreadable; role pings will read as ambient",
			"guild", guildID, "err", err)
		return nil
	}
	set := roleSet(member.Roles)
	b.rolesMu.Lock()
	b.roles[guildID] = set
	b.rolesMu.Unlock()
	return set
}

func roleSet(ids []string) map[string]bool {
	set := make(map[string]bool, len(ids))
	for _, id := range ids {
		set[id] = true
	}
	return set
}

func (b *Bot) inOwnThread(s *discordgo.Session, channelID, selfID string) bool {
	if selfID == "" {
		return false
	}
	info := b.channelInfo(s, channelID, selfID)
	return info.isThread && info.botIn
}

func (b *Bot) rooms(s *discordgo.Session, m *discordgo.MessageCreate) []string {
	if m.GuildID == "" {
		return nil
	}
	rooms := []string{m.ChannelID}
	if info := b.channelInfo(s, m.ChannelID, s.State.User.ID); info.isThread && info.parentID != "" {
		rooms = append(rooms, info.parentID)
	}
	return rooms
}

func (b *Bot) channelInfo(s *discordgo.Session, channelID, selfID string) channelInfo {
	b.chanMu.Lock()
	if info, ok := b.chans[channelID]; ok && time.Since(info.at) < channelInfoTTL {
		b.chanMu.Unlock()
		return info
	}
	b.chanMu.Unlock()

	info := channelInfo{at: time.Now()}
	ch, err := s.State.Channel(channelID)
	if err != nil || ch == nil {
		if ch, err = s.Channel(channelID); err != nil {
			slog.Debug("discord: channel unreadable; treating as a plain channel",
				"channel", channelID, "err", err)
			b.cacheChannel(channelID, info)
			return info
		}
	}
	if ch.IsThread() {
		info.isThread = true
		info.parentID = ch.ParentID
		if selfID != "" {
			_, err := s.ThreadMember(channelID, selfID, false)
			info.botIn = err == nil
		}
	}
	b.cacheChannel(channelID, info)
	return info
}

func (b *Bot) cacheChannel(channelID string, info channelInfo) {
	b.chanMu.Lock()
	b.chans[channelID] = info
	b.chanMu.Unlock()
}

func (b *Bot) forgetChannel(channelID string) {
	b.chanMu.Lock()
	delete(b.chans, channelID)
	b.chanMu.Unlock()
}

func (b *Bot) Send(_ context.Context, to event.Address, text string) (string, error) {
	if !b.online.Load() {
		return "", ErrIdle
	}
	text = b.rewriteOutboundMentions(text)
	chunks := splitMessage(text)
	var lastID string
	for i, chunk := range chunks {
		slog.Debug("discord: message sent",
			"channel", to.Channel, "chunk", i+1, "chunks", len(chunks),
			"chars", len(chunk), "content", chunk)
		msg, err := b.session.ChannelMessageSend(to.Channel, chunk)
		if err != nil {
			return lastID, fmt.Errorf("send: %w", err)
		}
		if msg != nil {
			lastID = msg.ID
		}
	}

	b.forgetChannel(to.Channel)
	return lastID, nil
}

func (b *Bot) Edit(_ context.Context, to event.Address, messageID, text string) error {
	if !b.online.Load() {
		return ErrIdle
	}
	text = b.rewriteOutboundMentions(text)
	slog.Debug("discord: message edited",
		"channel", to.Channel, "message_id", messageID,
		"chars", len(text), "content", text)
	if _, err := b.session.ChannelMessageEdit(to.Channel, messageID, text); err != nil {
		return fmt.Errorf("edit: %w", err)
	}
	return nil
}

func (b *Bot) Mention(userID string) string {
	if strings.TrimSpace(userID) == "" {
		return ""
	}
	return "<@" + userID + ">"
}

func (b *Bot) React(_ context.Context, to event.Address, messageID, emoji string, add bool) error {
	if messageID == "" {
		return nil
	}
	if !b.online.Load() {
		return ErrIdle
	}
	if add {
		if err := b.session.MessageReactionAdd(to.Channel, messageID, emoji); err != nil {
			return fmt.Errorf("react add: %w", err)
		}
		return nil
	}
	if err := b.session.MessageReactionRemove(to.Channel, messageID, emoji, "@me"); err != nil {
		return fmt.Errorf("react remove: %w", err)
	}
	return nil
}

func (b *Bot) Server(instructions string) *mcpserver.Server {
	srv := mcpserver.New(Name, instructions)
	srv.Add(mcpserver.Tool{
		Name: "send_message",
		Description: "Post a message to a Discord channel other than the current conversation. " +
			"Your reply to the current conversation is sent automatically; do not use this for it.",
		InputSchema: json.RawMessage(`{
			"type": "object",
			"properties": {
				"channel_id": {"type": "string", "description": "Discord channel ID (a numeric snowflake)."},
				"text":       {"type": "string", "description": "Message text. Mention people as @displayname."}
			},
			"required": ["channel_id", "text"]
		}`),
		OpenWorld: true,
		Handler: func(ctx context.Context, args json.RawMessage) (string, error) {
			var in struct {
				ChannelID string `json:"channel_id"`
				Text      string `json:"text"`
			}
			if err := json.Unmarshal(args, &in); err != nil {
				return "", fmt.Errorf("invalid args: %w", err)
			}
			if strings.TrimSpace(in.ChannelID) == "" || strings.TrimSpace(in.Text) == "" {
				return "", fmt.Errorf("channel_id and text are required")
			}

			channelID := strings.TrimSpace(in.ChannelID)
			if sc, ok := scope.From(ctx); ok && sc.Connector == Name && sc.Channel == channelID {
				return "", fmt.Errorf("that is the current conversation; your reply is delivered automatically, so call reply instead")
			}
			if err := b.permitSend(ctx, channelID); err != nil {
				return "", err
			}
			id, err := b.Send(ctx, event.Address{Connector: Name, Channel: in.ChannelID}, in.Text)
			if err != nil {
				return "", err
			}
			return fmt.Sprintf("sent message %s to channel %s", id, in.ChannelID), nil
		},
	})
	return srv
}

// permitSend enforces the caller's Discord settings on send_message (PWS-115 C6).
func (b *Bot) permitSend(ctx context.Context, channelID string) error {
	sc, _ := scope.From(ctx)
	if b.users == nil || !users.IsUserID(sc.Person) {
		return errNotLinked
	}
	u, ok := b.users.Current(ctx, sc.Person)
	if !ok {
		return errNotLinked
	}
	if !users.Enabled(u, Name) {
		return errFeatureOff
	}
	if !slices.Contains(u.DiscordChannels, channelID) {
		return errChannelNotListed
	}
	return nil
}

func (b *Bot) recordRx(ch string) {
	now := time.Now()
	b.statsMu.Lock()
	defer b.statsMu.Unlock()
	b.rxLog[b.rxHead] = rxEvent{At: now, Ch: ch}
	b.rxHead = (b.rxHead + 1) % len(b.rxLog)
	if b.rxHead == 0 {
		b.rxFill = true
	}
	b.lastRx = now
}

func (b *Bot) remember(u *discordgo.User) {
	if u == nil || u.ID == "" {
		return
	}
	name := displayName(u)
	if name == "" {
		return
	}
	b.namesMu.Lock()
	b.names[u.ID] = name
	b.namesMu.Unlock()
}

var mentionRe = regexp.MustCompile(`<@!?(\d+)>`)

func (b *Bot) rewriteMentions(s string) string {
	if s == "" || !strings.Contains(s, "<@") {
		return s
	}
	return mentionRe.ReplaceAllStringFunc(s, func(tok string) string {
		m := mentionRe.FindStringSubmatch(tok)
		if len(m) != 2 {
			return tok
		}
		b.namesMu.RLock()
		name, ok := b.names[m[1]]
		b.namesMu.RUnlock()
		if !ok {
			return tok
		}
		return "@" + name
	})
}

var roleRe = regexp.MustCompile(`<@&(\d+)>`)

func (b *Bot) rewriteRoles(s *discordgo.Session, guildID, content string) string {
	if guildID == "" || !strings.Contains(content, "<@&") {
		return content
	}
	return roleRe.ReplaceAllStringFunc(content, func(tok string) string {
		m := roleRe.FindStringSubmatch(tok)
		if len(m) != 2 {
			return tok
		}
		role, err := s.State.Role(guildID, m[1])
		if err != nil || role == nil || role.Name == "" {
			return tok
		}
		return "@" + role.Name
	})
}

func (b *Bot) rewriteOutboundMentions(s string) string {
	if s == "" || !strings.Contains(s, "@") {
		return s
	}
	type entry struct{ id, name string }
	b.namesMu.RLock()
	entries := make([]entry, 0, len(b.names))
	for id, name := range b.names {
		if name != "" {
			entries = append(entries, entry{id, name})
		}
	}
	b.namesMu.RUnlock()
	if len(entries) == 0 {
		return s
	}
	sort.Slice(entries, func(i, j int) bool {
		return len(entries[i].name) > len(entries[j].name)
	})
	for _, e := range entries {
		re, err := regexp.Compile(`@` + regexp.QuoteMeta(e.name) + `\b`)
		if err != nil {
			continue
		}
		s = re.ReplaceAllString(s, "<@"+e.id+">")
	}
	return s
}

func displayName(u *discordgo.User) string {
	if u == nil {
		return ""
	}
	if u.GlobalName != "" {
		return u.GlobalName
	}
	return u.Username
}
