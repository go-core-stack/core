// Copyright © 2025-2026 Prabhjot Singh Sethi, All Rights reserved
// Author: Prabhjot Singh Sethi <prabhjot.sethi@gmail.com>

// Initial reference and motivation taken from
// https://gitlab.com/project-emco/core/emco-base/-/blob/main/src/orchestrator/pkg/infra/db

package db

import (
	"context"
	base "errors"
	"log"
	"net"
	"reflect"
	"strconv"
	"sync"
	"sync/atomic"
	"time"

	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/mongo"
	"go.mongodb.org/mongo-driver/v2/mongo/options"
	"go.mongodb.org/mongo-driver/v2/mongo/writeconcern"

	"github.com/go-core-stack/core/errors"
	"github.com/go-core-stack/core/utils"
)

type mongoCollection struct {
	StoreCollection
	parent  *mongoStore // handler for the parent mongo DB object
	colName string      // name of the collection this collection object is working with
	col     *mongo.Collection
	keyType reflect.Type
}

// isTransientMongoError reports whether err represents a transient or
// infrastructure-level failure rather than a definitive answer from the
// server. These are failures where the operation could not be completed -
// the server was unreachable, server selection timed out, or the request
// deadline elapsed. They must NOT be conflated with a NotFound. For a write
// the outcome is unknown: it may or may not have been applied, so it is safe
// to retry only if applying it twice is harmless (see errors.Unavailable).
//
// Note: context.Canceled is deliberately NOT treated as transient. A
// cancelled context is caller-initiated (client disconnect, graceful
// shutdown) and is not a "datastore unreachable" condition -
// retrying a cancelled context is pointless. Only context.DeadlineExceeded,
// which reflects an operation that exceeded its own deadline (a genuine
// timeout against the datastore), is classified as transient here.
func isTransientMongoError(err error) bool {
	if err == nil {
		return false
	}
	// deadline exceeded surfaces on client timeouts and server-selection
	// timeouts and is a genuine transient failure.
	if base.Is(err, context.DeadlineExceeded) {
		return true
	}
	// caller-initiated cancellation is never transient, even when the driver
	// surfaces it wrapped as a network error because the connection was torn
	// down. This exclusion must sit ahead of the network/timeout branches
	// below, otherwise a wrapped context.Canceled is reclassified as transient
	// by mongo.IsNetworkError / the net.Error check and the doc comment's
	// guarantee no longer holds. Retrying a cancelled context is pointless.
	if base.Is(err, context.Canceled) {
		return false
	}
	// driver-level classification for network errors and timeouts (covers
	// server-selection timeout and connection failures).
	if mongo.IsNetworkError(err) || mongo.IsTimeout(err) {
		return true
	}
	// bare network errors that may not carry a driver error label.
	var netErr net.Error
	return base.As(err, &netErr)
}

// interprets mongo db error and returns library parsable error codes
func interpretMongoError(err error) error {
	if err == nil {
		return nil
	}
	if mongo.IsDuplicateKeyError(err) {
		return errors.WrapErr(errors.AlreadyExists, err)
	}
	if base.Is(err, mongo.ErrNoDocuments) {
		return errors.WrapErr(errors.NotFound, err)
	}
	// Transient/infrastructure failures (unreachable server, server-selection
	// timeout, deadline exceeded, network error) are classified as Unavailable
	// so callers can distinguish them from a genuinely absent document. This is
	// checked before falling through to the raw error so the class is not lost.
	if isTransientMongoError(err) {
		return errors.WrapErr(errors.Unavailable, err)
	}
	return err
}

// Set KeyType for the collection, this is not mandatory
// while the key type will be used by the interface implementer
// mainly for Watch Callback for providing decoded key, if not
// set watch will be working with the default decoders of
// interface implementer
// only pointer key type is supported as of now
// returns error if the key type is not a pointer
func (c *mongoCollection) SetKeyType(keyType reflect.Type) error {
	if keyType.Kind() != reflect.Ptr {
		// return error, as only pointer key type is supported
		return errors.Wrap(errors.InvalidArgument, "key type is not a pointer")
	}
	c.keyType = keyType
	return nil
}

// inserts one entry with given key and data to the collection
// returns errors if entry already exists or if there is a connection
// error with the database server
func (c *mongoCollection) InsertOne(ctx context.Context, key any, data any) error {
	if data == nil {
		return errors.Wrap(errors.InvalidArgument, "db Insert error: No data to store")
	}
	if key == nil {
		return errors.Wrap(errors.InvalidArgument, "db Insert error: No Key specified to store")
	}

	// convert data to bson document for transacting with mongo db library
	marshaledData, err := bson.Marshal(data)
	if err != nil {
		// return if any error occured
		return err
	}

	bd := bson.D{}
	err = bson.Unmarshal(marshaledData, &bd)
	if err != nil {
		// return if any error occured
		return err
	}

	// key is already nil checked
	// set the primary key to specified key.
	//
	// TODO(prabhjot) check if we want to allow nil key at some point
	// Typically mongodb allows inserts with key not specified
	// where it auto allocates the key to random id
	primKey := bson.E{
		Key:   "_id", // set primary key
		Value: key,
	}
	bd = append(bd, primKey)

	_, err = c.col.InsertOne(ctx, bd)
	if err != nil {
		// identify and differentiate Already Exist error here.
		return interpretMongoError(err)
	}
	return nil
}

