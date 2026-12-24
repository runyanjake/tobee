package api

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"time"
)

const shutdownTimeout = 5 * time.Second

type Config struct {
	Addr                 string
	DiscordApplicationID string
}

type Server struct {
	addr    string
	appID   string
	handler http.Handler
	done    chan struct{}
}

func New(cfg Config) *Server {
	s := &Server{addr: cfg.Addr, appID: validApplicationID(cfg.DiscordApplicationID), done: make(chan struct{})}
	s.handler = s.routes()
	return s
}

func (s *Server) Handler() http.Handler { return s.handler }

// Start binds synchronously so a taken port fails boot; serving and the
// ctx-driven shutdown run in the background until Wait returns.
func (s *Server) Start(ctx context.Context) error {
	ln, err := net.Listen("tcp", s.addr)
	if err != nil {
		return fmt.Errorf("api: listen %s: %w", s.addr, err)
	}
	s.Serve(ctx, ln)
	return nil
}

func (s *Server) Serve(ctx context.Context, ln net.Listener) {
	srv := &http.Server{
		Handler:           s.handler,
		ReadHeaderTimeout: 5 * time.Second,
		ReadTimeout:       10 * time.Second,
		WriteTimeout:      10 * time.Second,
		IdleTimeout:       60 * time.Second,
	}
	slog.Info("api: listening", "addr", ln.Addr().String())
	served := make(chan struct{})
	go func() {
		defer close(served)
		if err := srv.Serve(ln); err != nil && !errors.Is(err, http.ErrServerClosed) {
			slog.Error("api: serve failed", "err", err)
		}
	}()
	go func() {
		defer close(s.done)
		select {
		case <-ctx.Done():
		case <-served:
			return
		}
		sctx, cancel := context.WithTimeout(context.Background(), shutdownTimeout)
		defer cancel()
		if err := srv.Shutdown(sctx); err != nil {
			slog.Warn("api: shutdown forced", "err", err)
			srv.Close()
		}
		<-served
	}()
}

func (s *Server) Wait() { <-s.done }
