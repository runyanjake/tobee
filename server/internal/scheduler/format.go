package scheduler

import (
	"crypto/rand"
	"encoding/hex"
	"time"
)

func NewJobID() string {
	var b [4]byte
	_, _ = rand.Read(b[:])
	return "j-" + hex.EncodeToString(b[:])
}

func FormatWhen(t time.Time, loc *time.Location) string {
	if t.IsZero() {
		return "unknown"
	}
	if loc == nil {
		loc = time.Local
	}
	t = t.In(loc)
	now := time.Now().In(loc)
	switch {
	case sameDay(t, now):
		return t.Format("3:04pm MST") + " today"
	case sameDay(t, now.AddDate(0, 0, 1)):
		return t.Format("3:04pm MST") + " tomorrow"
	default:
		return t.Format("Mon 2 Jan 3:04pm MST")
	}
}

func sameDay(a, b time.Time) bool {
	ay, am, ad := a.Date()
	by, bm, bd := b.Date()
	return ay == by && am == bm && ad == bd
}