// inserts or updates one entry with given key and data to the collection
// acts based on the flag passed for upsert
// returns errors if entry not found while upsert flag is false or if
// there is a connection error with the database server
func (c *mongoCollection) UpdateOne(ctx context.Context, key any, data any, upsert bool) error {
	if data == nil {
		return errors.Wrap(errors.InvalidArgument, "db Insert error: No data to store")
	}
	if key == nil {
		return errors.Wrap(errors.InvalidArgument, "db Insert error: No Key specified to store")
	}

	opts := options.UpdateOne().SetUpsert(upsert)
	resp, err := c.col.UpdateOne(
		ctx,
		bson.M{"_id": key},
		bson.D{
			{Key: "$set", Value: data},
		},
		opts)

	if err != nil {
		return interpretMongoError(err)
	}

	// check there should be at least one entry in matched count
	// or upserted count to not return an error here
	if resp.MatchedCount == 0 && resp.UpsertedCount == 0 {
		return errors.Wrap(errors.NotFound, "No Document found")
	}

	return nil
}

// UpdateOneWithSpec applies a conditional update to the one document with
// the given key, never inserting, and reports whether a document matched the
// key and spec.Match.
func (c *mongoCollection) UpdateOneWithSpec(ctx context.Context, key any, spec UpdateSpec) (bool, error) {
	if key == nil {
		return false, errors.Wrap(errors.InvalidArgument, "db UpdateOneWithSpec error: No Key specified")
	}

	set, err := encodeSpecDocument(spec.Set)
	if err != nil {
		return false, errors.WrapErrf(errors.InvalidArgument, err, "db UpdateOneWithSpec error: encoding Set")
	}
	inc, err := encodeSpecDocument(spec.Inc)
	if err != nil {
		return false, errors.WrapErrf(errors.InvalidArgument, err, "db UpdateOneWithSpec error: encoding Inc")
	}
	match, err := encodeSpecDocument(spec.Match)
	if err != nil {
		return false, errors.WrapErrf(errors.InvalidArgument, err, "db UpdateOneWithSpec error: encoding Match")
	}

	update := bson.D{}
	if set != nil {
		update = append(update, bson.E{Key: "$set", Value: set})
	}
	if inc != nil {
		update = append(update, bson.E{Key: "$inc", Value: inc})
	}
	if len(spec.Unset) > 0 {
		unset := bson.D{}
		for _, path := range spec.Unset {
			unset = append(unset, bson.E{Key: path, Value: ""})
		}
		update = append(update, bson.E{Key: "$unset", Value: unset})
	}
	if len(update) == 0 {
		return false, errors.Wrap(errors.InvalidArgument, "db UpdateOneWithSpec error: nothing to write")
	}

	conditional := match != nil
	var filter any = bson.D{{Key: "_id", Value: key}}
	if conditional {
		filter = bson.D{{Key: "$and", Value: bson.A{filter, match}}}
	}

	resp, err := c.col.UpdateOne(ctx, filter, update, options.UpdateOne().SetUpsert(false))
	if err != nil {
		return false, interpretUpdateSpecError(err)
	}
	if resp.MatchedCount == 0 {
		if !conditional {
			return false, errors.Wrap(errors.NotFound, "No Document found")
		}
		// the row is absent, or does not hold the conditions: the same
		// answer to a caller that asked "apply this only if"
		return false, nil
	}
	return true, nil
}

// Server write-error codes that mean the update does not fit the stored
// document, rather than that the server or the network failed.
const (
	mongoCodePathNotViable              = 28
	mongoCodeTypeMismatch               = 14
	mongoCodeConflictingUpdateOperators = 40
)

// interpretUpdateSpecError classifies an error from UpdateOneWithSpec. It
// adds two classes to interpretMongoError, for this method only:
//   - write errors meaning the request does not fit the stored data
//     (TypeMismatch, ConflictingUpdateOperators, PathNotViable) become
//     InvalidArgument;
//   - a write-concern error alone becomes Unavailable: the write may have
//     been applied without the requested acknowledgement, an unknown outcome.
//
// A duplicate key wins over both, and any write error wins over a
// write-concern error, because a write error means nothing was modified.
func interpretUpdateSpecError(err error) error {
	var we mongo.WriteException
	if base.As(err, &we) {
		if mongo.IsDuplicateKeyError(err) {
			return errors.WrapErr(errors.AlreadyExists, err)
		}
		for _, e := range we.WriteErrors {
			switch e.Code {
			case mongoCodeTypeMismatch, mongoCodeConflictingUpdateOperators, mongoCodePathNotViable:
				return errors.WrapErr(errors.InvalidArgument, err)
			}
		}
		if len(we.WriteErrors) == 0 && we.WriteConcernError != nil {
			return errors.WrapErr(errors.Unavailable, err)
		}
	}
	return interpretMongoError(err)
}

