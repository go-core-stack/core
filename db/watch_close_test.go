// Copyright © 2025-2026 Prabhjot Singh Sethi, All Rights reserved
// Author: Prabhjot Singh Sethi <prabhjot.sethi@gmail.com>

package db

import (
	"bytes"
	"context"
	"io"
	"reflect"
	"runtime"
	"strings"
	"testing"
	"time"

	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/mongo"

	"github.com/go-core-stack/core/errors"
)

func newWatchTestClient(t *testing.T) StoreClient {
	t.Helper()
	client, err := NewMongoClient(&MongoConfig{
		Host:     "localhost",
		Port:     "27017",
		Username: "root",
		Password: "password",
	})
	if err != nil {
		t.Fatalf("failed to connect to mongo DB Error: %s", err)
	}
	if err := client.HealthCheck(context.Background()); err != nil {
		t.Fatalf("failed to perform Health check with DB Error: %s", err)
	}
	return client
}

// streamLoops returns the ids of the goroutines currently running a change
// stream loop of this package, recognised by their function in the stack.
// A test takes it before starting its own loops and waits on the loops not
// in it, so a loop of an earlier test that ends meanwhile does not count:
// goroutine ids are not reused.
func streamLoops() map[string]struct{} {
	buf := make([]byte, 1<<20)
	for {
		n := runtime.Stack(buf, true)
		if n < len(buf) {
			buf = buf[:n]
			break
		}
		buf = make([]byte, 2*len(buf))
	}
	return streamLoopsIn(buf)
}

// streamLoopsIn returns the ids of the stream loop goroutines in a dump of
// every goroutine's stack, as runtime.Stack writes it
func streamLoopsIn(dump []byte) map[string]struct{} {
	ids := map[string]struct{}{}
	for _, g := range bytes.Split(dump, []byte("\n\n")) {
		s := string(g)
		if !strings.Contains(s, "db.(*mongoCollection).Watch.func") &&
			!strings.Contains(s, "db.(*mongoCollection).startEventLogger.func") {
			continue
		}
		if id, ok := goroutineID(g); ok {
			ids[id] = struct{}{}
		}
	}
	return ids
}

// goroutineID returns the id in the header line of one goroutine's stack,
// "goroutine <id> [<state>...]:", as runtime.Stack writes it
func goroutineID(stack []byte) (string, bool) {
	fields := strings.Fields(strings.TrimSpace(string(stack)))
	if len(fields) >= 3 && fields[0] == "goroutine" && strings.HasPrefix(fields[2], "[") {
		return fields[1], true
	}
	return "", false
}

// newStreamLoops counts the stream loops in now that are not in before
func newStreamLoops(before, now map[string]struct{}) int {
	count := 0
	for id := range now {
		if _, ok := before[id]; !ok {
			count++
		}
	}
	return count
}

