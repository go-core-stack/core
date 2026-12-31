// Copyright © 2025-2026 Prabhjot Singh Sethi, All Rights reserved
// Author: Prabhjot Singh Sethi <prabhjot.sethi@gmail.com>

package sync

import (
	"context"
	"log"
	"time"

	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/mongo"
	"go.mongodb.org/mongo-driver/v2/mongo/options"

	"github.com/go-core-stack/core/db"
	"github.com/go-core-stack/core/errors"
)

// ownedEntry is the part of a stored entry that owner cleanup reads: every
// table whose entries belong to the process that wrote them stores the
// owner's name under "owner".
type ownedEntry struct {
	Owner string `bson:"owner,omitempty"`
}

// ownedEntries is the owner cleanup shared by every table whose entries live
// only as long as the process that wrote them: when an owner leaves the
// owner-table, or is found absent, every entry it wrote is deleted.
type ownedEntries struct {
	// collection holding the entries
	col db.StoreCollection

	// context the table works in; ends with the owner infrastructure
	ctx context.Context

	// what the entries are, for log messages ("locks")
	kind string

	// log prefix naming the table kind ("lock-table")
	prefix string

	// noGapResync leaves a gap in the table's watches terminal instead of
	// scanning for orphans again; set for lock tables not opted in with
	// WithLockGapResync
	noGapResync bool

	// owners is the owner-table collection cleanupOrphans and checkOwner
	// read owners from; nil means the package's owner-table. Tests set it to
	// a fake.
	owners db.StoreCollection
}

// ownerCol is the owner-table collection owner cleanup reads owners from
func (o *ownedEntries) ownerCol() db.StoreCollection {
	if o.owners != nil {
		return o.owners
	}
	return ownerTable.col
}

// deleteOwner deletes every entry written by the named owner. Finding none
// is not an error.
func (o *ownedEntries) deleteOwner(ctx context.Context, owner string) error {
	filter := bson.D{{
		Key:   "owner",
		Value: owner,
	}}
	_, err := o.col.DeleteMany(ctx, filter)
	if err != nil && !errors.IsNotFound(err) {
		return err
	}
	return nil
}

// releaseOwned deletes one entry only while it is still the named owner's:
// the delete matches the key and the owner, so a release arriving after
// owner cleanup has removed the entry cannot delete one another process has
// since written under the same key. It returns NotFound when there is
// nothing of the owner's left to delete. Every handle that releases an
// owned entry (a lock, an ephemeral entry) goes through it.
func releaseOwned(col db.StoreCollection, key any, owner string) error {
	filter := bson.D{
		{Key: "_id", Value: key},
		{Key: "owner", Value: owner},
	}
	_, err := col.DeleteMany(context.Background(), filter)
	return err
}

// stopping reports whether the table's context has ended: this process is
// leaving, and has cancelled its owner context, possibly before its own
// graceful shutdown drains. A change event already buffered can still reach
// a callback then. Peers that still hold the table run the same cleanup, so
// a step this process can no longer complete is skipped, not a reason to
// panic part way through its shutdown.
func (o *ownedEntries) stopping() bool {
	return o.ctx.Err() != nil
}

// handleOwnerRelease is the owner-table delete watch: the owner has gone, so
// its entries go too.
func (o *ownedEntries) handleOwnerRelease(op string, wKey any) {
	key := wKey.(*ownerKey)
	if err := o.deleteOwner(o.ctx, key.Name); err != nil {
		if o.stopping() {
			log.Printf("%s: stopping, left delete of %s for owner %s to peers: %s", o.prefix, o.kind, key.Name, err)
			return
		}
		log.Panicf("failed to perform delete of %s for owner %s, got error: %s", o.kind, key.Name, err)
	}
}

// checkOwner handles a non-delete event on an entry: if the entry's owner is
// no longer in the owner-table, every entry of that owner is deleted. This
// catches an entry written by an owner that aged out around the write.
func (o *ownedEntries) checkOwner(wKey any) {
	data := &ownedEntry{}
	err := o.col.FindOne(context.Background(), wKey, data)
	if err != nil {
		if errors.IsNotFound(err) {
			return
		}
		if o.stopping() {
			log.Printf("%s: stopping, left owner check of %v to peers: %s", o.prefix, wKey, err)
			return
		}
		log.Panicln(o.prefix+": failed to find entry corresponding to key", wKey)
	}

	oKey := &ownerKey{
		Name: data.Owner,
	}
	oData := &ownerData{}
	err = o.ownerCol().FindOne(context.Background(), oKey, oData)
	if err != nil && errors.IsNotFound(err) {
		if err := o.deleteOwner(o.ctx, oKey.Name); err != nil {
			if o.stopping() {
				log.Printf("%s: stopping, left delete of %s for owner %s to peers: %s", o.prefix, o.kind, oKey.Name, err)
				return
			}
			log.Panicf("failed to perform delete of %s for owner %s, got error: %s", o.kind, oKey.Name, err)
		}
	}
}