// encodeSpecDocument encodes one part of an UpdateSpec once, exactly as
// given, and returns nil when it carries nothing: nil, a nil map, slice or
// pointer, an empty map or slice, or anything that encodes to a document with
// no elements. The encoded bytes are what is sent, so what was judged empty or
// not is what the server receives.
func encodeSpecDocument(v any) (bson.Raw, error) {
	if v == nil {
		return nil, nil
	}
	rv := reflect.ValueOf(v)
	for rv.Kind() == reflect.Pointer {
		if rv.IsNil() {
			return nil, nil
		}
		rv = rv.Elem()
	}
	var doc []byte
	if raw, ok := rv.Interface().(bson.Raw); ok {
		doc = raw
	} else {
		var err error
		if doc, err = bson.Marshal(v); err != nil {
			if (rv.Kind() == reflect.Map || rv.Kind() == reflect.Slice) && rv.Len() == 0 {
				return nil, nil // an empty list is no document, and nothing to send
			}
			return nil, err
		}
	}
	elems, err := bson.Raw(doc).Elements()
	if err != nil {
		return nil, err
	}
	if len(elems) == 0 {
		return nil, nil
	}
	return doc, nil
}

// Find one entry from the store collection for the given key, where the data
// value is returned based on the object type passed to it
func (c *mongoCollection) FindOne(ctx context.Context, key any, data any) error {
	resp := c.col.FindOne(ctx, bson.M{"_id": key})
	// decode the value returned by the mongodb client into the data
	// object passed by the caller
	if err := resp.Decode(data); err != nil {
		// TODO(prabhjot) might have to identify not found error
		return interpretMongoError(err)
	}
	return nil
}

// Find multiple entries from the store collection for the given filter, where the data
// value is returned as a list based on the object type passed to it
func (c *mongoCollection) FindMany(ctx context.Context, filter any, data any, opts ...any) error {
	if filter == nil {
		filter = bson.D{}
	}
	var findOpts []options.Lister[options.FindOptions]
	for _, opt := range opts {
		val, ok := opt.(options.Lister[options.FindOptions])
		if !ok {
			return errors.Wrapf(errors.InvalidArgument, "Invalid option type %T passed to FindMany", opt)
		}
		findOpts = append(findOpts, val)
	}
	cursor, err := c.col.Find(ctx, filter, findOpts...)
	if err != nil {
		return interpretMongoError(err)
	}
	if err = cursor.All(ctx, data); err != nil {
		return interpretMongoError(err)
	}
	return nil
}

// Return count of entries matching the provided filter
func (c *mongoCollection) Count(ctx context.Context, filter any) (int64, error) {
	if filter == nil {
		filter = bson.D{}
	}
	count, err := c.col.CountDocuments(ctx, filter)
	if err != nil {
		return 0, interpretMongoError(err)
	}
	return count, nil
}

// remove one entry from the collection matching the given key
func (c *mongoCollection) DeleteOne(ctx context.Context, key any) error {
	resp, err := c.col.DeleteOne(ctx, bson.M{"_id": key})
	if err != nil {
		// TODO(prabhjot) we may need to identify and differentiate
		// Not found error here
		return interpretMongoError(err)
	}
	if resp.DeletedCount == 0 {
		return errors.Wrap(errors.NotFound, "No Document found")
	}

	return nil
}

// Delete Many entries matching the delete criteria
// returns number of entries deleted and if there is any error processing the request
func (c *mongoCollection) DeleteMany(ctx context.Context, filter any) (int64, error) {
	resp, err := c.col.DeleteMany(ctx, filter)
	if err != nil {
		return 0, interpretMongoError(err)
	}
	if resp.DeletedCount == 0 {
		return 0, errors.Wrap(errors.NotFound, "No matching entries found to delete")
	}
	return resp.DeletedCount, nil
}

// watch allows getting notified whenever a change happens to a document
// in the collection
// allow provisiong for a filter to be passed on, where the callback
// function to receive only conditional notifications of the events
// listener is interested about
func (c *mongoCollection) Watch(ctx context.Context, filter any, cb WatchCallbackfn, opts ...WatchOption) error {
	var cfg watchConfig
	for _, o := range opts {
		o(&cfg)
	}
	if filter == nil {
		// if passed filter is nil, initialize it to empty pipeline object
		filter = mongo.Pipeline{}
	}
	switch v := filter.(type) {
	case mongo.Pipeline:
		// we are ok to proceed further
		break
	default:
		return errors.Wrapf(errors.InvalidArgument, "Invalid watch filter pipeline type specified, %v", v)
	}
	// the stream runs under a context that also ends when the client
	// is closed, so closing the client ends the watch
	streamCtx, release, err := c.parent.client.streamContext(ctx)
	if err != nil {
		return err
	}

	// take a snapshot of keyType for processing watch, here rather than
	// in the loop, so a later SetKeyType on this collection does not race
	// the loop's read
	keyType := c.keyType

	// each open, the first and every reopen after a failover, starts from
	// the resume token the loop passes, or from now without one
	open := func(ctx context.Context, token bson.Raw) (changeStream, error) {
		opts := options.ChangeStream().SetMaxAwaitTime(c.parent.client.maxAwaitTime)
		if token != nil {
			opts.SetResumeAfter(token)
		}
		return c.openTracked(ctx, filter, opts)
	}

	// the first open is made here, so an error opening the stream is
	// returned to the caller
	first, err := open(streamCtx, nil)
	if err != nil {
		release()
		return err
	}

	loop := newWatchLoop(open, func(stream changeStream) (string, error) {
		return handleWatchEvent(stream, keyType, cb)
	})
	loop.first = first
	loop.onResync = cfg.onResync
	loop.onTerminal = onWatchTerminal(c.parent.db.Name(), c.colName, cfg.onFailed)
	loop.stableAfter = stableAfterFor(c.parent.client.maxAwaitTime + streamReadGrace)

	// run the loop on stream in a separate go routine
	// allowing the watch starter to resume control and work with
	// managing Watch stream by virtue of passed context
	go func() {
		defer release()
		c.runWatchLoop(ctx, streamCtx, loop)
	}()

	return nil
}

