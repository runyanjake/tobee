package reminders

import (
	"context"
	"encoding/json"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/runyanjake/tobee/internal/scope"
	"github.com/runyanjake/tobee/internal/store"
	"github.com/runyanjake/tobee/internal/users"
	"github.com/runyanjake/tobee/server/internal/mcphost"
	"github.com/runyanjake/tobee/server/internal/scheduler"
)

func openDB(t *testing.T) *store.DB {
	t.Helper()
	db, err := store.Open(filepath.Join(t.TempDir(), "tobee.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	return db
}

func newUser(t *testing.T, db *store.DB, email, tz string) string {
	t.Helper()
	u, err := db.Admin().CreateUser(context.Background(), email, store.Settings{FirstName: "T", Timezone: tz, Locale: "en-US"}, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	return u.ID
}

func userCtx(account, userID string) context.Context {
	return scope.With(context.Background(), scope.UserScope{
		Connector: "discord", User: account, Person: userID, UserName: "jake", Channel: "c1",
	})
}

func connectWith(t *testing.T, jobs *scheduler.JobManager) *mcphost.Host {
	t.Helper()
	h := mcphost.New()
	t.Cleanup(h.Close)
	if err := h.ConnectInProcess(context.Background(), New("", jobs)); err != nil {
		t.Fatal(err)
	}
	return h
}

func setup(t *testing.T) (*mcphost.Host, *store.DB, context.Context) {
	t.Helper()
	db := openDB(t)
	u := newUser(t, db, "a@example.com", "UTC")
	h := connectWith(t, scheduler.NewJobManager(db, nil))
	return h, db, userCtx("u1", u)
}

func pinnedBlock(t *testing.T, h *mcphost.Host, ctx context.Context) string {
	t.Helper()
	pinned, err := h.Pinned(ctx)
	if err != nil {
		t.Fatal(err)
	}
	for _, p := range pinned {
		if strings.Contains(p.Text, "<reminders>") {
			return p.Text
		}
	}
	return ""
}

func TestPendingRemindersArePinned(t *testing.T) {
	h, _, ctx := setup(t)

	if got := pinnedBlock(t, h, ctx); got != "" {
		t.Fatalf("nothing is scheduled, yet a block was pinned: %q", got)
	}

	res, err := h.Call(ctx, "reminders_create", json.RawMessage(
		`{"prompt":"see if the AliExpress order has shipped","at":"in 2h","name":"aliexpress"}`))
	if err != nil || res.IsError {
		t.Fatalf("create = %+v, %v", res, err)
	}

	block := pinnedBlock(t, h, ctx)
	for _, want := range []string{"aliexpress", "see if the AliExpress order has shipped"} {
		if !strings.Contains(block, want) {
			t.Fatalf("pinned block missing %q:\n%s", want, block)
		}
	}

	id := strings.Fields(strings.TrimPrefix(res.Text, "scheduled "))[0]
	if _, err := h.Call(ctx, "reminders_cancel", json.RawMessage(`{"id":"`+id+`"}`)); err != nil {
		t.Fatal(err)
	}
	if got := pinnedBlock(t, h, ctx); got != "" {
		t.Fatalf("a cancelled reminder is still pinned:\n%s", got)
	}
}

func TestPendingRemindersAreScopedToTheUser(t *testing.T) {
	h, _, ctx := setup(t)
	if _, err := h.Call(ctx, "reminders_create", json.RawMessage(`{"prompt":"mine","at":"in 1h"}`)); err != nil {
		t.Fatal(err)
	}

	other := scope.With(context.Background(), scope.UserScope{
		Connector: "discord", User: "u2", Person: "discord:u2", Channel: "c1",
	})
	if got := pinnedBlock(t, h, other); got != "" {
		t.Fatalf("another user saw the reminder:\n%s", got)
	}
	if got := pinnedBlock(t, h, context.Background()); got != "" {
		t.Fatalf("a turn with no user pinned reminders:\n%s", got)
	}
}

func TestCreateConfirmationNamesTheFireTime(t *testing.T) {
	h, _, ctx := setup(t)
	res, err := h.Call(ctx, "reminders_create", json.RawMessage(`{"prompt":"leave now","at":"in 30m"}`))
	if err != nil || res.IsError {
		t.Fatalf("create = %+v, %v", res, err)
	}
	if !strings.Contains(res.Text, "fires") || !strings.Contains(res.Text, "scheduled j-") {
		t.Fatalf("confirmation = %q", res.Text)
	}
}

func when(t *testing.T, ts time.Time) string {
	t.Helper()
	return scheduler.FormatWhen(ts, nil)
}

func soon(offset time.Duration) time.Time {
	return time.Now().Add(48*time.Hour + offset).Round(time.Minute)
}

func createdID(t *testing.T, text string) string {
	t.Helper()
	fields := strings.Fields(strings.TrimPrefix(text, "scheduled "))
	if len(fields) == 0 {
		t.Fatalf("no id in create result %q", text)
	}
	return fields[0]
}

func TestUpdateMovesAReminderInPlace(t *testing.T) {
	h, _, ctx := setup(t)
	first, moved := soon(0), soon(-150*time.Minute)

	res, err := h.Call(ctx, "reminders_create", json.RawMessage(
		`{"prompt":"Text Darren about if he can meet for basketball","at":"`+first.Format(time.RFC3339)+`"}`))
	if err != nil || res.IsError {
		t.Fatalf("create = %+v, %v", res, err)
	}
	id := createdID(t, res.Text)

	res, err = h.Call(ctx, "reminders_update", json.RawMessage(
		`{"id":"`+id+`","at":"`+moved.Format(time.RFC3339)+`"}`))
	if err != nil || res.IsError {
		t.Fatalf("update = %+v, %v", res, err)
	}
	if !strings.Contains(res.Text, id) || !strings.Contains(res.Text, when(t, moved)) {
		t.Fatalf("update result = %q, want it to name %s firing %s", res.Text, id, when(t, moved))
	}

	list, err := h.Call(ctx, "reminders_list", json.RawMessage(`{}`))
	if err != nil || list.IsError {
		t.Fatalf("list = %+v, %v", list, err)
	}
	rows := strings.Split(strings.TrimSpace(list.Text), "\n")
	if len(rows) != 1 {
		t.Fatalf("got %d reminders, want 1:\n%s", len(rows), list.Text)
	}
	for _, want := range []string{id, when(t, moved), "Text Darren"} {
		if !strings.Contains(list.Text, want) {
			t.Fatalf("list missing %q:\n%s", want, list.Text)
		}
	}
	if strings.Contains(list.Text, when(t, first)) {
		t.Fatalf("the old fire time is still scheduled:\n%s", list.Text)
	}
}

func TestUpdateKeepsFieldsItWasNotGiven(t *testing.T) {
	h, _, ctx := setup(t)
	at := soon(0)
	res, _ := h.Call(ctx, "reminders_create", json.RawMessage(
		`{"prompt":"Water the plants","at":"`+at.Format(time.RFC3339)+`","name":"plants"}`))
	id := createdID(t, res.Text)

	if res, err := h.Call(ctx, "reminders_update", json.RawMessage(
		`{"id":"`+id+`","prompt":"Water the plants and feed the cat"}`)); err != nil || res.IsError {
		t.Fatalf("update = %+v, %v", res, err)
	}
	list, _ := h.Call(ctx, "reminders_list", json.RawMessage(`{}`))
	for _, want := range []string{"feed the cat", when(t, at), "plants"} {
		if !strings.Contains(list.Text, want) {
			t.Fatalf("list missing %q:\n%s", want, list.Text)
		}
	}
}

func TestUpdateRejectsBadInput(t *testing.T) {
	h, _, ctx := setup(t)
	at, other := soon(0), soon(-150*time.Minute)
	res, _ := h.Call(ctx, "reminders_create", json.RawMessage(
		`{"prompt":"Water the plants","at":"`+at.Format(time.RFC3339)+`"}`))
	id := createdID(t, res.Text)

	for name, args := range map[string]string{
		"unknown id":     `{"id":"j-nope","at":"` + other.Format(time.RFC3339) + `"}`,
		"nothing to do":  `{"id":"` + id + `"}`,
		"at and cron":    `{"id":"` + id + `","at":"` + other.Format(time.RFC3339) + `","cron":"0 9 * * *"}`,
		"unparseable at": `{"id":"` + id + `","at":"next tuesdayish"}`,
	} {
		res, err := h.Call(ctx, "reminders_update", json.RawMessage(args))
		if err == nil && !res.IsError {
			t.Fatalf("%s was accepted: %q", name, res.Text)
		}
	}

	list, _ := h.Call(ctx, "reminders_list", json.RawMessage(`{}`))
	if !strings.Contains(list.Text, when(t, at)) || !strings.Contains(list.Text, "Water the plants") {
		t.Fatalf("a refused update disturbed the reminder:\n%s", list.Text)
	}
}

func TestCreateRefusesADuplicateOfAPendingReminder(t *testing.T) {
	h, _, ctx := setup(t)
	first, second := soon(0), soon(-150*time.Minute)
	res, _ := h.Call(ctx, "reminders_create", json.RawMessage(
		`{"prompt":"Text Darren about if he can meet for basketball","at":"`+first.Format(time.RFC3339)+`"}`))
	id := createdID(t, res.Text)

	dup, err := h.Call(ctx, "reminders_create", json.RawMessage(
		`{"prompt":"text darren about if he can meet for basketball!","at":"`+second.Format(time.RFC3339)+`"}`))
	if err == nil && !dup.IsError {
		t.Fatalf("the duplicate was accepted: %q", dup.Text)
	}
	msg := dup.Text
	if err != nil {
		msg = err.Error()
	}
	for _, want := range []string{id, "reminders_update"} {
		if !strings.Contains(msg, want) {
			t.Fatalf("refusal should name %q, got: %s", want, msg)
		}
	}

	if res, err := h.Call(ctx, "reminders_create", json.RawMessage(
		`{"prompt":"Book the badminton court for Thursday","at":"`+second.Format(time.RFC3339)+`"}`)); err != nil || res.IsError {
		t.Fatalf("an unrelated reminder was refused: %+v, %v", res, err)
	}
}

func TestNormalizePromptAndDuplicateFloor(t *testing.T) {
	if got := normalizePrompt("  Text Darren -- about BASKETBALL!! "); got != "text darren about basketball" {
		t.Fatalf("normalizePrompt = %q", got)
	}

	pending := []scheduler.Job{{ID: "j-1", Prompt: "call mom"}}
	if _, ok := duplicatePending(pending, "call dad"); ok {
		t.Fatal("short unrelated prompts were treated as duplicates")
	}
}

func TestRemindersAreKeyedByUserNotAccount(t *testing.T) {
	h, db, ctx := setup(t)
	res, err := h.Call(ctx, "reminders_create", json.RawMessage(`{"prompt":"water the plants on the balcony","at":"in 1h"}`))
	if err != nil || res.IsError {
		t.Fatalf("create = %+v, %v", res, err)
	}
	id := createdID(t, res.Text)

	sc, _ := scope.From(ctx)
	sameUserByEmail := scope.With(context.Background(), scope.UserScope{
		Connector: "email", User: "jake@example.com", Person: sc.Person, Channel: "jake@example.com",
	})
	if list, _ := h.Call(sameUserByEmail, "reminders_list", json.RawMessage(`{}`)); !strings.Contains(list.Text, id) {
		t.Fatalf("the same user on email doesn't see the reminder:\n%s", list.Text)
	}

	b := newUser(t, db, "b@example.com", "UTC")
	other := userCtx("u2", b)
	if list, _ := h.Call(other, "reminders_list", json.RawMessage(`{}`)); strings.Contains(list.Text, id) {
		t.Fatalf("another user listed the reminder:\n%s", list.Text)
	}
	if res, err := h.Call(other, "reminders_update", json.RawMessage(`{"id":"`+id+`","prompt":"hijacked"}`)); err == nil && !res.IsError {
		t.Fatalf("another user updated the reminder: %q", res.Text)
	}
	if _, err := h.Call(other, "reminders_cancel", json.RawMessage(`{"id":"`+id+`"}`)); err != nil {
		t.Fatal(err)
	}
	if list, _ := h.Call(ctx, "reminders_list", json.RawMessage(`{}`)); !strings.Contains(list.Text, id) || strings.Contains(list.Text, "hijacked") {
		t.Fatalf("another user's cancel or update touched the reminder:\n%s", list.Text)
	}
}

func TestUnlinkedAccountsCannotSetReminders(t *testing.T) {
	h, _, _ := setup(t)
	unlinked := scope.With(context.Background(), scope.UserScope{
		Connector: "discord", User: "u9", Person: "discord:u9", Channel: "c1",
	})
	if res, err := h.Call(unlinked, "reminders_create", json.RawMessage(`{"prompt":"x","at":"in 1h"}`)); err == nil && !res.IsError {
		t.Fatalf("an unlinked account set a reminder: %q", res.Text)
	}
}

func TestTimesAreReadAndShownInTheUsersZone(t *testing.T) {
	tokyo, err := time.LoadLocation("Asia/Tokyo")
	if err != nil {
		t.Skipf("zoneinfo unavailable: %v", err)
	}
	db := openDB(t)
	u := newUser(t, db, "a@example.com", "Asia/Tokyo")
	dir := users.NewDirectory(db)
	h := connectWith(t, scheduler.NewJobManager(db, dir.Location))
	ctx := userCtx("u1", u)

	day := time.Now().In(tokyo).AddDate(0, 0, 3)
	want := time.Date(day.Year(), day.Month(), day.Day(), 9, 30, 0, 0, tokyo)
	res, err := h.Call(ctx, "reminders_create", json.RawMessage(
		`{"prompt":"call the bank in the morning","at":"`+want.Format("2006-01-02T15:04")+`"}`))
	if err != nil || res.IsError {
		t.Fatalf("create = %+v, %v", res, err)
	}
	for _, s := range []string{want.Format(time.RFC3339), "9:30am JST"} {
		if !strings.Contains(res.Text, s) {
			t.Fatalf("confirmation %q should contain %q", res.Text, s)
		}
	}
	if list, _ := h.Call(ctx, "reminders_list", json.RawMessage(`{}`)); !strings.Contains(list.Text, "9:30am JST") {
		t.Fatalf("list not in the user's zone:\n%s", list.Text)
	}
	if block := pinnedBlock(t, h, ctx); !strings.Contains(block, "9:30am JST") {
		t.Fatalf("pinned block not in the user's zone:\n%s", block)
	}
}
