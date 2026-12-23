// Command tobee-web is the settings web app: people sign up and manage their
// own account (D-063). It runs as its own service next to the
// agent and shares only the database and the memory root with it; the agent
// picks up a change by its settings version on the user's next message.
package main

import (
	"context"
	"log/slog"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"

	"github.com/joho/godotenv"

	"github.com/runyanjake/tobee/internal/sandboxfs"
	"github.com/runyanjake/tobee/internal/store"
	"github.com/runyanjake/tobee/internal/telemetry"
	"github.com/runyanjake/tobee/internal/users"
	"github.com/runyanjake/tobee/web/internal/site"
)

func main() {
	_ = godotenv.Load()
	slog.SetDefault(slog.New(telemetry.NewHandler(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: logLevel()}))))

	dataDir := envOr("DATA_DIR", "data")
	db, err := store.Open(envOr("DB_PATH", filepath.Join(dataDir, "tobee.db")))
	if err != nil {
		fatal("store: open failed", err)
	}
	defer db.Close()
	// New users get their memory folder here, the same root the agent reads (D-056).
	memFS, err := sandboxfs.NewFS(filepath.Join(dataDir, "memory"), 64*1024)
	if err != nil {
		fatal("memory: init failed", err)
	}
	srv, err := site.New(site.Config{
		Users:        &users.Service{DB: db, Memory: memFS, DefaultTimezone: envOr("TZ", "UTC")},
		SecureCookie: strings.EqualFold(os.Getenv("WEB_SECURE_COOKIE"), "true"),
		// Sign-up is open unless WEB_SIGNUP=false; WEB_SIGNUP_CODE gates it.
		SignupDisabled: strings.EqualFold(os.Getenv("WEB_SIGNUP"), "false"),
		SignupCode:     os.Getenv("WEB_SIGNUP_CODE"),
	})
	if err != nil {
		fatal("web: init failed", err)
	}

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()
	if err := srv.Serve(ctx, envOr("WEB_ADDR", ":8080")); err != nil {
		fatal("web: serve failed", err)
	}
	slog.Info("web: stopped")
}

func logLevel() slog.Level {
	var l slog.Level
	if err := l.UnmarshalText([]byte(envOr("LOG_LEVEL", "info"))); err != nil {
		return slog.LevelInfo
	}
	return l
}

func envOr(key, fallback string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return fallback
}

func fatal(msg string, err error) {
	slog.Error(msg, "err", err)
	os.Exit(1)
}
