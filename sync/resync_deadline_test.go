// Copyright © 2025-2026 Prabhjot Singh Sethi, All Rights reserved
// Author: Prabhjot Singh Sethi <prabhjot.sethi@gmail.com>

package sync

import (
	"context"
	base "errors"
	"testing"
	"time"

	"github.com/go-core-stack/core/db"
	"github.com/go-core-stack/core/errors"
)

// hangingReads blocks FindOne and FindMany until their context ends, as a
// server that stopped answering would, and records whether a deadline was
// set; nothing else is called
type hangingReads struct {
	db.StoreCollection
	hasDeadline bool
}

func (c *hangingReads) FindOne(ctx context.Context, key any, data any) error {
	_, c.hasDeadline = ctx.Deadline()
	<-ctx.Done()
	return ctx.Err()
}

func (c *hangingReads) FindMany(ctx context.Context, filter any, data any, opts ...any) error {
	_, c.hasDeadline = ctx.Deadline()
	<-ctx.Done()
	return ctx.Err()
}

// shortResyncReadTimeout sets the resync read bound to d for one test
func shortResyncReadTimeout(t *testing.T, d time.Duration) {
	t.Helper()
	prev := resyncReadTimeout.Swap(int64(d))
	t.Cleanup(func() { resyncReadTimeout.Store(prev) })
}

// runHook runs hook with a watch context that never ends, as a live watch's
// does, and fails the test unless it returns an error within limit
func runHook(t *testing.T, name string, limit time.Duration, hook func(context.Context) error) {
	t.Helper()
	done := make(chan error, 1)
	go func() { done <- hook(context.Background()) }()
	select {
	case err := <-done:
		if err == nil {
			t.Fatalf("%s: returned nil on a read that never answered", name)
		}
		if !base.Is(err, context.DeadlineExceeded) {
			t.Errorf("%s: returned %v, want the read deadline", name, err)
		}
	case <-time.After(limit):
		t.Fatalf("%s: still running after %s: a hung read holds the watch in Resyncing", name, limit)
	}
}

// Each resync hook of this package bounds its reads, so a read on a server
// that stopped answering fails within the bound, the hook returns the error
// and the watch reopens and runs it again instead of staying in Resyncing.
func TestResyncHooksBoundTheirReads(t *testing.T) {
	shortResyncReadTimeout(t, 50*time.Millisecond)
	limit := 2 * time.Second

	t.Run("owner", func(t *testing.T) {
		col := &hangingReads{}
		tbl := &ownerTableType{col: col, key: &ownerKey{Name: "self-1"}}
		// a read that timed out is not the entry being lost: no panic
		runHook(t, "ResyncCallback", limit, tbl.ResyncCallback)
		if !col.hasDeadline {
			t.Errorf("ResyncCallback: read had no deadline")
		}
	})

	t.Run("provider", func(t *testing.T) {
		col := &hangingReads{}
		tbl := &ProviderTable{col: col}
		runHook(t, "ProviderTable.resync", limit, tbl.resync)
		if !col.hasDeadline {
			t.Errorf("ProviderTable.resync: read had no deadline")
		}
	})

	// the listing answers, and the refresh of each provider then calls the
	// store again: those calls are bounded too
	t.Run("provider refresh", func(t *testing.T) {
		col := &providersScan{n: 3, hangCount: true}
		tbl := &ProviderTable{col: col}
		runHook(t, "ProviderTable.resync", limit, tbl.resync)
		if !col.countDeadline {
			t.Errorf("ProviderTable.resync: provider count had no deadline")
		}
		if col.counts != 1 {
			t.Errorf("counts = %d, want 1: the pass stops at Unavailable", col.counts)
		}
	})

	t.Run("owned", func(t *testing.T) {
		col := &hangingReads{}
		owned := &ownedEntries{col: col, ctx: context.Background(), kind: "locks", prefix: "lock-table"}
		runHook(t, "cleanupOrphans", limit, owned.cleanupOrphans)
		if !col.hasDeadline {
			t.Errorf("cleanupOrphans: scan had no deadline")
		}
	})
}

// ownersScan answers the orphan scan with one entry per named owner
type ownersScan struct {
	db.StoreCollection
	owners []string
	// deletes counts DeleteMany calls; a hanging delete blocks until its
	// context ends, as a server that stopped answering would
	deletes     int
	hangDelete  bool
	delDeadline bool
}

