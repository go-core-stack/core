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

// findOneCollection answers FindOne with err; nothing else is called
type findOneCollection struct {
	db.StoreCollection
	err   error
	calls int
}

func (c *findOneCollection) FindOne(ctx context.Context, key any, data any) error {
	c.calls++
	return c.err
}

func TestOwnerResyncCallback(t *testing.T) {
	notFound := errors.Wrap(errors.NotFound, "No matching entries found")
	cases := []struct {
		name      string
		err       error
		wantPanic bool
	}{
		{"self still present", nil, false},
		{"self deleted while unseen", notFound, true},
		{"read failed, returned so the watch reads again", base.New("server selection error: no primary"), false},
	}
	for _, c := range cases {
		col := &findOneCollection{err: c.err}
		tbl := &ownerTableType{col: col, key: &ownerKey{Name: "self-1"}}
		var got error
		panicked := func() (p bool) {
			defer func() { p = recover() != nil }()
			got = tbl.ResyncCallback(context.Background())
			return false
		}()
		if panicked != c.wantPanic {
			t.Errorf("%s: panicked = %v, want %v", c.name, panicked, c.wantPanic)
		}
		if !c.wantPanic && got != c.err {
			t.Errorf("%s: returned %v, want %v", c.name, got, c.err)
		}
		if col.calls != 1 {
			t.Errorf("%s: FindOne called %d times, want 1", c.name, col.calls)
		}
	}
}

// blockingDeleteMany blocks DeleteMany until its context ends and records
// the deadline it was given; nothing else is called
type blockingDeleteMany struct {
	db.StoreCollection
	deadline    time.Time
	hasDeadline bool
}

func (c *blockingDeleteMany) DeleteMany(ctx context.Context, filter any) (int64, error) {
	c.deadline, c.hasDeadline = ctx.Deadline()
	<-ctx.Done()
	return 0, ctx.Err()
}

// The aged-out sweep runs on the keepalive loop, so a sweep stuck on a
// server that stopped answering must end within the keepalive bound
// instead of holding back the next update of lastSeen.
func TestAgedOwnerSweepIsBounded(t *testing.T) {
	col := &blockingDeleteMany{}
	interval := 200 * time.Millisecond
	tbl := &ownerTableType{
		ctx:            context.Background(),
		col:            col,
		key:            &ownerKey{Name: "self-1"},
		updateInterval: interval,
	}
	start := time.Now()
	done := make(chan struct{})
	go func() {
		tbl.deleteAgedOwnerTableEntries()
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatalf("aged-out sweep did not end on its deadline")
	}
	if !col.hasDeadline {
		t.Fatalf("aged-out sweep ran with no deadline")
	}
	if got, limit := col.deadline.Sub(start), keepaliveTimeout(interval); got > limit+50*time.Millisecond {
		t.Errorf("aged-out sweep deadline %s after start, want at most %s", got, limit)
	}
}