// handleWatchEvent decodes one change of a watched collection and passes
// its operation type and document key to cb. Changes without a document
// key (drop, rename, invalidate) are not passed on. An error means the
// change could not be decoded, the watch loop then skips it.
func handleWatchEvent(stream changeStream, keyType reflect.Type, cb WatchCallbackfn) (string, error) {
	var data bson.M
	if err := stream.Decode(&data); err != nil {
		return "", errors.Wrapf(errors.InvalidArgument, "decoding change: %s", err)
	}

	op, ok := data["operationType"].(string)
	if !ok {
		return "", errors.Wrap(errors.InvalidArgument, "change without operation type")
	}

	if _, ok := data["documentKey"]; !ok {
		switch op {
		case "invalidate", "drop", "rename", "dropDatabase":
			return op, nil
		}
	}

	var dk bson.M
	mdk, err := bson.Marshal(data["documentKey"])
	if err != nil {
		return op, errors.Wrapf(errors.InvalidArgument, "marshalling document key: %s", err)
	}

	err = bson.Unmarshal(mdk, &dk)
	if err != nil {
		return op, errors.Wrapf(errors.InvalidArgument, "unmarshalling document key: %s", err)
	}

	bKey, ok := dk["_id"].(bson.D)
	if !ok {
		return op, errors.Wrap(errors.InvalidArgument, "document key without a document _id")
	}

	// key that will be shared with callback function
	var key any
	if keyType != nil {
		key = reflect.New(keyType.Elem()).Interface()
	} else {
		key = bson.M{}
	}

	marshaledData, err := bson.Marshal(bKey)
	if err != nil {
		return op, errors.Wrapf(errors.InvalidArgument, "marshalling key: %s", err)
	}

	err = bson.Unmarshal(marshaledData, key)
	if err != nil {
		return op, errors.Wrapf(errors.InvalidArgument, "unmarshalling key: %s", err)
	}
	cb(op, key)
	return op, nil
}

// trackedStream is a change stream open through the client, adapted to the
// watch loop: it reads through its openStream record and kills its cursor
// when closed, so each stream the loop reopens is tracked on its own
type trackedStream struct {
	*mongo.ChangeStream
	client  *mongoClient
	tracked *openStream
}

func (s *trackedStream) Next(ctx context.Context) bool {
	return s.tracked.next(ctx, s.ChangeStream)
}

func (s *trackedStream) Close(ctx context.Context) error {
	err := s.ChangeStream.Close(ctx)
	s.client.endStream(s.tracked)
	return err
}

// openTracked opens a change stream on the collection and tracks it, so a
// client closed at once still finds the stream's cursor
func (c *mongoCollection) openTracked(ctx context.Context, pipeline any, opts *options.ChangeStreamOptionsBuilder) (changeStream, error) {
	stream, err := c.col.Watch(ctx, pipeline, opts)
	if err != nil {
		return nil, c.parent.client.streamOpenError(err)
	}
	tracked := c.parent.client.trackStream(c.parent.db, c.colName, stream)
	return &trackedStream{ChangeStream: stream, client: c.parent.client, tracked: tracked}, nil
}

// onWatchTerminal returns the hook a watch on db.col runs when it becomes
// terminal: fn when the caller registered one with WithOnWatchFailed, and
// otherwise a panic naming the collection, as a watch that stopped did
// before resuming was added. With no hook nothing would act on a watch
// that will not recover by itself, and its consumer would go on with
// events missing; a crash and restart is the safer default.
func onWatchTerminal(db, col string, fn func(h StreamHealth)) func(h StreamHealth) {
	if fn != nil {
		return fn
	}
	return func(h StreamHealth) {
		log.Panicf("change stream on %s.%s will not recover by itself (state %s, gaps %d): %v; "+
			"register db.WithOnWatchFailed to handle this without a panic, "+
			"and db.WithResync so a loss of continuity reloads instead",
			db, col, h.State, h.Gaps, h.LastErr)
	}
}

// runWatchLoop runs loop until the stream stops. A stream that ends with
// an error that resuming cannot fix runs the watch's terminal hook (see
// onWatchTerminal); when that hook returns, the stream is logged and stays
// in Watches as failed, so Watches and WatchesReady report it, until the caller's
// context ends or the client is closed. A stream stopped by the caller's
// context or by closing the client leaves Watches at once.
func (c *mongoCollection) runWatchLoop(ctx, streamCtx context.Context, loop *watchLoop) {
	unregister := registerWatch(c.parent.db.Name(), c.colName, loop)
	defer unregister()
	err := loop.run(streamCtx)
	if err != nil && !streamEndExpected(ctx, c.parent.client.done) {
		log.Printf("change stream on %s.%s failed and stopped: %s", c.parent.db.Name(), c.colName, err)
		<-streamCtx.Done()
	}
}

