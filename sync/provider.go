// Copyright © 2025-2026 Prabhjot Singh Sethi, All Rights reserved
// Author: Prabhjot Singh Sethi <prabhjot.sethi@gmail.com>

package sync

import (
	"context"
	stderrors "errors"
	"fmt"
	"log"
	"reflect"
	"time"

	"github.com/google/uuid"
	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/mongo"

	"github.com/go-core-stack/core/db"
	"github.com/go-core-stack/core/errors"
	"github.com/go-core-stack/core/reconciler"
)

const (
	// standard provider table name
	defaultProviderTableName = "provider-table"
)

var (
	// singleton object for provider table
	providerTable *ProviderTable
)

type providerKey struct {
	ExtKey     any       `bson:"extKey,omitempty"`
	ProviderId uuid.UUID `bson:"providerId,omitempty"`
	CreateTime int64     `bson:"createTime,omitempty"`
}

type Provider struct {
	key *providerKey
	tbl *ProviderTable
}

type listKeyEntry struct {
	Key *providerKey `bson:"_id,omitempty"`
}

func (p *Provider) Close() error {
	return p.tbl.col.DeleteOne(context.Background(), p.key)
}

type providerData struct {
	Owner string `bson:"owner,omitempty"`
}

type ProviderTable struct {
	// collection name hosting locks for the table
	colName string

	// collection object for the database store
	col db.StoreCollection

	// context in which this lock table is being working on
	ctx context.Context

	// Context cancel function
	cancelFn context.CancelFunc

	// observer table
	oTbl *observerTable

	// owner cleanup for the providers in col
	owned *ownedEntries

	// owners is the owner-table collection refresh reads a provider's
	// owner from; nil means the package's owner-table. Tests set it to a
	// fake.
	owners db.StoreCollection
}

// ownerCol is the owner-table collection refresh reads owners from
func (t *ProviderTable) ownerCol() db.StoreCollection {
	if t.owners != nil {
		return t.owners
	}
	return ownerTable.col
}

// Provider Table callback function, currently meant for
// clearing providers once the owner corresponding to those
// providers no longer exists
// eventually we will handle observers also as part of this
func (t *ProviderTable) Callback(op string, wKey interface{}) {
	key := wKey.(*providerKey)
	err := t.refresh(key, unbounded(context.Background()), unbounded(t.ctx))
	if err != nil {
		var ownerErr *ownerReadError
		if stderrors.As(err, &ownerErr) {
			// as before, a failed owner read leaves the providers in place
			return
		}
		if t.ctx.Err() != nil {
			// stopping: peers that still hold the table run the same
			// cleanup (see ownedEntries.stopping)
			log.Printf("provider-table: stopping, left %v to peers: %s", key, err)
			return
		}
		log.Panicf("%s", err)
	}
}

// callContext gives the context for one database call and its cancel
type callContext func() (context.Context, context.CancelFunc)

// unbounded gives ctx itself for every call
func unbounded(ctx context.Context) callContext {
	return func() (context.Context, context.CancelFunc) {
		return ctx, func() {}
	}
}

// ownerReadError is a failed read of a provider's owner, other than
// NotFound. The watch callback ignores it, as it always has; resync returns
// it.
type ownerReadError struct {
	err error
}

func (e *ownerReadError) Error() string {
	return fmt.Sprintf("failed to read the owner of a provider: %s", e.err)
}

func (e *ownerReadError) Unwrap() error {
	return e.err
}

