// Copyright © 2025-2026 Prabhjot Singh Sethi, All Rights reserved
// Author: Prabhjot Singh Sethi <prabhjot.sethi@gmail.com>

package sync

import (
	"context"
	"log"
	gosync "sync"
	"testing"
	"time"

	"github.com/go-core-stack/core/db"
	"github.com/go-core-stack/core/errors"
	"github.com/go-core-stack/core/reconciler"
)

// MyObserver records the providers it is told about. Reconcile runs on the
// reconciler's goroutine and the test reads from its own, so mu guards
// providers.
type MyObserver struct {
	reconciler.Controller
	mu        gosync.Mutex
	providers map[string]struct{}
	tbl       *ProviderTable
}

func (o *MyObserver) count() int {
	o.mu.Lock()
	defer o.mu.Unlock()
	return len(o.providers)
}

func (o *MyObserver) Reconcile(k any) (*reconciler.Result, error) {
	key := k.(string)
	if key == "" {
		log.Panicln("Got invalid key response")
	}
	available := o.tbl.IsProviderAvailable(key)
	o.mu.Lock()
	defer o.mu.Unlock()
	if available {
		o.providers[key] = struct{}{}
	} else {
		delete(o.providers, key)
	}
	return &reconciler.Result{}, nil
}

// closeOnCleanup closes p when the test ends, so a test that stops early
// leaves no provider behind for a later run; for one the test already
// closed, the second close finds nothing and its error is ignored.
func closeOnCleanup(t *testing.T, p *Provider) {
	t.Cleanup(func() { _ = p.Close() })
}

// waitCount polls until the observer has been told of want providers;
// provider changes reach it through the change stream, so they are not
// immediate.
func waitCount(t *testing.T, o *MyObserver, want int) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for {
		got := o.count()
		if got == want {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("expected %d providers, still %d after 10s", want, got)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func Test_ObserverBaseTesting(t *testing.T) {
	config := &db.MongoConfig{
		Host:     "localhost",
		Port:     "27017",
		Username: "root",
		Password: "password",
	}

	client, err := db.NewMongoClient(config)

	if err != nil {
		t.Fatalf("failed to connect to mongo DB Error: %s", err)
	}

	s := client.GetDataStore("test-sync")

	err = InitializeOwner(context.Background(), s, "test-owner")
	if err != nil && !errors.IsAlreadyExists(err) {
		t.Fatalf("Got error while initializing sync owner %s", err)
	}

	tbl, err := LocateProviderTable(s)
	if err != nil {
		t.Fatalf("failed to locate provider Table: %s", err)
	}

	obs := &MyObserver{
		providers: map[string]struct{}{},
		tbl:       tbl,
	}
	_ = tbl.Register("test-observer", obs)

	provider, err := tbl.CreateProvider(context.Background(), "test-key")
	if err != nil {
		t.Fatalf("failed to create Provider: %s", err)
	}
	closeOnCleanup(t, provider)
	waitCount(t, obs, 1)

	// a second provider of the same key leaves the observer at one key.
	// Polling cannot show that nothing changed, so this is checked by the
	// next step: test-key-1 is inserted after it into the same collection,
	// the watch delivers the two changes in that order and the observer is
	// told in that order, so seeing exactly two then shows test-key stayed
	// available through the duplicate.
	providerDup, err := tbl.CreateProvider(context.Background(), "test-key")
	if err != nil {
		t.Fatalf("failed to create Provider: %s", err)
	}
	closeOnCleanup(t, providerDup)

	provider1, err := tbl.CreateProvider(context.Background(), "test-key-1")
	if err != nil {
		t.Fatalf("failed to create provider: %s", err)
	}
	closeOnCleanup(t, provider1)
	waitCount(t, obs, 2)
	_ = provider1.Close()
	_ = providerDup.Close()
	_ = provider.Close()

	waitCount(t, obs, 0)
}