// Aggregate runs a MongoDB aggregation pipeline against the collection and
// decodes all result documents into the provided result pointer (must be a
// pointer to a slice). Cursor lifecycle is managed internally.
func (c *mongoCollection) Aggregate(ctx context.Context, pipeline any, result any, opts ...any) error {
	if pipeline == nil {
		return errors.Wrap(errors.InvalidArgument, "aggregate pipeline must not be nil")
	}
	switch pipeline.(type) {
	case mongo.Pipeline:
		// valid pipeline type
	default:
		return errors.Wrapf(errors.InvalidArgument, "invalid aggregate pipeline type specified, %T", pipeline)
	}
	var aggOpts []options.Lister[options.AggregateOptions]
	for _, opt := range opts {
		val, ok := opt.(options.Lister[options.AggregateOptions])
		if !ok {
			return errors.Wrapf(errors.InvalidArgument, "Invalid option type %T passed to Aggregate", opt)
		}
		aggOpts = append(aggOpts, val)
	}
	cursor, err := c.col.Aggregate(ctx, pipeline, aggOpts...)
	if err != nil {
		return interpretMongoError(err)
	}
	defer func() { _ = cursor.Close(ctx) }()
	if err := cursor.All(ctx, result); err != nil {
		return interpretMongoError(err)
	}
	return nil
}

// EnsureIndexes creates the specified indexes on the collection if they
// don't already exist. This operation is idempotent.
func (c *mongoCollection) EnsureIndexes(ctx context.Context, indexes []IndexDefinition) error {
	if len(indexes) == 0 {
		return nil
	}

	models := make([]mongo.IndexModel, 0, len(indexes))
	for _, idx := range indexes {
		if len(idx.Fields) == 0 {
			return errors.Wrap(errors.InvalidArgument, "index definition must have at least one field")
		}
		keys := bson.D{}
		for _, f := range idx.Fields {
			if f.Field == "" {
				return errors.Wrap(errors.InvalidArgument, "index field name must not be empty")
			}
			if f.IndexType != IndexAscending && f.IndexType != IndexDescending {
				return errors.Wrapf(errors.InvalidArgument, "invalid index type %d for field %q", f.IndexType, f.Field)
			}
			keys = append(keys, bson.E{Key: f.Field, Value: int(f.IndexType)})
		}
		model := mongo.IndexModel{Keys: keys}
		opts := options.Index().SetUnique(idx.Unique).SetSparse(idx.Sparse)
		if idx.TTL > 0 {
			opts.SetExpireAfterSeconds(int32(idx.TTL.Seconds()))
		}
		if idx.Name != "" {
			opts.SetName(idx.Name)
		}
		model.Options = opts
		models = append(models, model)
	}

	_, err := c.col.Indexes().CreateMany(ctx, models)
	if err != nil {
		return interpretMongoError(err)
	}
	return nil
}

// Lifetime returns a context that ends when the client this collection
// was obtained from is closed, before the client disconnects. It
// implements ClientLifetime.
func (c *mongoCollection) Lifetime() context.Context {
	return c.parent.client.done
}

// startEventLogger starts the event logger for the collection and trigger logger for events
func (c *mongoCollection) startEventLogger(ctx context.Context, eventType reflect.Type, timestamp *bson.Timestamp, opts ...WatchOption) error {
	var cfg watchConfig
	for _, o := range opts {
		o(&cfg)
	}
	// TODO(prabhjot) if we may need to enable pre and post images for change streams
	// to get the full document before and after the change, probably not needed
	// as of now, as the continuity or sequence of the events will anyway provide
	// the complete context of the change to the object
	/*
		func() {
			// Enable pre-images on the collection
			cmd := bson.D{
				{Key: "collMod", Value: c.colName},
				{Key: "changeStreamPreAndPostImages", Value: bson.D{
					{Key: "enabled", Value: true},
				}},
			}

			var result bson.M
			if err := c.col.Database().RunCommand(ctx, cmd).Decode(&result); err != nil {
				log.Fatalf("Failed to enable pre-images: %v", err)
			}
		}()
	*/

	// the stream runs under a context that also ends when the client
	// is closed, so closing the client ends the event logger
	streamCtx, release, err := c.parent.client.streamContext(ctx)
	if err != nil {
		return err
	}

	// the first open starts at the caller's timestamp, if any; every reopen
	// after a failover resumes after the last event's token, or starts from
	// now without one
	opened := false
	open := func(ctx context.Context, token bson.Raw) (changeStream, error) {
		opts := options.ChangeStream().SetMaxAwaitTime(c.parent.client.maxAwaitTime)
		opts.SetFullDocumentBeforeChange(options.WhenAvailable)
		opts.SetFullDocument(options.WhenAvailable)
		if token != nil {
			opts.SetResumeAfter(token)
		} else if timestamp != nil && !opened {
			opts.SetStartAtOperationTime(timestamp)
		}
		stream, err := c.openTracked(ctx, mongo.Pipeline{}, opts)
		if err == nil {
			opened = true
		}
		return stream, err
	}

	first, err := open(streamCtx, nil)
	if err != nil {
		release()
		return err
	}

	loop := newWatchLoop(open, func(stream changeStream) (string, error) {
		event := reflect.New(eventType)
		if err := stream.Decode(event.Interface()); err != nil {
			return "", errors.Wrapf(errors.InvalidArgument, "decoding event: %s", err)
		}
		method := event.MethodByName("LogEvent")
		if !method.IsValid() {
			log.Println("Invalid Log Events method, skipping event logging")
		} else {
			method.Call([]reflect.Value{})
		}
		// the operation type is only needed to see an invalidate
		var op struct {
			OperationType string `bson:"operationType"`
		}
		_ = stream.Decode(&op)
		return op.OperationType, nil
	})
	loop.first = first
	loop.onResync = cfg.onResync
	loop.onTerminal = onWatchTerminal(c.parent.db.Name(), c.colName, cfg.onFailed)
	loop.stableAfter = stableAfterFor(c.parent.client.maxAwaitTime + streamReadGrace)

	// run the loop on stream in a separate go routine
	// allowing the watch starter to resume control and work with
	// managing Watch stream by virtue of passed context
	go func() {
		defer release()
		c.runWatchLoop(ctx, streamCtx, loop)
	}()

	return nil
}