// refresh updates the observer table for the provider of key, and deletes
// the providers of its owner once that owner no longer exists. Reads run on
// the contexts readCtx gives, the delete on the one writeCtx gives, one per
// call.
func (t *ProviderTable) refresh(key *providerKey, readCtx, writeCtx callContext) error {
	// ensure updating the observer table based on availability
	// or unavailability of provider
	obKey := &observerCountKey{
		ExtKey: key.ExtKey,
	}
	ctx, cancel := readCtx()
	cnt, err := t.col.Count(ctx, obKey)
	cancel()
	if err != nil {
		return errors.WrapErrf(errors.GetErrCode(err), err, "failed to fetch count of providers")
	}
	if cnt == 0 {
		t.oTbl.deleteProvider(obKey.ExtKey)
	} else {
		t.oTbl.insertProvider(obKey.ExtKey)
	}

	entry := &providerData{}
	ctx, cancel = readCtx()
	err = t.col.FindOne(ctx, key, entry)
	cancel()
	if err != nil {
		if errors.IsNotFound(err) {
			return nil
		}
		return errors.WrapErrf(errors.GetErrCode(err), err, "failed to find the entry while working with")
	}

	oKey := &ownerKey{
		Name: entry.Owner,
	}

	oData := &ownerData{}

	ctx, cancel = readCtx()
	err = t.ownerCol().FindOne(ctx, oKey, oData)
	cancel()
	if err == nil {
		return nil
	}
	if !errors.IsNotFound(err) {
		return &ownerReadError{err: err}
	}
	filter := bson.D{{
		Key:   "owner",
		Value: oKey.Name,
	}}
	ctx, cancel = writeCtx()
	_, err = t.col.DeleteMany(ctx, filter)
	cancel()
	if err != nil && !errors.IsNotFound(err) {
		return errors.WrapErrf(errors.GetErrCode(err), err, "failed to perform delete of providers for owner %s", oKey.Name)
	}
	return nil
}

// callback function to handle release of owner object
// responsible for clearing all the providers initiated
// by the specific owner, typically this is run by other
// participating microservices / processes
func (t *ProviderTable) handleOwnerRelease(op string, wKey any) {
	key := wKey.(*ownerKey)

	filter := bson.D{{
		Key:   "owner",
		Value: key.Name,
	}}
	_, err := t.col.DeleteMany(t.ctx, filter)
	if err != nil && !errors.IsNotFound(err) {
		if t.ctx.Err() != nil {
			// stopping: peers that still hold the table run the same
			// cleanup (see ownedEntries.stopping)
			log.Printf("provider-table: stopping, left delete of providers for owner %s to peers: %s", key.Name, err)
			return
		}
		log.Panicf("failed to perform delete of providers for owner %s, got error: %s", key.Name, err)
	}
}

// resync rebuilds the observer table from the providers stored now, after the
// provider watch lost continuity: a provider created in the gap is inserted,
// one deleted in the gap is removed, and one whose owner is gone is deleted.
// Controllers are notified only for what changed.
func (t *ProviderTable) resync(ctx context.Context) error {
	log.Printf("provider-table: change stream lost continuity, reloading providers")
	present, err := t.refreshStored(ctx)
	if err != nil {
		// returned, so the watch reopens and runs the reload again
		return err
	}
	for _, extKey := range t.oTbl.getProviderList() {
		if _, ok := present[extKey]; !ok {
			t.oTbl.deleteProvider(extKey)
		}
	}
	return nil
}

// refreshStored lists the providers stored now and refreshes each, with
// every database call bounded by the resync deadline, and returns the
// external keys listed. As in cleanupOrphans, an Unavailable error ends the
// pass at once, since each further call would wait out its own deadline;
// any other error lets the rest be refreshed, and the first one is returned.
func (t *ProviderTable) refreshStored(ctx context.Context) (map[any]struct{}, error) {
	list := []listKeyEntry{}
	readCtx, cancel := withResyncDeadline(ctx)
	err := t.col.FindMany(readCtx, nil, &list)
	cancel()
	if err != nil {
		log.Printf("provider-table: failed to list providers: %s", err)
		return nil, err
	}
	bounded := func() (context.Context, context.CancelFunc) {
		return withResyncDeadline(ctx)
	}
	present := map[any]struct{}{}
	var failed error
	for _, entry := range list {
		present[entry.Key.ExtKey] = struct{}{}
		err := t.refresh(entry.Key, bounded, bounded)
		if err == nil {
			continue
		}
		log.Printf("provider-table: failed to refresh a provider: %s", err)
		if errors.IsUnavailable(err) {
			return nil, err
		}
		if failed == nil {
			failed = err
		}
	}
	if failed != nil {
		return nil, failed
	}
	return present, nil
}

// startupReload adds the providers already stored when the table is
// located. It runs beside the live watch, so unlike resync it removes
// nothing: a provider the watch inserted after the listing must stay. Its
// error is logged and returned; LocateProviderTableWithName runs it again
// through retryStartupReload until a pass succeeds.
func (t *ProviderTable) startupReload(ctx context.Context) error {
	_, err := t.refreshStored(ctx)
	if err != nil {
		log.Printf("provider-table: startup reload of providers failed: %s", err)
	}
	return err
}

