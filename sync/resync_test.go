// Copyright © 2025-2026 Prabhjot Singh Sethi, All Rights reserved
// Author: Prabhjot Singh Sethi <prabhjot.sethi@gmail.com>

package sync

import (
	"context"
	base "errors"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/go-core-stack/core/db"
	"github.com/go-core-stack/core/errors"
)

// The aged-out sweep deletes other owners not seen in time, but never this
// process's own entry, however old: that is the keepalive's to decide.
func Test_AgedOwnerSweepSparesSelf(t *testing.T) {
	_ = lockCleanupStore(t)
	old := time.Now().Add(-time.Hour).Unix()
	self := &ownerKey{Name: "sweep-self-" + uuid.NewString()}
	other := &ownerKey{Name: "sweep-other-" + uuid.NewString()}
	for _, k := range []*ownerKey{self, other} {
		if err := ownerTable.col.InsertOne(context.Background(), k, &ownerData{LastSeen: old}); err != nil {
			t.Fatalf("insert owner %s: %s", k.Name, err)
		}
	}
	defer func() { _ = ownerTable.col.DeleteOne(context.Background(), self) }()

	sweeper := &ownerTableType{
		ctx:            context.Background(),
		col:            ownerTable.col,
		key:            self,
		updateInterval: defaultOwnerUpdateInterval * time.Second,
	}
	sweeper.deleteAgedOwnerTableEntries()

	if err := ownerTable.col.FindOne(context.Background(), self, &ownerData{}); err != nil {
		t.Errorf("own aged entry was swept: %v", err)
	}
	if err := ownerTable.col.FindOne(context.Background(), other, &ownerData{}); !errors.IsNotFound(err) {
		t.Errorf("other aged owner: got %v, want NotFound", err)
	}
}

// After a loss of continuity the provider resync puts back a provider
// created in the gap and removes one deleted in it.
func Test_ProviderResyncRebuildsObservers(t *testing.T) {
	s := lockCleanupStore(t)
	tbl, err := LocateProviderTable(s)
	if err != nil {
		t.Fatalf("failed to locate provider table: %s", err)
	}
	extKey := "resync-" + uuid.NewString()
	p, err := tbl.CreateProvider(context.Background(), extKey)
	if err != nil {
		t.Fatalf("CreateProvider: %s", err)
	}
	defer func() { _ = p.Close() }()
	deadline := time.Now().Add(10 * time.Second)
	for !tbl.IsProviderAvailable(extKey) {
		if time.Now().After(deadline) {
			t.Fatalf("provider %s never became available", extKey)
		}
		time.Sleep(10 * time.Millisecond)
	}

	// what the observer table would hold had the events of the gap been
	// missed: the provider created is unknown, and one deleted remains
	gone := "resync-gone-" + uuid.NewString()
	func() {
		tbl.oTbl.mu.Lock()
		defer tbl.oTbl.mu.Unlock()
		delete(tbl.oTbl.providers, extKey)
		tbl.oTbl.providers[gone] = struct{}{}
	}()

	if err := tbl.resync(context.Background()); err != nil {
		t.Fatalf("resync: %s", err)
	}

	if !tbl.IsProviderAvailable(extKey) {
		t.Errorf("provider created in the gap is not available after resync")
	}
	if tbl.IsProviderAvailable(gone) {
		t.Errorf("provider deleted in the gap is still available after resync")
	}
}

// failFindMany fails the first FindMany with err and passes the rest, and
// every other call, to the collection it wraps
type failFindMany struct {
	db.StoreCollection
	err   error
	calls int
}

func (c *failFindMany) FindMany(ctx context.Context, filter any, data any, opts ...any) error {
	c.calls++
	if c.calls == 1 {
		return c.err
	}
	return c.StoreCollection.FindMany(ctx, filter, data, opts...)
}

// A provider resync whose reload fails returns the error, so the watch
// reopens and runs it again, and changes nothing until a run succeeds.
func Test_ProviderResyncFailedReadReturnsError(t *testing.T) {
	s := lockCleanupStore(t)
	tbl, err := LocateProviderTable(s)
	if err != nil {
		t.Fatalf("failed to locate provider table: %s", err)
	}
	gone := "resync-gone-" + uuid.NewString()
	func() {
		tbl.oTbl.mu.Lock()
		defer tbl.oTbl.mu.Unlock()
		tbl.oTbl.providers[gone] = struct{}{}
	}()
	readErr := base.New("server selection error: no primary")
	resyncTbl := &ProviderTable{col: &failFindMany{StoreCollection: tbl.col, err: readErr}, oTbl: tbl.oTbl}

	if err := resyncTbl.resync(context.Background()); !base.Is(err, readErr) {
		t.Fatalf("first resync: got %v, want the read error", err)
	}
	if !tbl.IsProviderAvailable(gone) {
		t.Errorf("a failed resync changed the providers")
	}
	if err := resyncTbl.resync(context.Background()); err != nil {
		t.Fatalf("second resync: %s", err)
	}
	if tbl.IsProviderAvailable(gone) {
		t.Errorf("provider deleted in the gap is still available after the resync that succeeded")
	}
}

// An owned-entries resync whose scan fails returns the error, so the watch
// reopens and scans again, and the orphan goes once a scan succeeds. The
// entries are not watched here, so only the scan deletes the orphan.
func Test_OwnedResyncFailedScanReturnsError(t *testing.T) {
	s := lockCleanupStore(t)
	col := s.GetCollection("lock-cleanup-" + uuid.NewString())
	orphan := &lockKey{Scope: "scope-1", Name: "orphan"}
	insertLockAs(t, col, "gone-owner-"+uuid.NewString(), orphan)

	readErr := base.New("server selection error: no primary")
	owned := &ownedEntries{
		col:    &failFindMany{StoreCollection: col, err: readErr},
		ctx:    context.Background(),
		kind:   "locks",
		prefix: "lock-table",
	}
	if err := owned.cleanupOrphans(context.Background()); !base.Is(err, readErr) {
		t.Fatalf("first scan: got %v, want the read error", err)
	}
	if err := col.FindOne(context.Background(), orphan, &lockData{}); err != nil {
		t.Fatalf("orphan went on a failed scan: %v", err)
	}
	if err := owned.cleanupOrphans(context.Background()); err != nil {
		t.Fatalf("second scan: %s", err)
	}
	if err := col.FindOne(context.Background(), orphan, &lockData{}); !errors.IsNotFound(err) {
		t.Errorf("orphan after the scan that succeeded: got %v, want NotFound", err)
	}
}
