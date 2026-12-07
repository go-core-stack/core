// Copyright © 2025-2026 Prabhjot Singh Sethi, All Rights reserved
// Author: Prabhjot Singh Sethi <prabhjot.sethi@gmail.com>

package table

import (
	"context"
	base "errors"
	"reflect"
	gosync "sync"
	"testing"
	"time"

	"go.mongodb.org/mongo-driver/v2/bson"

	"github.com/go-core-stack/core/db"
	"github.com/go-core-stack/core/reconciler"
)

// A listing that fails is retried until it succeeds.
func Test_ResyncListRetriesUntilItSucceeds(t *testing.T) {
	b := retryBounds{minDelay: time.Millisecond, maxDelay: 4 * time.Millisecond, readTimeout: time.Second}
	calls := 0
	keys, ok := listKeysForResync(context.Background(), b, func(context.Context) ([]any, error) {
		calls++
		if calls < 3 {
			return nil, base.New("server selection error: no primary")
		}
		return []any{"a"}, nil
	})
	if !ok || len(keys) != 1 || calls != 3 {
		t.Fatalf("got keys %v ok %v after %d calls; want [a] true after 3", keys, ok, calls)
	}
}

// A listing that keeps failing ends with the watch's context.
func Test_ResyncListEndsWithItsContext(t *testing.T) {
	b := retryBounds{minDelay: time.Millisecond, maxDelay: 4 * time.Millisecond, readTimeout: time.Second}
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	_, ok := listKeysForResync(ctx, b, func(context.Context) ([]any, error) {
		return nil, base.New("server selection error: no primary")
	})
	if ok {
		t.Fatalf("listing reported success after its context ended")
	}
}

// keyRecorder records each key it reconciles.
type keyRecorder struct {
	mu   gosync.Mutex
	seen map[string]int
}

func (c *keyRecorder) Reconcile(k any) (*reconciler.Result, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.seen == nil {
		c.seen = map[string]int{}
	}
	c.seen[k.(*MyKey).Name]++
	return &reconciler.Result{}, nil
}

func (c *keyRecorder) count(name string) int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.seen[name]
}

// After a loss of continuity the cache is made to match the collection: a
// row changed in the gap is read again, one deleted is evicted, one inserted
// is loaded, and the reconcilers are notified of each.
func Test_CachedTableResyncReloads(t *testing.T) {
	f := newRetryFixture(t, "resync-cached", 3, retryBounds{minDelay: time.Millisecond, maxDelay: 10 * time.Millisecond, readTimeout: time.Second})
	f.init(t)
	rec := &keyRecorder{}
	if err := f.tbl.Register("resync", rec); err != nil {
		t.Fatalf("Register = %v", err)
	}
	waitFor(t, "replay of existing keys", func() bool { return rec.count("row-000000") == 1 })

	// what the cache would hold had the events of the gap been missed
	func() {
		f.tbl.cacheMu.Lock()
		defer f.tbl.cacheMu.Unlock()
		f.tbl.cache[MyKey{Name: "row-000000"}] = &MyData{Desc: "stale"}
		f.tbl.cache[MyKey{Name: "deleted-in-gap"}] = &MyData{Desc: "stale"}
		delete(f.tbl.cache, MyKey{Name: "row-000001"})
	}()

	if err := f.tbl.resync(context.Background()); err != nil {
		t.Fatalf("resync: %s", err)
	}

	if d, ok := f.cached("row-000000"); !ok || d != "seeded" {
		t.Errorf("row changed in the gap: cached %q %v, want seeded", d, ok)
	}
	if _, ok := f.cached("deleted-in-gap"); ok {
		t.Errorf("row deleted in the gap is still cached")
	}
	if d, ok := f.cached("row-000001"); !ok || d != "seeded" {
		t.Errorf("row inserted in the gap: cached %q %v, want seeded", d, ok)
	}
	for _, name := range []string{"row-000000", "row-000001", "row-000002", "deleted-in-gap"} {
		waitFor(t, "reconcile of "+name, func() bool { return rec.count(name) >= 1 })
	}
}

