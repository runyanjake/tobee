package main

import (
	"bytes"
	"context"
	"path/filepath"
	"strings"
	"testing"

	"github.com/runyanjake/tobee/internal/sandboxfs"
	"github.com/runyanjake/tobee/internal/store"
	"github.com/runyanjake/tobee/internal/users"
)

func TestUserCommandManagesUsersFromTheBackend(t *testing.T) {
	users.Iterations = 1000
	dir := t.TempDir()
	db, err := store.Open(filepath.Join(dir, "tobee.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	mem, _ := sandboxfs.NewFS(filepath.Join(dir, "memory"), 0)
	svc := &users.Service{DB: db, Memory: mem, DefaultTimezone: "UTC"}
	ctx := context.Background()
	run := func(stdin string, args ...string) string {
		t.Helper()
		var out bytes.Buffer
		if err := runUser(ctx, svc, args, strings.NewReader(stdin), &out); err != nil {
			t.Fatalf("%v: %v", args, err)
		}
		return out.String()
	}

	run("correct horse\n", "create", "jake@example.com", "-first", "Jake", "-last", "Runyan", "-password-stdin")
	run("", "link", "jake@example.com", "discord", "123")
	run("", "disable", "jake@example.com")
	if out := run("", "list"); !strings.Contains(out, "jake@example.com") || !strings.Contains(out, "Jake Runyan") || !strings.Contains(out, "disabled") {
		t.Fatalf("list:\n%s", out)
	}
	run("", "enable", "jake@example.com")
	run("", "email", "jake@example.com", "jake@new.example")
	if _, err := svc.Authenticate(ctx, "jake@new.example", "correct horse"); err != nil {
		t.Fatal("password or email not set")
	}
	if id, _ := db.Admin().Resolve(ctx, "discord", "123"); id == "" {
		t.Fatal("account not linked")
	}
	run("", "delete", "jake@new.example")
	if _, err := db.Admin().UserByEmail(ctx, "jake@new.example"); err == nil {
		t.Fatal("user not deleted")
	}
	if err := runUser(ctx, svc, []string{"frobnicate"}, nil, &bytes.Buffer{}); err == nil {
		t.Fatal("unknown command accepted")
	}
}