type mongoStore struct {
	Store
	client *mongoClient // client this store was obtained from
	db     *mongo.Database
}

func (s *mongoStore) GetCollection(name string) StoreCollection {
	handle := s.db.Collection(name)
	c := &mongoCollection{
		parent:  s,
		colName: name,
		col:     handle,
	}

	return c
}

func (s *mongoStore) Name() string {
	return s.db.Name()
}

type mongoClient struct {
	StoreClient
	client *mongo.Client

	// done ends when the client is closed; every change stream started
	// through this client runs under a context that ends with it
	done context.Context
	// stop ends done; it is called before the driver client is
	// disconnected, so the stream loops end as closed rather than
	// failing on a disconnected client
	stop context.CancelFunc

	// maxAwaitTime is how long the server holds a change stream's read
	// open while nothing has changed, for every stream started through
	// this client
	maxAwaitTime time.Duration

	// streamsMu guards streams, the change streams open through this
	// client, so closing it can end their cursors on the server
	streamsMu sync.Mutex
	streams   map[*openStream]struct{}
}

// streamEndExpected reports whether a change stream loop that has ended
// should end quietly: the context passed by the caller was cancelled, or
// the client is closing (done has ended). Once the client is closing, any
// end is quiet, including a failure that races the close. Any other end,
// including the caller's context passing its deadline, is unexpected.
func streamEndExpected(ctx, done context.Context) bool {
	return errors.Is(ctx.Err(), context.Canceled) || done.Err() != nil
}

// streamContext returns the context a change stream started for the
// caller's ctx runs under. It ends when ctx ends or when the client is
// closed, whichever comes first. release must be called once the stream
// is no longer used, so nothing is kept per stream after it ends. It
// returns a FailedPrecondition error if the client is already closed.
func (c *mongoClient) streamContext(ctx context.Context) (context.Context, func(), error) {
	if c.done.Err() != nil {
		return nil, nil, errors.Wrap(errors.FailedPrecondition, "client is closed")
	}
	streamCtx, cancel := context.WithCancel(ctx)
	stopAfter := context.AfterFunc(c.done, cancel)
	release := func() {
		stopAfter()
		cancel()
	}
	return streamCtx, release, nil
}

// openStream is a change stream open through a client, and the cursor
// that serves it on the server.
//
// A stream ended by cancelling its context while the server holds its
// read is given up by the driver without telling the server. The server
// does not time out an idle cursor that runs under a session, as a change
// stream's does, unless enableTimeoutOfInactiveSessionCursors is set: it
// keeps the cursor until that session expires, by default 30 minutes after
// it was last used, which a client that keeps using that pooled session
// postpones. So a watch that ends, and a client that closes, kill the
// cursor themselves.
//
// The cursor is the one the stream's last read used. When the driver
// resumes a stream, it moves to a new cursor, which is known as soon as
// the resume returns; a stream ended during the resume leaves the new
// cursor on the server. The kill is sent to the primary, selected again,
// where every stream started through this package reads unless Uri sets
// another read preference; it misses a cursor on another server, as when
// the primary changed since the stream's last read, or when Uri lists
// several mongos routers.
type openStream struct {
	db   *mongo.Database
	coll string
	// id is the cursor of the stream's last read
	id atomic.Int64
	// readTimeout bounds one read of the stream. The server answers a read
	// within the max await time, so a read that takes longer is stuck on a
	// connection to a server that stopped answering, as in a network
	// partition, which no driver timeout ends by default
	readTimeout time.Duration
}

// seen records the stream's cursor; it is called by the goroutine opening
// the stream before its loop starts, and then only by the loop.
func (s *openStream) seen(stream *mongo.ChangeStream) {
	if id := stream.ID(); id != 0 {
		s.id.Store(id)
	}
}

// next waits for the stream's next change, as stream.Next does, but one
// read at a time, recording the stream's cursor after each, so a cursor
// the driver resumed onto is known before a change arrives on it.
//
// A read that outlasts readTimeout ends the stream with
// context.DeadlineExceeded while ctx is still alive, which the watch loop
// takes as transient and reopens from the last resume token.
func (s *openStream) next(ctx context.Context, stream *mongo.ChangeStream) bool {
	for {
		rctx, cancel := ctx, context.CancelFunc(func() {})
		if s.readTimeout > 0 {
			rctx, cancel = context.WithTimeout(ctx, s.readTimeout)
		}
		ok := stream.TryNext(rctx)
		cancel()
		if ok {
			s.seen(stream)
			return true
		}
		if stream.Err() != nil || stream.ID() == 0 {
			return false
		}
		s.seen(stream)
	}
}

