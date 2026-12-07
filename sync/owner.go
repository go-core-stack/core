// Copyright © 2025-2026 Prabhjot Singh Sethi, All Rights reserved
// Author: Prabhjot Singh Sethi <prabhjot.sethi@gmail.com>

package sync

import (
	"context"
	"log"
	"reflect"
	"sync"
	"time"

	"github.com/google/uuid"
	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/mongo"

	"github.com/go-core-stack/core/db"
	"github.com/go-core-stack/core/errors"
)

const (
	// Store/Database name for the ownership table
	ownerShipDatabase = "sync"

	// collection name for sync ownership table
	ownerShipCollection = "owner-table"

	// default periodic interval for updating
	// last seen time for owner, in seconds
	defaultOwnerUpdateInterval = 10

	// default number of iterations missed before
	// aging out an entry
	defaultOwnerAgeUpdateMissed = 3
)

type ownerKey struct {
	Name string `bson:"name,omitempty"`
}

type ownerData struct {
	LastSeen int64 `bson:"lastSeen,omitempty"`
}

type ownerTableType struct {
	ctx            context.Context
	store          db.Store
	col            db.StoreCollection
	name           string
	key            *ownerKey
	updateInterval time.Duration
	// lastUpdated is when lastSeen was last written, read and written only
	// by the keepalive loop
	lastUpdated time.Time
}

func (t *ownerTableType) DeleteCallback(op string, wKey interface{}) {
	key := wKey.(*ownerKey)
	if key.Name == t.key.Name {
		log.Panicln("OnwerTable: receiving delete notification of self")
	}
}

// ResyncCallback runs when the delete watch lost continuity and was
// reopened from now: a delete of this process's own entry may have been
// missed, so read the entry back and act as DeleteCallback would have
func (t *ownerTableType) ResyncCallback(ctx context.Context) error {
	log.Printf("owner-table resync hook ran")
	// bounded, so a server that stopped answering fails the read and the
	// watch reads again; a read that timed out is not NotFound, so it is
	// not taken for the entry being lost
	readCtx, cancel := withResyncDeadline(ctx)
	err := t.col.FindOne(readCtx, t.key, &ownerData{})
	cancel()
	if ownerEntryLost(err) {
		log.Panicf("OwnerTable: self %s was deleted while the delete watch lost continuity", t.key.Name)
	}
	if err != nil {
		// returned, so the watch reopens and reads again; meanwhile the
		// keepalive exits once this process can no longer be sure of its
		// entry
		log.Printf("owner-table resync could not read self %s: %s", t.key.Name, err)
		return err
	}
	return nil
}

// ownerEntryLost tells whether a read of this process's own entry found it
// gone
func ownerEntryLost(err error) bool {
	return err != nil && errors.IsNotFound(err)
}

// keepaliveAction is what the keepalive loop does after an update of
// lastSeen
type keepaliveAction int

const (
	keepaliveOK keepaliveAction = iota
	// keepaliveRetry: the update failed, try again at the next tick
	keepaliveRetry
	// keepaliveExit: this process can no longer be sure it still owns
	// what it holds, end it
	keepaliveExit
)

// keepaliveFor decides what follows an update of lastSeen that returned
// err, since was last written successfully. An entry no longer found was
// aged out by another process, which may already have taken over what this
// one owned, so it is exit at once. Any other error may pass with a
// failover and is retried, but only while another process cannot yet see
// the entry as aged out: past (missed-1) intervals without an update the
// next tick may already be too late.
func keepaliveFor(err error, since, interval time.Duration) keepaliveAction {
	if err == nil {
		return keepaliveOK
	}
	if errors.IsNotFound(err) {
		return keepaliveExit
	}
	if since >= (defaultOwnerAgeUpdateMissed-1)*interval {
		return keepaliveExit
	}
	return keepaliveRetry
}

// keepaliveTimeout bounds one update of lastSeen to half an interval, so
// an update stuck on a server that stopped answering cannot hold the
// keepalive past the point where another process sees the entry aged out
func keepaliveTimeout(interval time.Duration) time.Duration {
	return interval / 2
}

func (t *ownerTableType) updateLastSeen() {
	now := time.Now()
	data := &ownerData{
		LastSeen: now.Unix(),
	}
	ctx, cancel := context.WithTimeout(context.Background(), keepaliveTimeout(t.updateInterval))
	err := t.col.UpdateOne(ctx, t.key, data, false)
	cancel()
	// since is taken after the update returned, so the time it took
	// counts against the fence
	switch keepaliveFor(err, time.Since(t.lastUpdated), t.updateInterval) {
	case keepaliveOK:
		t.lastUpdated = now
	case keepaliveRetry:
		log.Printf("failed to update ownership table, retrying: %s", err)
	case keepaliveExit:
		log.Panicf("failed to update ownership table: %s", err)
	}
}