func (c *ownersScan) FindMany(ctx context.Context, filter any, data any, opts ...any) error {
	entries := data.(*[]ownedEntry)
	for _, o := range c.owners {
		*entries = append(*entries, ownedEntry{Owner: o})
	}
	return nil
}

func (c *ownersScan) DeleteMany(ctx context.Context, filter any) (int64, error) {
	c.deletes++
	if !c.hangDelete {
		return 1, nil
	}
	_, c.delDeadline = ctx.Deadline()
	<-ctx.Done()
	return 0, errors.WrapErr(errors.Unavailable, ctx.Err())
}

// ownerReads answers owner-table reads: every owner is NotFound unless
// fail is set, when every read fails with it; with hang set every read
// blocks until its context ends, failing as the driver's error is
// classified (Unavailable)
type ownerReads struct {
	db.StoreCollection
	hang        bool
	fail        error
	reads       int
	hasDeadline bool
}

func (c *ownerReads) FindOne(ctx context.Context, key any, data any) error {
	c.reads++
	if c.fail != nil {
		return c.fail
	}
	if !c.hang {
		return errors.Wrap(errors.NotFound, "owner not found")
	}
	_, c.hasDeadline = ctx.Deadline()
	<-ctx.Done()
	return errors.WrapErr(errors.Unavailable, ctx.Err())
}

// After the scan, cleanupOrphans reads each owner and deletes the entries
// of an absent one. Each of those calls is bounded, and the first call that
// fails Unavailable ends the pass, so a server that stopped answering holds
// the watch for one bound, not one per owner.
func TestCleanupOrphansBoundsOwnerCalls(t *testing.T) {
	shortResyncReadTimeout(t, 50*time.Millisecond)
	limit := 2 * time.Second
	owners := []string{"gone-1", "gone-2", "gone-3"}

	t.Run("owner read", func(t *testing.T) {
		reads := &ownerReads{hang: true}
		col := &ownersScan{owners: owners}
		owned := &ownedEntries{col: col, owners: reads, ctx: context.Background(), kind: "locks", prefix: "lock-table"}
		runHook(t, "cleanupOrphans", limit, owned.cleanupOrphans)
		if !reads.hasDeadline {
			t.Errorf("owner read had no deadline")
		}
		if reads.reads != 1 {
			t.Errorf("owner reads = %d, want 1: the pass stops at Unavailable", reads.reads)
		}
		if col.deletes != 0 {
			t.Errorf("deletes = %d, want 0", col.deletes)
		}
	})

	t.Run("orphan delete", func(t *testing.T) {
		reads := &ownerReads{}
		col := &ownersScan{owners: owners, hangDelete: true}
		owned := &ownedEntries{col: col, owners: reads, ctx: context.Background(), kind: "locks", prefix: "lock-table"}
		runHook(t, "cleanupOrphans", limit, owned.cleanupOrphans)
		if !col.delDeadline {
			t.Errorf("orphan delete had no deadline")
		}
		if col.deletes != 1 {
			t.Errorf("deletes = %d, want 1: the pass stops at Unavailable", col.deletes)
		}
	})

	// an error of one owner's own does not end the pass: every owner is
	// still checked, and the first error is returned
	t.Run("other error", func(t *testing.T) {
		perOwner := errors.Wrap(errors.InvalidArgument, "bad owner entry")
		reads := &ownerReads{fail: perOwner}
		col := &ownersScan{owners: owners}
		owned := &ownedEntries{col: col, owners: reads, ctx: context.Background(), kind: "locks", prefix: "lock-table"}
		if err := owned.cleanupOrphans(context.Background()); !base.Is(err, perOwner) {
			t.Errorf("cleanupOrphans returned %v, want %v", err, perOwner)
		}
		if reads.reads != len(owners) {
			t.Errorf("owner reads = %d, want %d: the pass stopped on a per-owner error", reads.reads, len(owners))
		}
	})
}

// The bound is the one the table resync hooks use for each listing. The
// second check pins the value only: refreshRetry.readTimeout lives in the
// table package and is kept in step with this by hand, so a change there is
// not caught here.
func TestResyncReadTimeoutDefault(t *testing.T) {
	if got := time.Duration(resyncReadTimeout.Load()); got != defaultResyncReadTimeout {
		t.Errorf("resyncReadTimeout = %s, want %s", got, defaultResyncReadTimeout)
	}
	if defaultResyncReadTimeout != 30*time.Second {
		t.Errorf("defaultResyncReadTimeout = %s, want 30s", defaultResyncReadTimeout)
	}
}