// trackStream records a stream opened on coll in db. A stream whose open
// returns while the client is being closed may be recorded after the
// client has killed the others; its cursor is then left on the server.
func (c *mongoClient) trackStream(db *mongo.Database, coll string, stream *mongo.ChangeStream) *openStream {
	s := &openStream{db: db, coll: coll, readTimeout: c.maxAwaitTime + streamReadGrace}
	s.seen(stream)
	c.streamsMu.Lock()
	defer c.streamsMu.Unlock()
	if c.streams == nil {
		c.streams = map[*openStream]struct{}{}
	}
	c.streams[s] = struct{}{}
	return s
}

// endStream kills the cursor of a stream that has ended, and then forgets
// it, so a client closed while the kill is in progress still kills it.
func (c *mongoClient) endStream(s *openStream) {
	killCursor(context.Background(), s)
	c.streamsMu.Lock()
	delete(c.streams, s)
	c.streamsMu.Unlock()
}

// killStreams kills the cursor of every stream still open, together and
// within ctx, without waiting for their loops, which may be in a callback.
func (c *mongoClient) killStreams(ctx context.Context) {
	c.streamsMu.Lock()
	var wg sync.WaitGroup
	for s := range c.streams {
		wg.Add(1)
		go func() {
			defer wg.Done()
			killCursor(ctx, s)
		}()
	}
	c.streamsMu.Unlock()
	wg.Wait()
}

// killCursorTimeout bounds how long ending a stream waits for the server
// to kill its cursor.
const killCursorTimeout = 5 * time.Second

// streamReadGrace is how much longer than the max await time a read of a
// change stream may take before the stream is taken as stuck
const streamReadGrace = 5 * time.Second

// killCursor ends the stream's cursor on the server. Killing a cursor that
// is already gone does nothing, and a failure is ignored: the server then
// keeps the cursor, as before (see openStream).
func killCursor(ctx context.Context, s *openStream) {
	id := s.id.Load()
	if id == 0 {
		return
	}
	ctx, cancel := context.WithTimeout(ctx, killCursorTimeout)
	defer cancel()
	_ = s.db.RunCommand(ctx, bson.D{
		{Key: "killCursors", Value: s.coll},
		{Key: "cursors", Value: bson.A{id}},
	}).Err()
}

// streamOpenError returns the error for a change stream that failed to
// open. If the client was closed while the stream was opening, the
// failure is reported as the client being closed, as it is for a stream
// opened after the client was closed.
func (c *mongoClient) streamOpenError(err error) error {
	if c.done.Err() != nil {
		return errors.Wrapf(errors.FailedPrecondition, "client is closed: %s", err)
	}
	return err
}

// defaultMaxAwaitTime is how long the server holds an idle change stream's
// read open before answering empty, unless MongoConfig sets otherwise. A
// change is delivered as soon as it is made, whatever this is; it only sets
// how often an idle stream asks again. Without it the server's own default
// of 1 second applies, and every open stream polls the primary once a
// second.
const defaultMaxAwaitTime = 10 * time.Second

// defaults for how fast the driver notices a lost primary, applied by
// NewMongoClient unless the URI sets them (connectTimeoutMS,
// heartbeatFrequencyMS). The driver's own defaults, 30 s and 10 s, slow
// the resume of every change stream after a failover.
const (
	defaultConnectTimeout    = 5 * time.Second
	defaultHeartbeatInterval = 2 * time.Second
)

// applyClientDefaults sets the failover-detection defaults on options the
// URI was applied to, leaving any value the URI set as it is
func applyClientDefaults(opts *options.ClientOptions) {
	if opts.ConnectTimeout == nil {
		opts.SetConnectTimeout(defaultConnectTimeout)
	}
	if opts.HeartbeatInterval == nil {
		opts.SetHeartbeatInterval(defaultHeartbeatInterval)
	}
}

type MongoConfig struct {
	Host     string
	Port     string
	Uri      string
	Username string
	Password string

	// MaxAwaitTime is how long the server holds a change stream's read open
	// while nothing has changed, for every stream started through the
	// client; zero or less means defaultMaxAwaitTime.
	//
	// An operation timeout on the client (timeoutMS in Uri) must be longer
	// than this, or NewMongoClient returns InvalidArgument: the driver
	// refuses to read a stream whose wait is not shorter than the timeout.
	// The timeout applies to each read, so it does not end a stream that
	// stays idle for longer. A stream whose context has a deadline ends up
	// to this long before the deadline rather than at it.
	//
	// A stream ended while the server holds its read keeps that
	// connection out of the pool until the server answers, up to this
	// long, so ending many streams at once can leave the client's other
	// operations waiting for a connection.
	MaxAwaitTime time.Duration
}

func (c *MongoConfig) validate() error {
	if c.Uri != "" {
		if c.Host != "" || c.Port != "" {
			return errors.Wrap(errors.InvalidArgument, "cannot provide host and port if uri is configured")
		}
	} else {
		if c.Host == "" {
			c.Host = "localhost"
		}
		if c.Port == "" || c.Port == "0" {
			c.Port = "27017"
		} else {
			if _, err := strconv.Atoi(c.Port); err != nil {
				return errors.Wrap(errors.InvalidArgument, "invalid database port")
			}
		}
	}
	return nil
}