func (t *ownerTableType) deleteAgedOwnerTableEntries() {
	// delete multiple entires, those have atleast missed
	// threshold count of age to timout an entry
	filterTime := time.Now().Add(-1 * defaultOwnerAgeUpdateMissed * t.updateInterval).Unix()

	// bounded as an update of lastSeen is: the sweep runs on the keepalive
	// loop, so a sweep stuck on a server that stopped answering would hold
	// back the next update past the fence
	ctx, cancel := context.WithTimeout(t.ctx, keepaliveTimeout(t.updateInterval))
	defer cancel()
	_, err := t.col.DeleteMany(ctx, agedOwnersFilter(filterTime, t.key.Name))
	if err != nil && !errors.IsNotFound(err) {
		log.Printf("failed to perform delete of aged owner table entries: %s", err)
	}
}

// agedOwnersFilter matches the owner entries not seen since filterTime,
// except self's: whether this process still owns what it holds is decided by
// its keepalive alone. A sweep that ran right after an outage, before the
// keepalive's next update, would otherwise delete self's entry, and the
// delete watch would end the process for an outage it had survived.
func agedOwnersFilter(filterTime int64, self string) bson.D {
	return bson.D{
		{
			Key:   "lastSeen",
			Value: bson.D{{Key: "$lt", Value: filterTime}},
		},
		{
			Key:   "_id.name",
			Value: bson.D{{Key: "$ne", Value: self}},
		},
	}
}

func (t *ownerTableType) allocateOwner(name string) error {
	id := name
	if id == "" {
		id = "unknown"
	}
	data := &ownerData{
		LastSeen: time.Now().Unix(),
	}
	uid := uuid.New()
	if t.key == nil {
		t.key = &ownerKey{
			Name: id + "-" + uid.String(),
		}
	}

	matchDeleteStage := mongo.Pipeline{
		bson.D{{
			Key: "$match",
			Value: bson.D{{
				Key:   "operationType",
				Value: "delete",
			}},
		}},
	}

	err := t.col.SetKeyType(reflect.TypeOf(&ownerKey{}))
	if err != nil {
		return errors.Wrapf(errors.GetErrCode(err), "Got error while setting key type for watch notification: %s", err)
	}

	// watch only for delete notification
	err = t.col.Watch(t.ctx, matchDeleteStage, t.DeleteCallback, db.WithResync(t.ResyncCallback))
	if err != nil {
		return err
	}

	err = t.col.InsertOne(context.Background(), t.key, data)
	if err != nil {
		return err
	}

	log.Printf("Registered Self as %s, in owner-table", t.key.Name)
	t.lastUpdated = time.Now()

	// start a go routine to keep updating the Last Seen time
	// periodically, ensuring that we keep the entry active and
	// not letting it age out
	go func() {
		ticker := time.NewTicker(t.updateInterval)
		for {
			select {
			case <-ticker.C:
				// Trigger a delete for all entries those have atleast
				// missed default number of updates to the database
				// this helps aging out the entry
				t.updateLastSeen()
				t.deleteAgedOwnerTableEntries()
			case <-t.ctx.Done():
				// exit the update loop as the context under which
				// this was running is already closed
				// while exiting also ensure that self ownership is
				// released
				err = t.col.DeleteOne(context.Background(), t.key)
				if err != nil {
					log.Printf("failed deleting self owner entry: %s, got error: %s", t.key.Name, err)
				}
				return
			}
		}
	}()
	return nil
}

var (
	// singleton object for owner table
	ownerTable *ownerTableType

	// mutex for safe initialization of owner table
	ownerTableInit sync.Mutex
)

// Initialize the Sync Owner management constructs, anyone while working with
// this library requires to use this function before actually start consuming
// any functionality from here.
// Also it is callers responsibility to ensure providing uniform store
// definition for all the consuming processes to ensure synchronisation to work
// in a seemless manner
func InitializeOwner(ctx context.Context, store db.Store, name string) error {
	return InitializeOwnerWithUpdateInterval(ctx, store, name, defaultOwnerUpdateInterval)
}

// Initialize the Owner management constructs, anyone while working with
// this library requires to use this function before actually start consuming
// any functionality from here.
// This also allows specifying the interval to ensuring configurability
// Also it is callers responsibility to ensure providing uniform store
// definition for all the consuming processes to ensure synchronisation to work
// in a seemless manner
func InitializeOwnerWithUpdateInterval(ctx context.Context, store db.Store, name string, interval time.Duration) error {
	ownerTableInit.Lock()
	defer ownerTableInit.Unlock()
	if ownerTable != nil {
		return errors.Wrap(errors.AlreadyExists, "Sync Owner Table is already initialized")
	}

	col := store.GetCollection(ownerShipCollection)

	ownerTable = &ownerTableType{
		ctx:            ctx,
		store:          store,
		col:            col,
		name:           name,
		updateInterval: time.Duration(interval * time.Second),
	}

	// allocate owner entry context
	return ownerTable.allocateOwner(name)
}

// Initialize the Sync Owner management constructs, anyone while working with
// this library requires to use this function before actually start consuming
// any functionality from here.
// This function falls back to using the default database, ensuring common
// definition for all the consuming processes to ensure synchronisation to work
// in a seemless manner
func InitializeOwnerTableDefault(ctx context.Context, client db.StoreClient, name string) error {
	store := client.GetDataStore(ownerShipDatabase)
	return InitializeOwnerWithUpdateInterval(ctx, store, name, defaultOwnerUpdateInterval)
}
