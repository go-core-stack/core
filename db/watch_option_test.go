// Copyright © 2025-2026 Prabhjot Singh Sethi, All Rights reserved
// Author: Prabhjot Singh Sethi <prabhjot.sethi@gmail.com>

package db

import (
	"context"
	"testing"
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
	_ = cfg.onResync(context.Background())
	if !called {
		t.Fatalf("registered hook was not the one called")
	}
}
