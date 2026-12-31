// Copyright © 2025-2026 Prabhjot Singh Sethi, All Rights reserved
// Author: Prabhjot Singh Sethi <prabhjot.sethi@gmail.com>

package sync

import (
	"context"
	base "errors"
	"testing"

	"github.com/go-core-stack/core/db"
	"github.com/go-core-stack/core/errors"
)

// entriesCollection fakes the entries collection the owner callbacks read
// and delete from: FindOne answers findErr or an entry owned by owner, and
// DeleteMany answers deleteErr.
type entriesCollection struct {
	db.StoreCollection
	owner     string
	findErr   error
	deleteErr error
	deletes   int
}

func (c *entriesCollection) FindOne(ctx context.Context, key any, data any) error {
	if c.findErr != nil {
		return c.findErr
	}
	data.(*ownedEntry).Owner = c.owner
	return nil
}

func (c *entriesCollection) DeleteMany(ctx context.Context, filter any) (int64, error) {
	c.deletes++
	if c.deleteErr != nil {
		return 0, c.deleteErr
	}
	return 1, nil
}

func panicked(f func()) (p bool) {
	defer func() { p = recover() != nil }()
	f()
	return false
}

// TestOwnedCallbacks_StoppingSkipsInsteadOfPanicking checks that once the
// table's context has ended, a failed step in either owner callback is left
// to peers, while a live table still panics on the same failure.
func TestOwnedCallbacks_StoppingSkipsInsteadOfPanicking(t *testing.T) {
	failed := base.New("context canceled")
	gone := errors.Wrap(errors.NotFound, "No matching entries found")
	cases := []struct {
		name     string
		stopping bool
		col      *entriesCollection
		call     func(o *ownedEntries)
		want     bool // panic
	}{
		{"owner release, delete fails, live", false, &entriesCollection{deleteErr: failed},
			func(o *ownedEntries) { o.handleOwnerRelease("delete", &ownerKey{Name: "o1"}) }, true},
		{"owner release, delete fails, stopping", true, &entriesCollection{deleteErr: failed},
			func(o *ownedEntries) { o.handleOwnerRelease("delete", &ownerKey{Name: "o1"}) }, false},
		{"entry check, entry read fails, live", false, &entriesCollection{findErr: failed},
			func(o *ownedEntries) { o.checkOwner(&lockKey{}) }, true},
		{"entry check, entry read fails, stopping", true, &entriesCollection{findErr: failed},
			func(o *ownedEntries) { o.checkOwner(&lockKey{}) }, false},
		{"entry check, owner gone, delete fails, live", false, &entriesCollection{owner: "o1", deleteErr: failed},
			func(o *ownedEntries) { o.checkOwner(&lockKey{}) }, true},
		{"entry check, owner gone, delete fails, stopping", true, &entriesCollection{owner: "o1", deleteErr: failed},
			func(o *ownedEntries) { o.checkOwner(&lockKey{}) }, false},
		{"entry check, owner gone, delete succeeds, live", false, &entriesCollection{owner: "o1"},
			func(o *ownedEntries) { o.checkOwner(&lockKey{}) }, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			if tc.stopping {
				cancel()
			}
			o := &ownedEntries{
				col:    tc.col,
				ctx:    ctx,
				kind:   "locks",
				prefix: "lock-table",
				owners: &findOneCollection{err: gone},
			}
			if got := panicked(func() { tc.call(o) }); got != tc.want {
				t.Fatalf("panicked = %v, want %v", got, tc.want)
			}
		})
	}
}

// providerCollection fakes a provider table's collection: Count answers
// countErr, and DeleteMany answers deleteErr.
type providerCollection struct {
	db.StoreCollection
	countErr  error
	deleteErr error
}

func (c *providerCollection) Count(ctx context.Context, filter any) (int64, error) {
	return 0, c.countErr
}

func (c *providerCollection) DeleteMany(ctx context.Context, filter any) (int64, error) {
	return 0, c.deleteErr
}

// TestProviderCallbacks_StoppingSkipsInsteadOfPanicking checks the same for
// the provider table's two callbacks.
func TestProviderCallbacks_StoppingSkipsInsteadOfPanicking(t *testing.T) {
	failed := base.New("context canceled")
	cases := []struct {
		name     string
		stopping bool
		col      *providerCollection
		call     func(t *ProviderTable)
		want     bool // panic
	}{
		{"owner release, delete fails, live", false, &providerCollection{deleteErr: failed},
			func(t *ProviderTable) { t.handleOwnerRelease("delete", &ownerKey{Name: "o1"}) }, true},
		{"owner release, delete fails, stopping", true, &providerCollection{deleteErr: failed},
			func(t *ProviderTable) { t.handleOwnerRelease("delete", &ownerKey{Name: "o1"}) }, false},
		{"provider event, count fails, live", false, &providerCollection{countErr: failed},
			func(t *ProviderTable) { t.Callback("update", &providerKey{}) }, true},
		{"provider event, count fails, stopping", true, &providerCollection{countErr: failed},
			func(t *ProviderTable) { t.Callback("update", &providerKey{}) }, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			if tc.stopping {
				cancel()
			}
			tbl := &ProviderTable{col: tc.col, ctx: ctx}
			if got := panicked(func() { tc.call(tbl) }); got != tc.want {
				t.Fatalf("panicked = %v, want %v", got, tc.want)
			}
		})
	}
}
