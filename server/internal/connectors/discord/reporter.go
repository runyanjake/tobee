package discord

import (
	"context"
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/runyanjake/tobee/server/internal/abilities"
)

func (b *Bot) Reporter() abilities.Reporter { return discReporter{b: b} }

type discReporter struct{ b *Bot }

func (r discReporter) Name() string { return "discord" }

func (r discReporter) Render(_ context.Context, since time.Time) (string, string) {
	r.b.statsMu.RLock()
	connect := r.b.connect
	lastRx := r.b.lastRx
	rxLog := append([]rxEvent(nil), r.b.rxLog...)
	rxHead := r.b.rxHead
	rxFill := r.b.rxFill
	r.b.statsMu.RUnlock()

	connected := !connect.IsZero()

	inbound := 0
	channels := map[string]int{}
	count := func(ev rxEvent) {
		if ev.At.IsZero() {
			return
		}
		if !since.IsZero() && ev.At.Before(since) {
			return
		}
		inbound++
		channels[ev.Ch]++
	}
	if rxFill {
		for i := 0; i < len(rxLog); i++ {
			count(rxLog[(rxHead+i)%len(rxLog)])
		}
	} else {
		for i := 0; i < rxHead; i++ {
			count(rxLog[i])
		}
	}

	var full strings.Builder
	fmt.Fprintf(&full, "Doing: %s\n", discordDoingLine(connected, connect, r.b.channelID, lastRx))
	if inbound == 0 {
		full.WriteString("Done: no inbound messages in window\n")
	} else {
		fmt.Fprintf(&full, "Done: %d inbound — %s\n", inbound, discordChannelCounts(channels))
	}
	full.WriteString("Waiting: —\n")

	// Being connected with nothing to show is not news; say what was handled,
	// or that the connection is down (D-035).
	var summary string
	switch {
	case !connected:
		summary = "I'm not connected to Discord right now"
	case inbound == 0:
		summary = ""
	default:
		summary = fmt.Sprintf("I've handled %d message%s on Discord", inbound, discordPlural(inbound))
	}
	return full.String(), summary
}

func discordDoingLine(connected bool, connect time.Time, channel string, lastRx time.Time) string {
	if !connected {
		return "offline"
	}
	parts := []string{fmt.Sprintf("connected since %s", connect.Format(time.RFC3339))}
	if channel != "" {
		parts = append(parts, fmt.Sprintf("channel=%s", channel))
	}
	if !lastRx.IsZero() {
		parts = append(parts, fmt.Sprintf("last RX %s", lastRx.Format(time.RFC3339)))
	}
	return strings.Join(parts, ", ")
}

func discordChannelCounts(m map[string]int) string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	out := make([]string, 0, len(keys))
	for _, k := range keys {
		out = append(out, fmt.Sprintf("%s=%d", k, m[k]))
	}
	return strings.Join(out, ", ")
}

func discordPlural(n int) string {
	if n == 1 {
		return ""
	}
	return "s"
}