func NewMongoClient(conf *MongoConfig) (StoreClient, error) {
	if err := conf.validate(); err != nil {
		return nil, err
	}
	// TODO(prabhjot) better to enventually switch to just uri
	// instead of allowing host port configuration
	var uri string
	if conf.Uri != "" {
		uri = conf.Uri
	} else {
		uri = "mongodb://" + net.JoinHostPort(conf.Host, conf.Port)
	}
	clientOptions := options.Client()
	clientOptions.ApplyURI(uri)
	// faster failover detection, unless the operator's URI says otherwise
	applyClientDefaults(clientOptions)

	maxAwaitTime := conf.MaxAwaitTime
	if maxAwaitTime <= 0 {
		maxAwaitTime = defaultMaxAwaitTime
	}
	// the driver refuses to read a change stream whose wait is not shorter
	// than the client's operation timeout, which would end every stream
	// started through this client as soon as it is read
	if t := clientOptions.Timeout; t != nil && *t > 0 && *t <= maxAwaitTime {
		return nil, errors.Wrapf(errors.InvalidArgument, "operation timeout %s must be longer than the change stream max await time %s", *t, maxAwaitTime)
	}
	clientOptions.SetAuth(options.Credential{
		AuthMechanism: "SCRAM-SHA-256",
		AuthSource:    "admin", //getSourceIdentifier(),
		Username:      conf.Username,
		Password:      conf.Password,
	})

	// by default ensure majority write concern and journal to be true
	// for HA to function appropriately
	//
	// while sync package might require a better consistency than just
	// majority, so we need to carefully evaluate right configuration
	// for the same
	wc := writeconcern.Majority()
	wc.Journal = utils.Pointer(true)
	clientOptions.SetWriteConcern(wc)

	client, err := mongo.Connect(clientOptions)
	if err != nil {
		return nil, err
	}

	// make the MongoStore struct hear and then call schema stuff here
	done, stop := context.WithCancel(context.Background())
	mClient := &mongoClient{
		client:       client,
		done:         done,
		stop:         stop,
		maxAwaitTime: maxAwaitTime,
	}
	return mClient, nil
}

// Gets Mongodb Data Store for given database name
// typically while working with mongodb it requires to work on a collection
// which is scoped inside a database construct of mongodb
func (c *mongoClient) GetDataStore(dbName string) Store {
	store := c.client.Database(dbName)

	// make the MongoStore struct hear and then call schema stuff here
	mongoStore := &mongoStore{
		client: c,
		db:     store,
	}

	// TODO(prabhjot) we will look forward to enabling references as part of a separate effort
	//go mongoStore.ReadRefSchema(ctx)

	return mongoStore
}

// gets Mongo DB collection for given collection name
// inside a database specified with db name
func (c *mongoClient) GetCollection(dbName, col string) StoreCollection {
	s := c.GetDataStore(dbName)
	return s.GetCollection(col)
}

func (c *mongoClient) HealthCheck(ctx context.Context) error {
	return c.client.Ping(ctx, nil)
}

// defaultCloseTimeout bounds how long the zero-argument Close waits for the
// MongoDB driver to drain in-use connections before force-closing them. It
// exists so the io.Closer path cannot hang shutdown indefinitely when no
// caller-supplied deadline is available.
const defaultCloseTimeout = 15 * time.Second

// Disconnect closes the underlying MongoDB driver client, releasing its
// connection pool. The caller-supplied context bounds how long Disconnect
// waits for in-use connections to be returned, so a stuck or leaked
// operation cannot hang shutdown indefinitely. Callers that want to own the
// shutdown deadline should prefer this over Close.
//
// Before disconnecting, it cancels every change stream started through this
// client (Watch and the event logger), so their loops end quietly instead
// of failing on a disconnected client, and kills their cursors on the
// server, within ctx. It also ends the context returned by Lifetime on its
// collections, under which a table's reconciler runs. It does not wait for
// a callback in progress; that callback's calls on this client then fail.
// A Watch started after Disconnect returns a FailedPrecondition error.
//
// Disconnect and Close may be called more than once. Only the first call
// disconnects; later calls return nil, without waiting for a first call
// still in progress.
func (c *mongoClient) Disconnect(ctx context.Context) error {
	// end the change streams first, so they observe a closed client
	// rather than a failed read, and end their cursors on the server
	// while it can still be reached
	c.stop()
	c.killStreams(ctx)
	err := c.client.Disconnect(ctx)
	if errors.Is(err, mongo.ErrClientDisconnected) {
		// already disconnected by an earlier call
		return nil
	}
	return err
}

// Close implements io.Closer by disconnecting the underlying MongoDB driver
// client using a default bounded timeout (defaultCloseTimeout). It lets a
// consumer close the client through the standard io.Closer contract; callers
// that need to control the shutdown deadline should use Disconnect(ctx).
// Like Disconnect, it first ends the change streams started through this
// client, and calling it more than once is safe.
func (c *mongoClient) Close() error {
	ctx, cancel := context.WithTimeout(context.Background(), defaultCloseTimeout)
	defer cancel()
	return c.Disconnect(ctx)
}