// providersScan answers the provider listing with n providers. Count fails
// with fail when it is set; with hangCount set it blocks until its context
// ends, failing as the driver's error is classified (Unavailable).
type providersScan struct {
	db.StoreCollection
	n             int
	hangCount     bool
	fail          error
	counts        int
	countDeadline bool
}

func (c *providersScan) FindMany(ctx context.Context, filter any, data any, opts ...any) error {
	list := data.(*[]listKeyEntry)
	for i := 0; i < c.n; i++ {
		*list = append(*list, listKeyEntry{Key: &providerKey{ExtKey: i}})
	}
	return nil
}

func (c *providersScan) Count(ctx context.Context, filter any) (int64, error) {
	c.counts++
	if c.fail != nil {
		return 0, c.fail
	}
	if !c.hangCount {
		return 1, nil
	}
	_, c.countDeadline = ctx.Deadline()
	<-ctx.Done()
	return 0, errors.WrapErr(errors.Unavailable, ctx.Err())
}

// A failed refresh of one provider, other than Unavailable, does not end
// the reload: every provider is still refreshed, and the first error is
// returned so the watch runs the reload again.
func TestProviderResyncRefreshesEveryProviderOnOtherErrors(t *testing.T) {
	perProvider := errors.Wrap(errors.InvalidArgument, "bad provider entry")
	col := &providersScan{n: 3, fail: perProvider}
	tbl := &ProviderTable{col: col}
	if err := tbl.resync(context.Background()); !base.Is(err, perProvider) {
		t.Errorf("resync returned %v, want %v", err, perProvider)
	}
	if col.counts != 3 {
		t.Errorf("counts = %d, want 3: the reload stopped on a per-provider error", col.counts)
	}
}

// ownerGoneProviders answers the provider listing with one provider whose
// owner is named owner; Count finds no provider, so the observer table is
// left as it is. DeleteMany blocks until its context ends, failing as the
// driver's error is classified (Unavailable).
type ownerGoneProviders struct {
	db.StoreCollection
	owner       string
	deletes     int
	delDeadline bool
}

func (c *ownerGoneProviders) FindMany(ctx context.Context, filter any, data any, opts ...any) error {
	list := data.(*[]listKeyEntry)
	*list = append(*list, listKeyEntry{Key: &providerKey{ExtKey: "p-1"}})
	return nil
}

func (c *ownerGoneProviders) Count(ctx context.Context, filter any) (int64, error) {
	return 0, nil
}

func (c *ownerGoneProviders) FindOne(ctx context.Context, key any, data any) error {
	data.(*providerData).Owner = c.owner
	return nil
}

func (c *ownerGoneProviders) DeleteMany(ctx context.Context, filter any) (int64, error) {
	c.deletes++
	_, c.delDeadline = ctx.Deadline()
	<-ctx.Done()
	return 0, errors.WrapErr(errors.Unavailable, ctx.Err())
}

// When a provider's owner is gone, the delete of its providers is bounded
// too, so a server that stops answering at the delete does not hold the
// watch in Resyncing.
func TestProviderResyncBoundsOwnerGoneDelete(t *testing.T) {
	shortResyncReadTimeout(t, 50*time.Millisecond)
	col := &ownerGoneProviders{owner: "gone-1"}
	tbl := &ProviderTable{col: col, owners: &ownerReads{}, oTbl: &observerTable{providers: map[any]struct{}{}}}
	runHook(t, "ProviderTable.resync", 2*time.Second, tbl.resync)
	if col.deletes != 1 {
		t.Fatalf("deletes = %d, want 1: the owner-gone delete was not reached", col.deletes)
	}
	if !col.delDeadline {
		t.Errorf("owner-gone delete had no deadline")
	}
}

// The startup reload of a located provider table bounds its calls as resync
// does: a listing or a provider read that never answers fails within the
// bound, and the reload ends instead of holding its goroutine until the
// table is cancelled.
func TestProviderStartupReloadBoundsItsReads(t *testing.T) {
	shortResyncReadTimeout(t, 50*time.Millisecond)
	limit := 2 * time.Second

	t.Run("listing", func(t *testing.T) {
		col := &hangingReads{}
		tbl := &ProviderTable{col: col}
		runHook(t, "ProviderTable.startupReload", limit, tbl.startupReload)
		if !col.hasDeadline {
			t.Errorf("startupReload: listing had no deadline")
		}
	})

	t.Run("provider refresh", func(t *testing.T) {
		col := &providersScan{n: 3, hangCount: true}
		tbl := &ProviderTable{col: col}
		runHook(t, "ProviderTable.startupReload", limit, tbl.startupReload)
		if !col.countDeadline {
			t.Errorf("startupReload: provider count had no deadline")
		}
		if col.counts != 1 {
			t.Errorf("counts = %d, want 1: the pass stops at Unavailable", col.counts)
		}
	})
}

