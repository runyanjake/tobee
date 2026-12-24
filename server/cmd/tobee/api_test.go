package main

import (
	"context"
	"testing"
)

func TestEmptyAPIAddrStartsNoListener(t *testing.T) {
	t.Setenv("API_ADDR", "")
	if s := startAPI(context.Background()); s != nil {
		t.Error("API_ADDR=\"\" started a server")
	}
}

func TestAPIAddrStartsAndStops(t *testing.T) {
	t.Setenv("API_ADDR", "127.0.0.1:0")
	ctx, cancel := context.WithCancel(context.Background())
	s := startAPI(ctx)
	if s == nil {
		t.Fatal("no server started")
	}
	cancel()
	s.Wait()
}
