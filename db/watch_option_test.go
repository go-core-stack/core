// Copyright © 2025-2026 Prabhjot Singh Sethi, All Rights reserved
// Author: Prabhjot Singh Sethi <prabhjot.sethi@gmail.com>

package db

import (
	"context"
	"testing"
	"time"
)

func TestWithResyncSetsHook(t *testing.T) {
	var cfg watchConfig
	if cfg.onResync != nil {
		t.Fatalf("hook set without WithResync")
	}
	called := false
	WithResync(func(ctx context.Context) error { called = true; return nil })(&cfg)
	if cfg.onResync == nil {
		t.Fatalf("WithResync did not set the hook")
	}
	_ = cfg.onResync(context.Background(), StreamHealth{})
	if !called {
		t.Fatalf("registered hook was not the one called")
	}
}

func TestWithResyncHealthPassesHealth(t *testing.T) {
	var cfg watchConfig
	want := StreamHealth{LastEvent: time.Unix(1234, 0), Resumes: 3}
	var got StreamHealth
	WithResyncHealth(func(ctx context.Context, lost StreamHealth) error { got = lost; return nil })(&cfg)
	if cfg.onResync == nil {
		t.Fatalf("WithResyncHealth did not set the hook")
	}
	if err := cfg.onResync(context.Background(), want); err != nil {
		t.Fatalf("hook returned %v", err)
	}
	if !got.LastEvent.Equal(want.LastEvent) || got.Resumes != want.Resumes {
		t.Fatalf("hook got %+v, want %+v", got, want)
	}
}

func TestWithResyncKeepsLastRegistered(t *testing.T) {
	var cfg watchConfig
	first, second := false, false
	WithResyncHealth(func(ctx context.Context, _ StreamHealth) error { first = true; return nil })(&cfg)
	WithResync(func(ctx context.Context) error { second = true; return nil })(&cfg)
	_ = cfg.onResync(context.Background(), StreamHealth{})
	if first || !second {
		t.Fatalf("first called %v, second called %v, want only the last registered", first, second)
	}
}