// A failed refresh of one provider at startup is logged and returned, not a
// panic, and the other providers are still refreshed.
func TestProviderStartupReloadDoesNotPanic(t *testing.T) {
	perProvider := errors.Wrap(errors.InvalidArgument, "bad provider entry")
	col := &providersScan{n: 3, fail: perProvider}
	tbl := &ProviderTable{col: col}
	if err := tbl.startupReload(context.Background()); !base.Is(err, perProvider) {
		t.Errorf("startupReload returned %v, want %v", err, perProvider)
	}
	if col.counts != 3 {
		t.Errorf("counts = %d, want 3: the reload stopped on a per-provider error", col.counts)
	}
}

// The startup reload runs beside the live watch, so it removes no provider
// from the observer table: one the watch inserted after the listing stays.
func TestProviderStartupReloadKeepsWatchedProviders(t *testing.T) {
	col := &providersScan{n: 0}
	tbl := &ProviderTable{col: col, oTbl: &observerTable{providers: map[any]struct{}{"late": {}}}}
	if err := tbl.startupReload(context.Background()); err != nil {
		t.Fatalf("startupReload returned %v", err)
	}
	if !tbl.oTbl.isProviderAvailable("late") {
		t.Errorf("startupReload removed a provider the watch inserted")
	}
}

// A failed startup reload is run again until a pass succeeds, and the retry
// loop ends when the table's context is cancelled, even while passes keep
// failing.
func TestProviderStartupReloadRetries(t *testing.T) {
	first, maxWait := time.Millisecond, 4*time.Millisecond
	unavailable := errors.Wrap(errors.Unavailable, "server not answering")

	t.Run("failing first pass is retried", func(t *testing.T) {
		passes := 0
		reload := func(context.Context) error {
			passes++
			if passes == 1 {
				return unavailable
			}
			return nil
		}
		done := make(chan struct{})
		go func() {
			retryStartupReload(context.Background(), reload, first, maxWait)
			close(done)
		}()
		select {
		case <-done:
		case <-time.After(2 * time.Second):
			t.Fatalf("retry loop still running after a pass succeeded")
		}
		if passes != 2 {
			t.Errorf("passes = %d, want 2: a failed first pass, then one that succeeds", passes)
		}
	})

	t.Run("exits on cancel", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		failed := make(chan struct{}, 1)
		reload := func(context.Context) error {
			select {
			case failed <- struct{}{}:
			default:
			}
			return unavailable
		}
		done := make(chan struct{})
		go func() {
			retryStartupReload(ctx, reload, first, maxWait)
			close(done)
		}()
		for i := 0; i < 2; i++ { // the first pass, then at least one retry
			select {
			case <-failed:
			case <-time.After(2 * time.Second):
				t.Fatalf("failed pass %d was not retried", i)
			}
		}
		cancel()
		select {
		case <-done:
		case <-time.After(2 * time.Second):
			t.Fatalf("retry loop still running after its context was cancelled")
		}
	})
}

// A Count that times out reaches refresh's caller as Unavailable, with the
// deadline still its cause: refresh's error keeps the Count error's code and
// cause, so callers that classify by code and callers that test the cause
// both see it.
func TestProviderRefreshKeepsUnavailableAndDeadlineCause(t *testing.T) {
	col := &providersScan{fail: errors.WrapErr(errors.Unavailable, context.DeadlineExceeded)}
	tbl := &ProviderTable{col: col}
	call := unbounded(context.Background())
	err := tbl.refresh(&providerKey{ExtKey: "p-1"}, call, call)
	if err == nil {
		t.Fatal("refresh returned nil, want the Count error")
	}
	if code := errors.GetErrCode(err); code != errors.Unavailable {
		t.Errorf("GetErrCode(refresh error) = %v, want Unavailable", code)
	}
	if !base.Is(err, context.DeadlineExceeded) {
		t.Errorf("refresh error %v does not wrap context.DeadlineExceeded", err)
	}
}