// the wait before the first retry of a failed startup reload, and the
// most it grows to
const (
	startupReloadFirstRetry = time.Second
	startupReloadMaxRetry   = 30 * time.Second
)

// retryStartupReload runs reload until a pass succeeds or ctx ends. After a
// failed pass it waits first, then twice as long after each further failure,
// up to maxWait. A failed startup reload is not repaired by the watch: resync
// runs only when the stream loses continuity, so a provider the reload
// missed would otherwise stay absent until its next event. A pass is safe to
// repeat: it removes nothing and reads each provider's count live.
func retryStartupReload(ctx context.Context, reload func(context.Context) error, first, maxWait time.Duration) {
	wait := first
	for reload(ctx) != nil {
		timer := time.NewTimer(wait)
		select {
		case <-ctx.Done():
			timer.Stop()
			return
		case <-timer.C:
		}
		wait = min(2*wait, maxWait)
	}
}

// Allow a reconciler controller to register and get notified for availability
// and unavailability of providers
func (t *ProviderTable) Register(name string, crtl reconciler.Controller) error {
	return t.oTbl.Register(name, crtl)
}

// Get List of Providers
func (t *ProviderTable) GetProviderList() []any {
	return t.oTbl.getProviderList()
}

// Checks if provider exists
func (t *ProviderTable) IsProviderAvailable(key any) bool {
	return t.oTbl.isProviderAvailable(key)
}

// create provider based on the specified key, typically a string,
// Returns Provider handle, allowing to close the provider
func (t *ProviderTable) CreateProvider(ctx context.Context, extKey any) (*Provider, error) {
	// if ownertable is not initialized, then lock infra cannot be used
	if ownerTable == nil || ownerTable.key == nil {
		return nil, errors.Wrap(errors.InvalidArgument, "owner infra for provider table is not initialized")
	}

	key := &providerKey{
		ExtKey:     extKey,
		CreateTime: time.Now().Unix(),
		ProviderId: uuid.New(),
	}

	data := &providerData{
		Owner: ownerTable.key.Name,
	}

	err := t.col.InsertOne(ctx, key, data)
	if err != nil {
		return nil, err
	}

	return &Provider{
		key: key,
		tbl: t,
	}, nil
}

// Locate Provider table with pre-specified table name
// while working out of standard provider table
func LocateProviderTable(store db.Store) (*ProviderTable, error) {
	return LocateProviderTableWithName(store, defaultProviderTableName)
}

// Locate Provider table with specific table name
// meant for consumers want to work out of non standard Provider tables
func LocateProviderTableWithName(store db.Store, name string) (*ProviderTable, error) {
	if providerTable != nil {
		return providerTable, nil
	}

	// ensure owner table is initialized before proceeding further
	if ownerTable == nil {
		return nil, errors.Wrap(errors.InvalidArgument, "Mandatory! owner table infra not initialized")
	}

	ctx, cancelFn := context.WithCancel(ownerTable.ctx)

	// no existing table found, allocate a new one
	col := store.GetCollection(name)
	table := &ProviderTable{
		colName:  name,
		col:      col,
		ctx:      ctx,
		cancelFn: cancelFn,
		oTbl: &observerTable{
			providers: make(map[any]struct{}),
		},
	}
	table.owned = &ownedEntries{
		col:    col,
		ctx:    ctx,
		kind:   "providers",
		prefix: "provider-table",
	}

	err := table.oTbl.Initialize(ctx, table.oTbl)
	if err != nil {
		cancelFn()
		return nil, err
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

	// watch only for delete notification of lock owner
	err = ownerTable.col.Watch(ctx, matchDeleteStage, table.handleOwnerRelease, table.owned.watchOptions()...)
	if err != nil {
		cancelFn()
		return nil, err
	}

	err = table.col.SetKeyType(reflect.TypeOf(&providerKey{}))
	if err != nil {
		cancelFn()
		return nil, err
	}

	// register to watch for locks, this is relevant for external
	// notification and cleanup as part of handling of release of owners
	err = table.col.Watch(ctx, nil, table.Callback, db.WithResync(table.resync))
	if err != nil {
		cancelFn()
		return nil, err
	}

	go retryStartupReload(ctx, table.startupReload, startupReloadFirstRetry, startupReloadMaxRetry)

	return table, nil
}