// cleanupOrphans scans all existing entries and deletes those whose owner no
// longer exists in the owner-table. It runs when a table is located
// (cleanupOrphansAtStart, retried until it succeeds), for
// entries left by a process that died and aged out before this one started
// watching: no change event will fire for those. It runs again whenever a
// watch of the table or of the owner-table lost continuity, as owner deletes
// and entry writes missed then would leave the same orphans.
func (o *ownedEntries) cleanupOrphans(ctx context.Context) error {
	// only the owner is needed; an entry may carry meta of any size
	var entries []ownedEntry
	ownerOnly := options.Find().SetProjection(bson.D{{Key: "owner", Value: 1}})
	// each call is bounded, so a server that stopped answering fails the
	// scan and the watch runs it again instead of staying in Resyncing
	scanCtx, cancel := withResyncDeadline(ctx)
	err := o.col.FindMany(scanCtx, nil, &entries, ownerOnly)
	cancel()
	if err != nil {
		log.Printf("%s: failed to scan %s for orphan cleanup: %v", o.prefix, o.kind, err)
		return err
	}

	// Collect unique owners from all entries.
	owners := make(map[string]bool)
	for _, e := range entries {
		if e.Owner != "" {
			owners[e.Owner] = true
		}
	}

	// Check each owner against the owner-table and delete orphans. Every
	// owner is checked despite a failure of its own, and the first failure
	// is returned, so a resync runs the scan again. An Unavailable error
	// (the server stopped answering, or a call ran out its deadline) ends
	// the pass at once: each further call would wait out its own deadline,
	// holding the watch in Resyncing for one bound per call.
	var failed error
	for ownerName := range owners {
		oKey := &ownerKey{Name: ownerName}
		oData := &ownerData{}
		readCtx, cancel := withResyncDeadline(ctx)
		err := o.ownerCol().FindOne(readCtx, oKey, oData)
		cancel()
		if err == nil {
			continue
		}
		if !errors.IsNotFound(err) {
			log.Printf("%s: failed to read owner %s for orphan cleanup: %v", o.prefix, ownerName, err)
			if errors.IsUnavailable(err) {
				return err
			}
			if failed == nil {
				failed = err
			}
			continue
		}
		delCtx, cancel := withResyncDeadline(ctx)
		delErr := o.deleteOwner(delCtx, ownerName)
		cancel()
		if delErr != nil {
			log.Printf("%s: failed to delete orphaned %s for owner %s: %v", o.prefix, o.kind, ownerName, delErr)
			if errors.IsUnavailable(delErr) {
				return delErr
			}
			if failed == nil {
				failed = delErr
			}
		} else {
			log.Printf("%s: cleaned up orphaned %s for owner %s", o.prefix, o.kind, ownerName)
		}
	}
	return failed
}

// startupScanMinBackoff and startupScanMaxBackoff bound the wait between
// attempts of a startup orphan scan that failed; tests shorten them.
var (
	startupScanMinBackoff = time.Second
	startupScanMaxBackoff = 30 * time.Second
)

// cleanupOrphansAtStart runs the orphan scan a table runs when it is
// located. Entries of owners already gone before the table's watches opened
// get no change event, so this scan is the only thing that removes them
// until a watch loses continuity. A failed scan is therefore retried in the
// background, with backoff, until one succeeds or ctx, the table's context,
// ends. Locating the table does not wait for the retries.
func (o *ownedEntries) cleanupOrphansAtStart(ctx context.Context) {
	if o.cleanupOrphans(ctx) == nil {
		return
	}
	wait, maxWait := startupScanMinBackoff, startupScanMaxBackoff
	go func() {
		for attempt := 2; ; attempt++ {
			timer := time.NewTimer(wait)
			select {
			case <-ctx.Done():
				timer.Stop()
				return
			case <-timer.C:
			}
			if o.cleanupOrphans(ctx) == nil {
				log.Printf("%s: startup orphan scan of %s succeeded at attempt %d", o.prefix, o.kind, attempt)
				return
			}
			wait = min(2*wait, maxWait)
		}
	}()
}

// watchOwnerRelease subscribes to owner-table deletes, so an owner's entries
// are deleted when it goes.
func (o *ownedEntries) watchOwnerRelease(ctx context.Context) error {
	matchDeleteStage := mongo.Pipeline{
		bson.D{{
			Key: "$match",
			Value: bson.D{{
				Key:   "operationType",
				Value: "delete",
			}},
		}},
	}
	return ownerTable.col.Watch(ctx, matchDeleteStage, o.handleOwnerRelease, o.watchOptions()...)
}

// watchOptions are the options every watch of an owned table registers.
// With gap resync on, the events missed in a gap were owner deletes or entry
// writes, and both are made up for by scanning for orphans again; with it
// off, a gap is terminal and the watch panics, as it did before resuming was
// added.
func (o *ownedEntries) watchOptions() []db.WatchOption {
	if o.noGapResync {
		return nil
	}
	return []db.WatchOption{db.WithResync(func(ctx context.Context) error {
		log.Printf("%s: change stream lost continuity, scanning %s for orphans again", o.prefix, o.kind)
		return o.cleanupOrphans(ctx)
	})}
}
