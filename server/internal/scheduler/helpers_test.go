package scheduler

import (
	"context"
	"path/filepath"
	"testing"

	"github.com/runyanjake/tobee/internal/store"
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