// A read-through cache re-reads only what it holds; the other rows are
// notified to the reconcilers but not loaded.
func Test_CachedTableResyncReadThroughLoadsNothingNew(t *testing.T) {
	f := newRetryFixture(t, "resync-readthrough", 3, retryBounds{minDelay: time.Millisecond, maxDelay: 10 * time.Millisecond, readTimeout: time.Second})
	f.init(t, WithReadThrough())
	rec := &keyRecorder{}
	if err := f.tbl.Register("resync", rec); err != nil {
		t.Fatalf("Register = %v", err)
	}
	waitFor(t, "replay of existing keys", func() bool { return rec.count("row-000002") == 1 })
	func() {
		f.tbl.cacheMu.Lock()
		defer f.tbl.cacheMu.Unlock()
		f.tbl.cache[MyKey{Name: "row-000000"}] = &MyData{Desc: "stale"}
	}()

	if err := f.tbl.resync(context.Background()); err != nil {
		t.Fatalf("resync: %s", err)
	}

	if d, ok := f.cached("row-000000"); !ok || d != "seeded" {
		t.Errorf("cached row: %q %v, want seeded", d, ok)
	}
	if _, ok := f.cached("row-000001"); ok {
		t.Errorf("read-through resync loaded a row that was not cached")
	}
	waitFor(t, "second reconcile of row-000001", func() bool { return rec.count("row-000001") == 2 })
}

type resyncGenericTable struct {
	Table[MyKey, MyData]
}

// A Table notifies every stored key again.
func Test_TableResyncNotifiesEveryKey(t *testing.T) {
	seedRows(t, "resync-generic", 2)
	client := newCloseTestClient(t)
	t.Cleanup(func() { closeClient(t, client) })
	tbl := &resyncGenericTable{}
	if err := tbl.Initialize(client.GetCollection("test", "resync-generic"), WithGapResync()); err != nil {
		t.Fatalf("Initialize = %v", err)
	}
	rec := &keyRecorder{}
	if err := tbl.Register("resync", rec); err != nil {
		t.Fatalf("Register = %v", err)
	}
	waitFor(t, "replay of existing keys", func() bool { return rec.count("row-000001") == 1 })

	// a row written in the gap, without its event reaching the table
	raw := rawCollection(t, "resync-generic")
	if _, err := raw.UpdateOne(context.Background(),
		bson.D{{Key: "_id", Value: bson.D{{Key: "name", Value: "row-000000"}}}},
		bson.D{{Key: "$set", Value: bson.D{{Key: "desc", Value: "changed"}}}}); err != nil {
		t.Fatalf("update: %s", err)
	}

	if err := tbl.resync(context.Background()); err != nil {
		t.Fatalf("resync: %s", err)
	}
	waitFor(t, "every key notified again", func() bool {
		return rec.count("row-000000") >= 2 && rec.count("row-000001") >= 2
	})
}

// watchOptsCollection records the options a table passes to Watch
type watchOptsCollection struct {
	db.StoreCollection
	opts []db.WatchOption
}

func (c *watchOptsCollection) SetKeyType(reflect.Type) error { return nil }

func (c *watchOptsCollection) Watch(_ context.Context, _ any, _ db.WatchCallbackfn, opts ...db.WatchOption) error {
	c.opts = opts
	return nil
}

// A Table resyncs on a gap only when opted in with WithGapResync; without
// it, its watch registers no resync, so a gap is terminal
func Test_TableGapResyncIsOptIn(t *testing.T) {
	plain := &watchOptsCollection{}
	if err := (&resyncGenericTable{}).Initialize(plain); err != nil {
		t.Fatalf("Initialize = %v", err)
	}
	if len(plain.opts) != 0 {
		t.Errorf("watch options without WithGapResync = %d, want 0", len(plain.opts))
	}
	opted := &watchOptsCollection{}
	if err := (&resyncGenericTable{}).Initialize(opted, WithGapResync()); err != nil {
		t.Fatalf("Initialize = %v", err)
	}
	if len(opted.opts) != 1 {
		t.Errorf("watch options with WithGapResync = %d, want 1 (WithResync)", len(opted.opts))
	}
}
