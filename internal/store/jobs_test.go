package store

import (
	"context"
	"errors"
	"testing"
	"time"
)

func TestJobsAreScopedToTheirUser(t *testing.T) {
	db := open(t)
	ctx := context.Background()
	a := mustCreate(t, db, "a@example.com").ID
	b := mustCreate(t, db, "b@example.com").ID
	at := time.Now().Add(time.Hour).Truncate(time.Second)
	j := Job{ID: "j-1", Prompt: "mine", At: at, Timezone: "Asia/Tokyo", Connector: "discord", Channel: "c1", CreatedAt: time.Now()}
	if err := db.For(a).SaveJob(ctx, j); err != nil {
		t.Fatal(err)
	}
	j.Prompt = "taken"
	if err := db.For(b).SaveJob(ctx, j); !errors.Is(err, ErrNotFound) {
		t.Fatalf("b saving a's job id = %v, want ErrNotFound", err)
	}
	if err := db.For(b).DeleteJob(ctx, "j-1"); err != nil {
		t.Fatal(err)
	}
	if got, _ := db.For(b).Jobs(ctx); len(got) != 0 {
		t.Fatalf("b sees %+v", got)
	}
	got, _ := db.For(a).Jobs(ctx)
	if len(got) != 1 || got[0].Prompt != "mine" || got[0].UserID != a || !got[0].At.Equal(at) || got[0].Timezone != "Asia/Tokyo" {
		t.Fatalf("a's job = %+v", got)
	}
}

func TestDeletingAUserDeletesTheirJobs(t *testing.T) {
	db := open(t)
	ctx := context.Background()
	a := mustCreate(t, db, "a@example.com").ID
	if err := db.For(a).SaveJob(ctx, Job{ID: "j-1", Prompt: "x", Cron: "@daily", Connector: "discord", Channel: "c1", CreatedAt: time.Now()}); err != nil {
		t.Fatal(err)
	}
	if err := db.Admin().DeleteUser(ctx, a); err != nil {
		t.Fatal(err)
	}
	if all, _ := db.Admin().Jobs(ctx); len(all) != 0 {
		t.Fatalf("jobs left after deleting their user: %+v", all)
	}
}

func TestImportJobsIsAllOrNothingAndRepeatable(t *testing.T) {
	db := open(t)
	ctx := context.Background()
	a := mustCreate(t, db, "a@example.com").ID
	good := Job{ID: "j-1", UserID: a, Prompt: "x", Cron: "@daily", Connector: "discord", Channel: "c1", CreatedAt: time.Now()}
	bad := Job{ID: "j-2", UserID: "u-missing", Prompt: "y", Cron: "@daily", Connector: "discord", Channel: "c1", CreatedAt: time.Now()}
	if _, err := db.Admin().ImportJobs(ctx, []Job{good, bad}); err == nil {
		t.Fatal("an import with an unknown user succeeded")
	}
	if all, _ := db.Admin().Jobs(ctx); len(all) != 0 {
		t.Fatalf("a failed import left %+v", all)
	}
	for want, i := 1, 0; i < 2; i, want = i+1, 0 {
		n, err := db.Admin().ImportJobs(ctx, []Job{good})
		if err != nil || n != want {
			t.Fatalf("import #%d = %d, %v; want %d", i+1, n, err, want)
		}
	}
}
