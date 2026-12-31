// Copyright © 2025-2026 Prabhjot Singh Sethi, All Rights reserved
// Author: Prabhjot Singh Sethi <prabhjot.sethi@gmail.com>

package sync

import (
	"context"
	gosync "sync"
	"testing"
	"time"

	"github.com/go-core-stack/core/db"
	"github.com/go-core-stack/core/errors"
)

// flakyScan fails the orphan scan's listing for its first failures calls,
// then lists no entries
type flakyScan struct {
	db.StoreCollection
	mu       gosync.Mutex
	failures int
	scans    int
}

func (c *flakyScan) FindMany(ctx context.Context, filter any, data any, opts ...any) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.scans++
	if c.scans <= c.failures {
		return errors.Wrap(errors.Unavailable, "server selection error")
	}
	return nil
}

func (c *flakyScan) count() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.scans
}

func shortStartupBackoff(t *testing.T) {
	t.Helper()
	minB, maxB := startupScanMinBackoff, startupScanMaxBackoff
	startupScanMinBackoff, startupScanMaxBackoff = time.Millisecond, 4*time.Millisecond
	t.Cleanup(func() { startupScanMinBackoff, startupScanMaxBackoff = minB, maxB })
}

func waitFor(t *testing.T, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatal("condition not met in time")
		}
		time.Sleep(time.Millisecond)
	}
}

// TestCleanupOrphansAtStart_RetriesUntilAScanSucceeds checks that a failed
// startup scan is run again until one succeeds, and then no more.
func TestCleanupOrphansAtStart_RetriesUntilAScanSucceeds(t *testing.T) {
	shortStartupBackoff(t)
	col := &flakyScan{failures: 3}
	o := &ownedEntries{col: col, owners: &ownerReads{}, kind: "locks", prefix: "lock-table"}
	o.cleanupOrphansAtStart(context.Background())
	waitFor(t, func() bool { return col.count() == 4 })
	time.Sleep(20 * time.Millisecond)
	if n := col.count(); n != 4 {
		t.Fatalf("scans = %d after a scan succeeded, want 4", n)
	}
}

// TestCleanupOrphansAtStart_NoRetryWhenTheFirstScanSucceeds checks that a
// scan that succeeds at once starts nothing in the background.
func TestCleanupOrphansAtStart_NoRetryWhenTheFirstScanSucceeds(t *testing.T) {
	shortStartupBackoff(t)
	col := &flakyScan{}
	o := &ownedEntries{col: col, owners: &ownerReads{}, kind: "locks", prefix: "lock-table"}
	o.cleanupOrphansAtStart(context.Background())
	time.Sleep(20 * time.Millisecond)
	if n := col.count(); n != 1 {
		t.Fatalf("scans = %d, want 1", n)
	}
}

// TestCleanupOrphansAtStart_StopsWithTheTable checks that the retries end
// when the table's context does, even while scans keep failing.
func TestCleanupOrphansAtStart_StopsWithTheTable(t *testing.T) {
	shortStartupBackoff(t)
	col := &flakyScan{failures: 1 << 30}
	o := &ownedEntries{col: col, owners: &ownerReads{}, kind: "locks", prefix: "lock-table"}
	ctx, cancel := context.WithCancel(context.Background())
	o.cleanupOrphansAtStart(ctx)
	waitFor(t, func() bool { return col.count() >= 3 })
	cancel()
	time.Sleep(10 * time.Millisecond)
	n := col.count()
	time.Sleep(30 * time.Millisecond)
	if m := col.count(); m != n {
		t.Fatalf("scans went on after the table's context ended: %d then %d", n, m)
	}
}