// waitStreamLoops waits until exactly want stream loops are running that
// were not running when before was taken.
func waitStreamLoops(t *testing.T, before map[string]struct{}, want int) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for {
		got := newStreamLoops(before, streamLoops())
		if got == want {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("expected %d change stream loops started by this test, found %d", want, got)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

func Test_StreamEndExpected(t *testing.T) {
	live := context.Background()

	canceled, cancel := context.WithCancel(context.Background())
	cancel()

	expired, cancelExpired := context.WithDeadline(context.Background(), time.Now().Add(-time.Second))
	defer cancelExpired()

	closed, stop := context.WithCancel(context.Background())
	stop()

	cases := []struct {
		name   string
		ctx    context.Context
		done   context.Context
		expect bool
	}{
		{"caller and client live", live, live, false},
		{"caller cancelled", canceled, live, true},
		{"caller deadline passed", expired, live, false},
		{"client closed", live, closed, true},
		{"caller deadline passed and client closed", expired, closed, true},
		{"caller cancelled and client closed", canceled, closed, true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := streamEndExpected(tc.ctx, tc.done); got != tc.expect {
				t.Errorf("streamEndExpected = %v, expected %v", got, tc.expect)
			}
		})
	}
}

type watchCloseEvent struct {
	Name string
}

func (e *watchCloseEvent) LogEvent() {}

// Closing the client ends its watches and event loggers quietly: a panic
// in a loop goroutine would end this test binary.
func Test_CloseEndsWatches(t *testing.T) {
	before := streamLoops()

	client := newWatchTestClient(t)
	col := client.GetCollection("test", "watch-close")
	if err := col.SetKeyType(reflect.TypeOf(&MyKey{})); err != nil {
		t.Fatalf("failed to set key type: %s", err)
	}

	// watches whose own contexts never end, as a table's do
	if err := col.Watch(context.Background(), nil, func(string, any) {}); err != nil {
		t.Fatalf("failed to start watch: %s", err)
	}
	if err := col.Watch(context.Background(), nil, func(string, any) {}); err != nil {
		t.Fatalf("failed to start second watch: %s", err)
	}
	if err := col.startEventLogger(context.Background(), reflect.TypeOf(watchCloseEvent{}), nil); err != nil {
		t.Fatalf("failed to start event logger: %s", err)
	}
	waitStreamLoops(t, before, 3)

	if err := client.(io.Closer).Close(); err != nil {
		t.Fatalf("close failed: %s", err)
	}

	// the loops end, and none of them panics
	waitStreamLoops(t, before, 0)
	// give a late panic the chance to surface before the test passes
	time.Sleep(500 * time.Millisecond)
}

func Test_WatchAfterClose(t *testing.T) {
	before := streamLoops()

	client := newWatchTestClient(t)
	col := client.GetCollection("test", "watch-close")
	if err := client.(io.Closer).Close(); err != nil {
		t.Fatalf("close failed: %s", err)
	}

	err := col.Watch(context.Background(), nil, func(string, any) {})
	if !errors.IsFailedPrecondition(err) {
		t.Errorf("expected FailedPrecondition from Watch after Close, got %v", err)
	}
	err = col.startEventLogger(context.Background(), reflect.TypeOf(watchCloseEvent{}), nil)
	if !errors.IsFailedPrecondition(err) {
		t.Errorf("expected FailedPrecondition from event logger after Close, got %v", err)
	}
	waitStreamLoops(t, before, 0)
}

func Test_CloseTwice(t *testing.T) {
	client := newWatchTestClient(t)
	closer := client.(io.Closer)
	if err := closer.Close(); err != nil {
		t.Fatalf("first close failed: %s", err)
	}
	if err := closer.Close(); err != nil {
		t.Errorf("second close returned %s, expected nil", err)
	}
	disconnector := client.(interface{ Disconnect(context.Context) error })
	if err := disconnector.Disconnect(context.Background()); err != nil {
		t.Errorf("disconnect after close returned %s, expected nil", err)
	}
}

// A stream that ends with an error resuming cannot fix, while the client
// is open, runs the watch's WithOnWatchFailed hook instead of panicking:
// the watch stops and stays in Watches as failed, so WatchesReady reports
// it until the client is closed.
func Test_UnexpectedStreamEndReportsFailed(t *testing.T) {
	client := newWatchTestClient(t)
	t.Cleanup(func() { _ = client.(io.Closer).Close() })
	col := client.GetCollection("test", "watch-fatal")
	if err := col.SetKeyType(reflect.TypeOf(&MyKey{})); err != nil {
		t.Fatalf("failed to set key type: %s", err)
	}
	// a pipeline that removes _id leaves events without a resume token,
	// which the server refuses with ChangeStreamFatalError
	coll := col.(*mongoCollection).col
	row := bson.D{{Key: "_id", Value: bson.D{{Key: "name", Value: "projected"}}}}
	if _, err := coll.DeleteOne(context.Background(), row); err != nil {
		t.Fatalf("failed to clear: %s", err)
	}
	t.Cleanup(func() { _, _ = coll.DeleteOne(context.Background(), row) })
	pipeline := mongo.Pipeline{bson.D{{Key: "$project", Value: bson.D{{Key: "_id", Value: 0}}}}}
	onFailed := make(chan StreamHealth, 1)
	if err := col.Watch(context.Background(), pipeline, func(string, any) {},
		WithOnWatchFailed(func(h StreamHealth) { onFailed <- h })); err != nil {
		t.Fatalf("failed to start watch: %s", err)
	}
	if _, err := coll.InsertOne(context.Background(), row); err != nil {
		t.Fatalf("failed to insert: %s", err)
	}
	failed := func() *WatchStatus {
		for _, w := range Watches() {
			if w.Database == "test" && w.Collection == "watch-fatal" && w.State == StreamFailed {
				return &w
			}
		}
		return nil
	}
	deadline := time.Now().Add(10 * time.Second)
	for failed() == nil {
		if time.Now().After(deadline) {
			t.Fatalf("watch not reported failed; watches: %+v", Watches())
		}
		time.Sleep(50 * time.Millisecond)
	}
	if w := failed(); w.LastErr == nil {
		t.Errorf("failed watch carries no error: %+v", w)
	}
	if err := WatchesReady(); err == nil || !strings.Contains(err.Error(), "test.watch-fatal failed") {
		t.Errorf("WatchesReady = %v, want test.watch-fatal reported failed", err)
	}
	select {
	case h := <-onFailed:
		if !h.Terminal || h.State != StreamFailed {
			t.Errorf("hook got %+v, want failed and terminal", h)
		}
	case <-time.After(5 * time.Second):
		t.Errorf("WithOnWatchFailed hook did not run")
	}
}

// A watch whose context passes its deadline ends quietly, as one that is
// canceled does, rather than ending the process.
func Test_DeadlineEndsWatchQuietly(t *testing.T) {
	before := streamLoops()
	client := newWatchTestClient(t)
	t.Cleanup(func() { _ = client.(io.Closer).Close() })
	col := client.GetCollection("test", "watch-deadline")
	if err := col.SetKeyType(reflect.TypeOf(&MyKey{})); err != nil {
		t.Fatalf("failed to set key type: %s", err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	if err := col.Watch(ctx, nil, func(string, any) {}); err != nil {
		t.Fatalf("failed to start watch: %s", err)
	}
	// See the test's own loop first, so the wait for 0 below cannot pass on
	// a loop that never started.
	waitStreamLoops(t, before, 1)
	waitStreamLoops(t, before, 0)
}

// A change whose key cannot be decoded is skipped and treated as a loss of
// continuity: the resync hook runs, and the watch goes on delivering the
// changes after it.
func Test_UndecodableKeyIsSkipped(t *testing.T) {
	client := newWatchTestClient(t)
	t.Cleanup(func() { _ = client.(io.Closer).Close() })
	col := client.GetCollection("test", "watch-undecodable")
	if err := col.SetKeyType(reflect.TypeOf(&MyKey{})); err != nil {
		t.Fatalf("failed to set key type: %s", err)
	}
	coll := col.(*mongoCollection).col
	badKey := bson.D{{Key: "_id", Value: "not-a-document"}}
	goodKey := bson.D{{Key: "_id", Value: bson.D{{Key: "name", Value: "after-bad"}}}}
	for _, k := range []bson.D{badKey, goodKey} {
		if _, err := coll.DeleteOne(context.Background(), k); err != nil {
			t.Fatalf("failed to clear: %s", err)
		}
	}
	got := make(chan string, 4)
	resynced := make(chan struct{}, 4)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	if err := col.Watch(ctx, nil, func(op string, key any) {
		got <- key.(*MyKey).Name
	}, WithResync(func(ctx context.Context) error {
		resynced <- struct{}{}
		return nil
	})); err != nil {
		t.Fatalf("failed to start watch: %s", err)
	}
	if _, err := coll.InsertOne(context.Background(), badKey); err != nil {
		t.Fatalf("failed to insert: %s", err)
	}
	select {
	case <-resynced:
	case <-time.After(10 * time.Second):
		t.Fatalf("the resync hook did not run after the undecodable change")
	}
	// the stream was reopened from now before the hook ran, so a change
	// made after it is delivered
	if _, err := coll.InsertOne(context.Background(), goodKey); err != nil {
		t.Fatalf("failed to insert: %s", err)
	}
	select {
	case name := <-got:
		if name != "after-bad" {
			t.Fatalf("got key %q, want after-bad", name)
		}
	case <-time.After(10 * time.Second):
		t.Fatalf("no change delivered after the undecodable one")
	}
}

// With no resync registered, a skipped change is a gap the watch cannot
// make up for, so it is terminal; here the registered hook replaces the
// default panic.
func Test_UndecodableKeyWithoutResyncIsTerminal(t *testing.T) {
	client := newWatchTestClient(t)
	t.Cleanup(func() { _ = client.(io.Closer).Close() })
	col := client.GetCollection("test", "watch-undecodable-gap")
	if err := col.SetKeyType(reflect.TypeOf(&MyKey{})); err != nil {
		t.Fatalf("failed to set key type: %s", err)
	}
	coll := col.(*mongoCollection).col
	badKey := bson.D{{Key: "_id", Value: "not-a-document"}}
	if _, err := coll.DeleteOne(context.Background(), badKey); err != nil {
		t.Fatalf("failed to clear: %s", err)
	}
	failed := make(chan StreamHealth, 1)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	if err := col.Watch(ctx, nil, func(string, any) {}, WithOnWatchFailed(func(h StreamHealth) {
		failed <- h
	})); err != nil {
		t.Fatalf("failed to start watch: %s", err)
	}
	if _, err := coll.InsertOne(context.Background(), badKey); err != nil {
		t.Fatalf("failed to insert: %s", err)
	}
	select {
	case h := <-failed:
		if !h.Terminal || h.Skipped != 1 || h.Gaps != 1 {
			t.Errorf("health = %+v, want terminal, 1 skipped, 1 gap", h)
		}
	case <-time.After(10 * time.Second):
		t.Fatalf("the terminal hook did not run after the undecodable change")
	}
}
