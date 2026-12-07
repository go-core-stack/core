// Copyright © 2025-2026 Prabhjot Singh Sethi, All Rights reserved
// Author: Prabhjot Singh Sethi <prabhjot.sethi@gmail.com>

package db

import (
	"context"
	base "errors"
	"strings"
	"testing"
	"time"

	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/mongo"
)

// fakeEvent is one event of a fake stream; bad marks one that fails to decode
type fakeEvent struct {
	op    string
	token string
	bad   bool
}

// fakeStream replays events, then ends with err
type fakeStream struct {
	events []fakeEvent
	err    error
	pos    int
	token  bson.Raw
	closed bool
	// onEnd runs when the stream runs out of events, before Next returns
	onEnd func()
}

func tok(s string) bson.Raw {
	if s == "" {
		return nil
	}
	b, _ := bson.Marshal(bson.M{"_data": s})
	return b
}

func tokStr(t bson.Raw) string {
	if t == nil {
		return ""
	}
	return t.Lookup("_data").StringValue()
}

func (s *fakeStream) Next(ctx context.Context) bool {
	if s.pos >= len(s.events) {
		if s.onEnd != nil {
			s.onEnd()
		}
		return false
	}
	s.token = tok(s.events[s.pos].token)
	s.pos++
	return true
}

func (s *fakeStream) Decode(val any) error {
	if s.events[s.pos-1].bad {
		return base.New("decode failed")
	}
	*(val.(*string)) = s.events[s.pos-1].op
	return nil
}

func (s *fakeStream) ResumeToken() bson.Raw           { return s.token }
func (s *fakeStream) Err() error                      { return s.err }
func (s *fakeStream) ID() int64                       { return 1 }
func (s *fakeStream) Close(ctx context.Context) error { s.closed = true; return nil }

// openResult is what the fake opener returns on one call
type openResult struct {
	stream *fakeStream
	err    error
}

type loopHarness struct {
	t       *testing.T
	results []openResult
	tokens  []string // token passed to each open
	ops     []string
	clock   time.Time
	sleeps  []time.Duration
	resyncs int
	loop    *watchLoop
}

func newHarness(t *testing.T, results ...openResult) *loopHarness {
	h := &loopHarness{t: t, results: results, clock: time.Unix(1000, 0)}
	open := func(ctx context.Context, token bson.Raw) (changeStream, error) {
		h.tokens = append(h.tokens, tokStr(token))
		if len(h.results) == 0 {
			t.Fatalf("unexpected open #%d", len(h.tokens))
		}
		r := h.results[0]
		h.results = h.results[1:]
		if r.err != nil {
			return nil, r.err
		}
		return r.stream, nil
	}
	handle := func(s changeStream) (string, error) {
		var op string
		if err := s.Decode(&op); err != nil {
			return "", err
		}
		h.ops = append(h.ops, op)
		return op, nil
	}
	h.loop = newWatchLoop(open, handle)
	h.loop.now = func() time.Time { return h.clock }
	// sleeping advances the fake clock
	h.loop.sleep = func(ctx context.Context, d time.Duration) bool {
		h.sleeps = append(h.sleeps, d)
		h.clock = h.clock.Add(d)
		return ctx.Err() == nil
	}
	// no jitter: wait the full bound
	h.loop.jitter = func(n int64) int64 { return n - 1 }
	h.loop.onResync = func(ctx context.Context, _ StreamHealth) error { h.resyncs++; return nil }
	return h
}

var (
	errNotPrimary = mongo.CommandError{Code: 10107, Message: "not primary"}
	errHistory    = mongo.CommandError{Code: codeChangeStreamHistoryLost, Message: "history lost"}
	errAuth       = mongo.CommandError{Code: codeUnauthorized, Message: "unauthorized"}
	errUnknown    = mongo.CommandError{Code: 99999, Message: "unknown"}
)

func eqStrings(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

func TestWatchLoopResumesFromLastToken(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	last := &fakeStream{events: []fakeEvent{{op: "update", token: "t3"}}}
	last.onEnd = cancel
	h := newHarness(t,
		openResult{stream: &fakeStream{
			events: []fakeEvent{{op: "insert", token: "t1"}, {op: "update", token: "t2"}},
			err:    errNotPrimary,
		}},
		openResult{err: errNotPrimary},
		openResult{stream: last},
	)
	if err := h.loop.run(ctx); err != nil {
		t.Fatalf("run returned %v", err)
	}
	if want := []string{"", "t2", "t2"}; !eqStrings(h.tokens, want) {
		t.Errorf("open tokens = %v, want %v", h.tokens, want)
	}
	if want := []string{"insert", "update", "update"}; !eqStrings(h.ops, want) {
		t.Errorf("ops = %v, want %v", h.ops, want)
	}
	if h.resyncs != 0 {
		t.Errorf("resyncs = %d, want 0", h.resyncs)
	}
	hl := h.loop.Health()
	if hl.State != StreamStopped || hl.Resumes != 1 {
		t.Errorf("health = %+v, want stopped with 1 resume", hl)
	}
	// backoff doubles per failed attempt: 0.5 s then 1 s
	if want := []time.Duration{500 * time.Millisecond, time.Second}; len(h.sleeps) != 2 || h.sleeps[0] != want[0] || h.sleeps[1] != want[1] {
		t.Errorf("sleeps = %v, want %v", h.sleeps, want)
	}
	if !last.closed {
		t.Errorf("stream not closed")
	}
}

func TestWatchLoopBackoffCapAndReset(t *testing.T) {
	w := newWatchLoop(nil, nil)
	w.jitter = func(n int64) int64 { return n - 1 }
	cases := map[int]time.Duration{
		0:  500 * time.Millisecond,
		1:  time.Second,
		5:  16 * time.Second,
		6:  30 * time.Second,
		40: 30 * time.Second,
	}
	for n, want := range cases {
		if got := w.backoff(n); got != want {
			t.Errorf("backoff(%d) = %v, want %v", n, got, want)
		}
	}
	w.jitter = func(n int64) int64 { return 0 }
	if got := w.backoff(3); got != 0 {
		t.Errorf("full jitter lower bound = %v, want 0", got)
	}
}

func TestWatchLoopHistoryLostResyncs(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	after := &fakeStream{events: []fakeEvent{{op: "insert", token: "n1"}}}
	after.onEnd = cancel
	h := newHarness(t,
		openResult{stream: &fakeStream{events: []fakeEvent{{op: "insert", token: "t1"}}, err: errHistory}},
		openResult{stream: after},
	)
	if err := h.loop.run(ctx); err != nil {
		t.Fatalf("run returned %v", err)
	}
	// the reopen after history lost starts from now, without the token
	if want := []string{"", ""}; !eqStrings(h.tokens, want) {
		t.Errorf("open tokens = %v, want %v", h.tokens, want)
	}
	if h.resyncs != 1 || h.loop.Health().Resyncs != 1 {
		t.Errorf("resyncs = %d (health %d), want 1", h.resyncs, h.loop.Health().Resyncs)
	}
}

// A resync hook that fails has reloaded nothing: the loop closes the
// stream, stays resyncing (not live) through the backoff, reopens from now
// and runs the hook again, and goes live only once the hook succeeded
func TestWatchLoopFailedResyncReopensAndRetries(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	failedOpen := &fakeStream{events: []fakeEvent{{op: "insert", token: "x1"}}}
	after := &fakeStream{events: []fakeEvent{{op: "insert", token: "n1"}}}
	h := newHarness(t,
		openResult{stream: &fakeStream{events: []fakeEvent{{op: "insert", token: "t1"}}, err: errHistory}},
		openResult{stream: failedOpen},
		openResult{stream: after},
	)
	readErr := base.New("read failed")
	calls := 0
	h.loop.onResync = func(ctx context.Context, _ StreamHealth) error {
		calls++
		if calls == 1 {
			return readErr
		}
		return nil
	}
	var seen []StreamState
	h.loop.sleep = func(c context.Context, d time.Duration) bool {
		seen = append(seen, h.loop.Health().State)
		return true
	}
	after.onEnd = func() {
		seen = append(seen, h.loop.Health().State)
		cancel()
	}
	if err := h.loop.run(ctx); err != nil {
		t.Fatalf("run returned %v", err)
	}
	// both reopens start from now: the events of the open whose resync
	// failed were never delivered
	if want := []string{"", "", ""}; !eqStrings(h.tokens, want) {
		t.Errorf("open tokens = %v, want %v", h.tokens, want)
	}
	if calls != 2 || h.loop.Health().Resyncs != 1 {
		t.Errorf("hook calls = %d, health resyncs = %d, want 2 and 1", calls, h.loop.Health().Resyncs)
	}
	if !failedOpen.closed || failedOpen.pos != 0 {
		t.Errorf("stream of the failed resync: closed %v, events read %d, want closed and none read", failedOpen.closed, failedOpen.pos)
	}
	if want := []string{"insert", "insert"}; !eqStrings(h.ops, want) {
		t.Errorf("ops = %v, want %v", h.ops, want)
	}
	want := []StreamState{StreamResyncing, StreamResyncing, StreamLive}
	if len(seen) != len(want) {
		t.Fatalf("states = %v, want %v", seen, want)
	}
	for i := range want {
		if seen[i] != want[i] {
			t.Errorf("states = %v, want %v", seen, want)
			break
		}
	}
	if h.loop.Health().Terminal {
		t.Errorf("a failed resync must not be terminal")
	}
}

// The resync hook receives the stream's health as of the loss: LastEvent
// is when the last event before the gap was delivered, and a hook that
// failed gets the same snapshot when it runs again, though time moved on
func TestWatchLoopResyncReceivesHealthAtLoss(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	after := &fakeStream{events: []fakeEvent{{op: "insert", token: "n1"}}}
	h := newHarness(t,
		openResult{stream: &fakeStream{events: []fakeEvent{{op: "insert", token: "t1"}}, err: errHistory}},
		openResult{stream: &fakeStream{}},
		openResult{stream: after},
	)
	delivered := h.clock
	var got []StreamHealth
	h.loop.onResync = func(ctx context.Context, lost StreamHealth) error {
		got = append(got, lost)
		if len(got) == 1 {
			return base.New("read failed")
		}
		return nil
	}
	after.onEnd = cancel
	if err := h.loop.run(ctx); err != nil {
		t.Fatalf("run returned %v", err)
	}
	if len(got) != 2 {
		t.Fatalf("hook calls = %d, want 2", len(got))
	}
	if !h.clock.After(delivered) {
		t.Fatalf("clock did not move between the loss and the hook runs")
	}
	for i, lost := range got {
		if !lost.LastEvent.Equal(delivered) {
			t.Errorf("call %d: lost.LastEvent = %v, want the last delivered event at %v", i+1, lost.LastEvent, delivered)
		}
		if lost.Resyncs != 0 {
			t.Errorf("call %d: lost.Resyncs = %d, want 0 (the snapshot is from before any resync)", i+1, lost.Resyncs)
		}
		var ce mongo.CommandError
		if !base.As(lost.LastErr, &ce) || ce.Code != codeChangeStreamHistoryLost {
			t.Errorf("call %d: lost.LastErr = %v, want the history-lost error that lost continuity", i+1, lost.LastErr)
		}
		if lost.State != StreamResyncing {
			t.Errorf("call %d: lost.State = %v, want %v", i+1, lost.State, StreamResyncing)
		}
	}
	if h.loop.Health().LastEvent.Equal(delivered) {
		t.Errorf("live LastEvent was not advanced by the event after the resync")
	}
}

// A loss before any event was delivered gives the hook a zero LastEvent
func TestWatchLoopResyncHealthWithoutEvents(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	after := &fakeStream{events: []fakeEvent{{op: "insert", token: "n1"}}}
	h := newHarness(t,
		openResult{stream: &fakeStream{err: errHistory}},
		openResult{stream: after},
	)
	var lost *StreamHealth
	h.loop.onResync = func(ctx context.Context, l StreamHealth) error { lost = &l; return nil }
	after.onEnd = cancel
	if err := h.loop.run(ctx); err != nil {
		t.Fatalf("run returned %v", err)
	}
	if lost == nil || !lost.LastEvent.IsZero() {
		t.Fatalf("lost = %+v, want a call with a zero LastEvent", lost)
	}
}

// A resync hook that keeps failing past the resume budget reports the
// stream failed, keeps retrying and never makes it terminal
func TestWatchLoopResyncFailingPastBudgetFailsAndRetries(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	results := []openResult{{stream: &fakeStream{err: errHistory}}}
	for i := 0; i < 12; i++ {
		results = append(results, openResult{stream: &fakeStream{}})
	}
	h := newHarness(t, results...)
	h.loop.resumeBudget = time.Minute
	var seen []StreamState
	sleep := h.loop.sleep
	h.loop.sleep = func(c context.Context, d time.Duration) bool {
		seen = append(seen, h.loop.Health().State)
		return sleep(c, d)
	}
	calls := 0
	h.loop.onResync = func(ctx context.Context, _ StreamHealth) error {
		calls++
		if calls == 12 {
			cancel()
		}
		return base.New("read failed")
	}
	if err := h.loop.run(ctx); err != nil {
		t.Fatalf("run returned %v", err)
	}
	hl := h.loop.Health()
	if hl.Terminal || hl.Resyncs != 0 {
		t.Errorf("terminal %v, resyncs %d, want not terminal and 0", hl.Terminal, hl.Resyncs)
	}
	if !base.Is(hl.LastErr, errResyncFailed) {
		t.Errorf("LastErr = %v, want a resync failure", hl.LastErr)
	}
	if len(seen) < 2 || seen[0] != StreamResyncing || seen[len(seen)-1] != StreamFailed {
		t.Errorf("states = %v, want resyncing first and failed once past the budget", seen)
	}
}

func TestWatchLoopInvalidateResyncs(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	after := &fakeStream{}
	after.onEnd = cancel
	h := newHarness(t,
		// server closes the cursor after invalidate, without an error
		openResult{stream: &fakeStream{events: []fakeEvent{{op: "drop", token: "t1"}, {op: "invalidate", token: "t2"}}}},
		openResult{stream: after},
	)
	if err := h.loop.run(ctx); err != nil {
		t.Fatalf("run returned %v", err)
	}
	if want := []string{"", ""}; !eqStrings(h.tokens, want) {
		t.Errorf("open tokens = %v, want %v (no resume after invalidate)", h.tokens, want)
	}
	if h.resyncs != 1 {
		t.Errorf("resyncs = %d, want 1", h.resyncs)
	}
}

func TestWatchLoopCursorClosedWithoutErrorResumes(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	after := &fakeStream{}
	after.onEnd = cancel
	h := newHarness(t,
		openResult{stream: &fakeStream{events: []fakeEvent{{op: "insert", token: "t1"}}}},
		openResult{stream: after},
	)
	if err := h.loop.run(ctx); err != nil {
		t.Fatalf("run returned %v", err)
	}
	if want := []string{"", "t1"}; !eqStrings(h.tokens, want) {
		t.Errorf("open tokens = %v, want %v", h.tokens, want)
	}
	if h.resyncs != 0 {
		t.Errorf("resyncs = %d, want 0", h.resyncs)
	}
}

func TestWatchLoopBudgetExhaustedKeepsTokenAndFails(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	results := []openResult{
		{stream: &fakeStream{events: []fakeEvent{{op: "insert", token: "t1"}}, err: errNotPrimary}},
	}
	// waits of 0.5, 1, 2, 4, 8 and 16 s, then 30 s capped: the 5 min budget
	// runs out once 31.5+30*n > 300, at n = 9, so the end of open #16 is
	// the first past the budget
	for i := 0; i < 16; i++ {
		results = append(results, openResult{err: errNotPrimary})
	}
	// reopened past the budget, the stream stays failed until it delivers
	after := &fakeStream{events: []fakeEvent{{op: "insert", token: "t2"}}}
	results = append(results, openResult{stream: after})
	h := newHarness(t, results...)
	h.loop.resumeBudget = 5 * time.Minute
	var states []StreamState
	h.loop.sleep = func(c context.Context, d time.Duration) bool {
		states = append(states, h.loop.Health().State)
		h.sleeps = append(h.sleeps, d)
		h.clock = h.clock.Add(d)
		return true
	}
	after.onEnd = func() {
		states = append(states, h.loop.Health().State)
		cancel()
	}
	if err := h.loop.run(ctx); err != nil {
		t.Fatalf("run returned %v", err)
	}
	if h.resyncs != 0 {
		t.Errorf("resyncs = %d, want 0: the token was never rejected", h.resyncs)
	}
	for i, s := range h.tokens[1:] {
		if s != "t1" {
			t.Errorf("reopen #%d used token %q, want t1", i+2, s)
		}
	}
	if len(states) != 18 {
		t.Fatalf("states = %v, want 17 waits and one live after an event", states)
	}
	for i, s := range states[:17] {
		want := StreamResuming
		if i >= 15 {
			want = StreamFailed
		}
		if s != want {
			t.Errorf("state before wait #%d = %v, want %v", i+1, s, want)
		}
	}
	if states[17] != StreamLive {
		t.Errorf("state after an event on the reopened stream = %v, want live", states[17])
	}
}

// A stream on a quiet collection delivers no event between two failovers;
// the second must get a fresh budget and backoff, and without a resync hook
// it must not end the loop
func TestWatchLoopQuietStreamResumesAcrossFailoversBeyondBudget(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	second := &fakeStream{err: errNotPrimary}
	third := &fakeStream{}
	h := newHarness(t,
		openResult{stream: &fakeStream{events: []fakeEvent{{op: "insert", token: "t1"}}, err: errNotPrimary}},
		openResult{err: errNotPrimary},
		openResult{stream: second},
		openResult{err: errNotPrimary},
		openResult{stream: third},
	)
	h.loop.onResync = nil
	h.loop.resumeBudget = 5 * time.Minute
	// the reopened stream stays open, with no event, past the budget
	second.onEnd = func() { h.clock = h.clock.Add(8 * time.Minute) }
	var atEnd StreamHealth
	third.onEnd = func() {
		atEnd = h.loop.Health()
		cancel()
	}
	if err := h.loop.run(ctx); err != nil {
		t.Fatalf("run returned %v", err)
	}
	if !eqStrings(h.tokens, []string{"", "t1", "t1", "t1", "t1"}) {
		t.Errorf("tokens = %v", h.tokens)
	}
	want := []time.Duration{500 * time.Millisecond, time.Second, 500 * time.Millisecond, time.Second}
	if len(h.sleeps) != len(want) {
		t.Fatalf("sleeps = %v, want %v", h.sleeps, want)
	}
	for i := range want {
		if h.sleeps[i] != want[i] {
			t.Errorf("sleeps = %v, want %v: backoff not reset after a stable reopen", h.sleeps, want)
			break
		}
	}
	if atEnd.State != StreamLive || atEnd.Resumes != 2 {
		t.Errorf("health = %+v, want live with 2 resumes", atEnd)
	}
}

// A stream that reopens and fails at once is not recovered: backoff keeps
// growing and the budget keeps running
func TestWatchLoopFlappingStreamKeepsBackoff(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	last := &fakeStream{}
	h := newHarness(t,
		openResult{stream: &fakeStream{events: []fakeEvent{{op: "insert", token: "t1"}}, err: errNotPrimary}},
		openResult{stream: &fakeStream{err: errNotPrimary}},
		openResult{stream: &fakeStream{err: errNotPrimary}},
		openResult{stream: last},
	)
	last.onEnd = cancel
	if err := h.loop.run(ctx); err != nil {
		t.Fatalf("run returned %v", err)
	}
	want := []time.Duration{500 * time.Millisecond, time.Second, 2 * time.Second}
	if len(h.sleeps) != len(want) || h.sleeps[0] != want[0] || h.sleeps[1] != want[1] || h.sleeps[2] != want[2] {
		t.Errorf("sleeps = %v, want %v", h.sleeps, want)
	}
}

func TestWatchLoopUnknownErrorRetries(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	after := &fakeStream{}
	after.onEnd = cancel
	h := newHarness(t,
		openResult{stream: &fakeStream{events: []fakeEvent{{op: "insert", token: "t1"}}, err: errUnknown}},
		openResult{stream: after},
	)
	if err := h.loop.run(ctx); err != nil {
		t.Fatalf("run returned %v", err)
	}
	if want := []string{"", "t1"}; !eqStrings(h.tokens, want) {
		t.Errorf("open tokens = %v, want %v", h.tokens, want)
	}
}

func TestWatchLoopFatalReturnsError(t *testing.T) {
	h := newHarness(t,
		openResult{stream: &fakeStream{events: []fakeEvent{{op: "insert", token: "t1"}}, err: errAuth}},
	)
	err := h.loop.run(context.Background())
	var cmdErr mongo.CommandError
	if !base.As(err, &cmdErr) || cmdErr.Code != codeUnauthorized {
		t.Fatalf("run returned %v, want %v", err, errAuth)
	}
	if hl := h.loop.Health(); hl.State != StreamFailed || hl.LastErr == nil {
		t.Errorf("health = %+v, want failed with the auth error", hl)
	}
	if len(h.sleeps) != 0 {
		t.Errorf("slept %v before failing", h.sleeps)
	}
}

func TestWatchLoopFatalOnOpen(t *testing.T) {
	h := newHarness(t, openResult{err: mongo.CommandError{Code: codeBadPipelineStage1}})
	if err := h.loop.run(context.Background()); err == nil {
		t.Fatalf("run returned nil for a bad pipeline")
	}
}

func TestWatchLoopTokenRejectedOnResumeResyncs(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	after := &fakeStream{}
	after.onEnd = cancel
	h := newHarness(t,
		openResult{stream: &fakeStream{events: []fakeEvent{{op: "insert", token: "t1"}}, err: errNotPrimary}},
		openResult{err: mongo.CommandError{Code: codeFailedToParse}},
		openResult{stream: after},
	)
	if err := h.loop.run(ctx); err != nil {
		t.Fatalf("run returned %v", err)
	}
	if want := []string{"", "t1", ""}; !eqStrings(h.tokens, want) {
		t.Errorf("open tokens = %v, want %v", h.tokens, want)
	}
	if h.resyncs != 1 {
		t.Errorf("resyncs = %d, want 1", h.resyncs)
	}
}

// An event that cannot be decoded is skipped and treated as a loss of
// continuity: the stream is closed, reopened from now and resynced, so the
// change the consumer never saw is reloaded
func TestWatchLoopDecodeErrorSkipsEventAndResyncs(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	s := &fakeStream{events: []fakeEvent{
		{op: "insert", token: "t1"},
		{bad: true, token: "t2"},
		{op: "delete", token: "t3"},
	}}
	after := &fakeStream{events: []fakeEvent{{op: "update", token: "n1"}}}
	after.onEnd = cancel
	h := newHarness(t, openResult{stream: s}, openResult{stream: after})
	if err := h.loop.run(ctx); err != nil {
		t.Fatalf("run returned %v", err)
	}
	// the rest of the first stream is not read: the reopen from now and
	// the resync cover it
	if want := []string{"insert", "update"}; !eqStrings(h.ops, want) {
		t.Errorf("ops = %v, want %v", h.ops, want)
	}
	if want := []string{"", ""}; !eqStrings(h.tokens, want) {
		t.Errorf("open tokens = %v, want %v (reopen from now)", h.tokens, want)
	}
	if !s.closed {
		t.Errorf("stream with the skipped event was not closed")
	}
	hl := h.loop.Health()
	if hl.Skipped != 1 || h.resyncs != 1 || hl.Resyncs != 1 || hl.Gaps != 0 || hl.Terminal {
		t.Errorf("health = %+v (hook ran %d), want 1 skipped, 1 resync, no gap, not terminal", hl, h.resyncs)
	}
}

// Undecodable events in a row back off between reopens, as failures do,
// and an event delivered resets the backoff
func TestWatchLoopRepeatedDecodeErrorsBackOff(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	bad := func() *fakeStream { return &fakeStream{events: []fakeEvent{{bad: true, token: "b"}}} }
	h := newHarness(t,
		openResult{stream: bad()},
		openResult{stream: bad()},
		openResult{stream: &fakeStream{events: []fakeEvent{{op: "insert", token: "g"}, {bad: true, token: "b"}}}},
		openResult{stream: bad()},
	)
	var sleeps []time.Duration
	h.loop.sleep = func(c context.Context, d time.Duration) bool {
		sleeps = append(sleeps, d)
		if len(sleeps) == 4 {
			cancel()
			return false
		}
		return true
	}
	if err := h.loop.run(ctx); err != nil {
		t.Fatalf("run returned %v", err)
	}
	if hl := h.loop.Health(); hl.State != StreamStopped || hl.Resyncs != 3 || hl.Skipped != 4 {
		t.Errorf("health = %+v, want stopped, 3 resyncs (the last skip is cancelled before its reopen), 4 skipped", hl)
	}
	base := h.loop.backoffBase
	want := []time.Duration{base, 2 * base, base, 2 * base}
	if len(sleeps) != len(want) {
		t.Fatalf("sleeps = %v, want %v", sleeps, want)
	}
	for i := range want {
		if sleeps[i] != want[i] {
			t.Errorf("sleeps = %v, want %v", sleeps, want)
			break
		}
	}
}

// With no resync registered, a skipped event is a gap: terminal, so the
// terminal hook runs (by default, a panic)
func TestWatchLoopDecodeErrorWithoutResyncIsTerminal(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	s := &fakeStream{events: []fakeEvent{{op: "insert", token: "t1"}, {bad: true, token: "t2"}}}
	after := &fakeStream{}
	after.onEnd = cancel
	h := newHarness(t, openResult{stream: s}, openResult{stream: after})
	h.loop.onResync = nil
	var terminal []StreamHealth
	h.loop.onTerminal = func(hl StreamHealth) { terminal = append(terminal, hl) }
	if err := h.loop.run(ctx); err != nil {
		t.Fatalf("run returned %v", err)
	}
	if len(terminal) != 1 {
		t.Fatalf("terminal hook ran %d times, want 1", len(terminal))
	}
	if hl := terminal[0]; hl.Gaps != 1 || hl.Skipped != 1 || !base.Is(hl.LastErr, errEventSkipped) {
		t.Errorf("health at terminal = %+v, want 1 gap, 1 skipped, LastErr a skipped event", hl)
	}
}

func TestWatchLoopStopsWhenCancelledDuringBackoff(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	h := newHarness(t, openResult{err: errNotPrimary})
	h.loop.sleep = func(c context.Context, d time.Duration) bool {
		cancel()
		return false
	}
	if err := h.loop.run(ctx); err != nil {
		t.Fatalf("run returned %v", err)
	}
	if hl := h.loop.Health(); hl.State != StreamStopped {
		t.Errorf("state = %v, want stopped", hl.State)
	}
}

func TestWatchLoopClientClosedStops(t *testing.T) {
	h := newHarness(t, openResult{stream: &fakeStream{err: mongo.ErrClientDisconnected}})
	if err := h.loop.run(context.Background()); err != nil {
		t.Fatalf("run returned %v", err)
	}
	if hl := h.loop.Health(); hl.State != StreamStopped {
		t.Errorf("state = %v, want stopped", hl.State)
	}
}

func TestWatchLoopStateWhileResuming(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	after := &fakeStream{}
	h := newHarness(t,
		openResult{stream: &fakeStream{events: []fakeEvent{{op: "insert", token: "t1"}}, err: errNotPrimary}},
		openResult{stream: after},
	)
	var seen []StreamState
	h.loop.sleep = func(c context.Context, d time.Duration) bool {
		seen = append(seen, h.loop.Health().State)
		return true
	}
	after.onEnd = func() {
		seen = append(seen, h.loop.Health().State)
		cancel()
	}
	if err := h.loop.run(ctx); err != nil {
		t.Fatalf("run returned %v", err)
	}
	if len(seen) != 2 || seen[0] != StreamResuming || seen[1] != StreamLive {
		t.Errorf("states = %v, want [resuming live]", seen)
	}
}

// Without a resync hook a loss of continuity must not end the loop: it
// reopens from now and keeps delivering, but stays failed since the
// missed events were never reloaded
func TestWatchLoopContinuityLostWithoutResyncFails(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	after := &fakeStream{events: []fakeEvent{{op: "insert", token: "t2"}}, err: errNotPrimary}
	last := &fakeStream{}
	var (
		h     *loopHarness
		atEnd StreamHealth
	)
	last.onEnd = func() {
		atEnd = h.loop.Health()
		cancel()
	}
	h = newHarness(t,
		openResult{stream: &fakeStream{events: []fakeEvent{{op: "insert", token: "t1"}}, err: errHistory}},
		openResult{stream: after},
		openResult{stream: last},
	)
	h.loop.onResync = nil
	if err := h.loop.run(ctx); err != nil {
		t.Fatalf("run returned %v", err)
	}
	if !eqStrings(h.tokens, []string{"", "", "t2"}) {
		t.Errorf("tokens = %v, want a reopen from now, then from t2", h.tokens)
	}
	if !eqStrings(h.ops, []string{"insert", "insert"}) {
		t.Errorf("ops = %v, want delivery to go on after the loss", h.ops)
	}
	if atEnd.State != StreamFailed || atEnd.Gaps != 1 || !base.Is(atEnd.LastErr, errContinuityLost) {
		t.Errorf("health = %+v, want failed with 1 gap and errContinuityLost", atEnd)
	}
	if atEnd.Ready() {
		t.Errorf("a stream that missed events reports ready")
	}
}

// A stream that opens but fails its first read is not recovered: the
// budget keeps running across the opens, so the stream ends failed instead
// of resuming at the backoff cap forever while reporting ready
func TestWatchLoopFlappingStreamEndsFailed(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	results := []openResult{
		{stream: &fakeStream{events: []fakeEvent{{op: "insert", token: "t1"}}, err: errNotPrimary}},
	}
	// every reopen is accepted and fails at once, with no event
	for i := 0; i < 20; i++ {
		results = append(results, openResult{stream: &fakeStream{token: tok("t1"), err: errNotPrimary}})
	}
	last := &fakeStream{token: tok("t1")}
	results = append(results, openResult{stream: last})
	h := newHarness(t, results...)
	h.loop.resumeBudget = 5 * time.Minute
	h.loop.stableAfter = time.Hour
	var states []StreamState
	h.loop.sleep = func(c context.Context, d time.Duration) bool {
		states = append(states, h.loop.Health().State)
		// each wait stands for 25 s, so 13 waits outlast the 300 s budget
		h.clock = h.clock.Add(25 * time.Second)
		return true
	}
	var atEnd StreamHealth
	last.onEnd = func() {
		atEnd = h.loop.Health()
		cancel()
	}
	if err := h.loop.run(ctx); err != nil {
		t.Fatalf("run returned %v", err)
	}
	if len(states) != 21 {
		t.Fatalf("waits = %d, want 21", len(states))
	}
	for i, s := range states {
		want := StreamResuming
		if i >= 13 {
			want = StreamFailed
		}
		if s != want {
			t.Errorf("state before wait #%d = %v, want %v", i+1, s, want)
		}
	}
	if atEnd.State != StreamFailed || atEnd.Ready() {
		t.Errorf("health = %+v, want failed and not ready: an open alone is no progress", atEnd)
	}
}

// A reopened stream whose resume token moves on with no event was reading,
// so the outage is over: the next one gets a fresh budget
func TestWatchLoopTokenAdvanceResetsBudget(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	results := []openResult{
		{stream: &fakeStream{events: []fakeEvent{{op: "insert", token: "t1"}}, err: errNotPrimary}},
	}
	outage := func(from string) {
		for i := 0; i < 8; i++ {
			results = append(results, openResult{err: errNotPrimary})
		}
		s := &fakeStream{token: tok(from), err: errNotPrimary}
		results = append(results, openResult{stream: s})
	}
	outage("t1")
	// the post-batch token advances while the stream is open
	advancing := results[len(results)-1].stream
	advancing.onEnd = func() { advancing.token = tok("t2") }
	outage("t2")
	last := &fakeStream{token: tok("t2")}
	results = append(results, openResult{stream: last})
	h := newHarness(t, results...)
	h.loop.resumeBudget = 5 * time.Minute
	h.loop.stableAfter = time.Hour
	var states []StreamState
	h.loop.sleep = func(c context.Context, d time.Duration) bool {
		states = append(states, h.loop.Health().State)
		h.clock = h.clock.Add(25 * time.Second)
		return true
	}
	last.onEnd = cancel
	if err := h.loop.run(ctx); err != nil {
		t.Fatalf("run returned %v", err)
	}
	for i, s := range states {
		if s != StreamResuming {
			t.Errorf("state before wait #%d = %v, want resuming: the token advance did not reset the budget", i+1, s)
		}
	}
	if got := h.tokens[len(h.tokens)-1]; got != "t2" {
		t.Errorf("last reopen used token %q, want the advanced t2", got)
	}
}

// The stable time covers two read deadlines, so a long MaxAwaitTime cannot
// make a read that hangs until its deadline look like a stream that stayed
// open
func TestStableAfterForCoversTwoReads(t *testing.T) {
	cases := []struct{ await, want time.Duration }{
		{defaultMaxAwaitTime, defaultStableAfter},
		{10 * time.Second, 30 * time.Second},
		{25 * time.Second, 60 * time.Second},
		{60 * time.Second, 130 * time.Second},
	}
	for _, tc := range cases {
		read := tc.await + streamReadGrace
		got := stableAfterFor(read)
		if got != tc.want {
			t.Errorf("stableAfterFor(%v) = %v, want %v", read, got, tc.want)
		}
		if got <= read {
			t.Errorf("stableAfterFor(%v) = %v, not longer than one read", read, got)
		}
	}
}

// With a large MaxAwaitTime and a server that stops answering, every read
// hangs until its deadline and ends the stream. Each stream was open for a
// whole read, which is no progress, so the budget runs out and the stream
// ends failed instead of resuming and ready forever.
func TestWatchLoopHungReadsWithLongAwaitEndFailed(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	read := 60*time.Second + streamReadGrace
	var h *loopHarness
	hung := func() *fakeStream {
		s := &fakeStream{token: tok("t1"), err: context.DeadlineExceeded}
		s.onEnd = func() { h.clock = h.clock.Add(read) }
		return s
	}
	results := []openResult{
		{stream: &fakeStream{events: []fakeEvent{{op: "insert", token: "t1"}}, err: errNotPrimary}},
	}
	for i := 0; i < 8; i++ {
		results = append(results, openResult{stream: hung()})
	}
	last := &fakeStream{token: tok("t1")}
	results = append(results, openResult{stream: last})
	h = newHarness(t, results...)
	h.loop.resumeBudget = 5 * time.Minute
	h.loop.stableAfter = stableAfterFor(read)
	var states []StreamState
	h.loop.sleep = func(c context.Context, d time.Duration) bool {
		states = append(states, h.loop.Health().State)
		h.clock = h.clock.Add(25 * time.Second)
		return true
	}
	var atEnd StreamHealth
	last.onEnd = func() {
		atEnd = h.loop.Health()
		cancel()
	}
	if err := h.loop.run(ctx); err != nil {
		t.Fatalf("run returned %v", err)
	}
	if len(states) != 9 {
		t.Fatalf("waits = %d, want 9", len(states))
	}
	// each hung stream adds 65 s open and 25 s waiting, so the budget
	// started at the first wait is past 300 s by the fifth
	for i, s := range states {
		want := StreamResuming
		if i >= 4 {
			want = StreamFailed
		}
		if s != want {
			t.Errorf("state before wait #%d = %v, want %v", i+1, s, want)
		}
	}
	if atEnd.State != StreamFailed || atEnd.Ready() {
		t.Errorf("health = %+v, want failed and not ready: a read that hung until its deadline is no progress", atEnd)
	}
}

// After an outage outlasted the budget, a reopened quiet stream is reported
// live once it has stayed open for stableAfter
func TestWatchLoopStableOpenReportsLive(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	results := []openResult{
		{stream: &fakeStream{events: []fakeEvent{{op: "insert", token: "t1"}}, err: errNotPrimary}},
		{err: errNotPrimary},
	}
	quiet := &fakeStream{token: tok("t1")}
	results = append(results, openResult{stream: quiet})
	h := newHarness(t, results...)
	h.loop.resumeBudget = 100 * time.Millisecond
	h.loop.stableAfter = 20 * time.Millisecond
	var before, after StreamState
	quiet.onEnd = func() {
		before = h.loop.Health().State
		deadline := time.Now().Add(5 * time.Second)
		for h.loop.Health().State != StreamLive && time.Now().Before(deadline) {
			time.Sleep(5 * time.Millisecond)
		}
		after = h.loop.Health().State
		cancel()
	}
	if err := h.loop.run(ctx); err != nil {
		t.Fatalf("run returned %v", err)
	}
	if before != StreamFailed {
		t.Errorf("state on reopening past the budget = %v, want failed until progress", before)
	}
	if after != StreamLive {
		t.Errorf("state after staying open for stableAfter = %v, want live", after)
	}
}

func TestWatchLoopUsesFirstStream(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	first := &fakeStream{events: []fakeEvent{{op: "insert", token: "t1"}}, err: errNotPrimary}
	after := &fakeStream{}
	after.onEnd = cancel
	h := newHarness(t, openResult{stream: after})
	h.loop.first = first
	if err := h.loop.run(ctx); err != nil {
		t.Fatalf("run returned %v", err)
	}
	// only the reopen goes through open, with the first stream's token
	if want := []string{"t1"}; !eqStrings(h.tokens, want) {
		t.Errorf("open tokens = %v, want %v", h.tokens, want)
	}
}

func TestWatchesReadyReportsRegisteredLoops(t *testing.T) {
	ok := newWatchLoop(nil, nil)
	ok.setState(StreamResuming, nil)
	bad := newWatchLoop(nil, nil)
	bad.setState(StreamFailed, errContinuityLost)
	unOK := registerWatch("d", "ok", ok)
	defer unOK()
	unBad := registerWatch("d", "bad", bad)
	err := WatchesReady()
	if err == nil || !strings.Contains(err.Error(), "d.bad failed") || strings.Contains(err.Error(), "d.ok") {
		t.Errorf("WatchesReady = %v, want only d.bad reported", err)
	}
	unBad()
	if err := WatchesReady(); err != nil {
		t.Errorf("WatchesReady after unregistering = %v, want nil", err)
	}
}

// A fatal stop and a gap with no resync are terminal: the hook runs once
// and WatchesLive reports the stream, while an exhausted budget is not
func TestWatchLoopTerminalRunsHookOnce(t *testing.T) {
	h := newHarness(t,
		openResult{stream: &fakeStream{events: []fakeEvent{{op: "insert", token: "t1"}}, err: errAuth}},
	)
	var calls []StreamHealth
	h.loop.onTerminal = func(hl StreamHealth) { calls = append(calls, hl) }
	if err := h.loop.run(context.Background()); err == nil {
		t.Fatalf("run returned nil for an auth failure")
	}
	if len(calls) != 1 || !calls[0].Terminal || calls[0].State != StreamFailed {
		t.Errorf("hook calls = %+v, want one, failed and terminal", calls)
	}
}

func TestWatchLoopGapWithoutResyncIsTerminal(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	last := &fakeStream{}
	last.onEnd = cancel
	h := newHarness(t,
		openResult{stream: &fakeStream{events: []fakeEvent{{op: "insert", token: "t1"}}, err: errHistory}},
		openResult{stream: &fakeStream{events: []fakeEvent{{op: "insert", token: "t2"}}, err: errHistory}},
		openResult{stream: last},
	)
	h.loop.onResync = nil
	calls := 0
	h.loop.onTerminal = func(StreamHealth) { calls++ }
	if err := h.loop.run(ctx); err != nil {
		t.Fatalf("run returned %v", err)
	}
	if calls != 1 {
		t.Errorf("hook calls = %d, want 1 across two gaps", calls)
	}
	if hl := h.loop.Health(); !hl.Terminal || hl.Gaps != 2 {
		t.Errorf("health = %+v, want terminal with 2 gaps", hl)
	}
}

func TestWatchLoopResyncedGapIsNotTerminal(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	last := &fakeStream{}
	last.onEnd = cancel
	h := newHarness(t,
		openResult{stream: &fakeStream{events: []fakeEvent{{op: "insert", token: "t1"}}, err: errHistory}},
		openResult{stream: last},
	)
	h.loop.onTerminal = func(StreamHealth) { t.Errorf("hook ran for a resynced gap") }
	if err := h.loop.run(ctx); err != nil {
		t.Fatalf("run returned %v", err)
	}
	if h.loop.Health().Terminal {
		t.Errorf("a resynced stream is terminal")
	}
}

func TestWatchesLiveReportsOnlyTerminalLoops(t *testing.T) {
	exhausted := newWatchLoop(nil, nil)
	exhausted.setState(StreamFailed, errNotPrimary)
	dead := newWatchLoop(nil, nil)
	dead.setState(StreamFailed, errAuth)
	dead.terminal()
	unEx := registerWatch("d", "exhausted", exhausted)
	defer unEx()
	unDead := registerWatch("d", "dead", dead)
	err := WatchesLive()
	if err == nil || !strings.Contains(err.Error(), "d.dead failed") || strings.Contains(err.Error(), "d.exhausted") {
		t.Errorf("WatchesLive = %v, want only d.dead reported", err)
	}
	if err := WatchesReady(); err == nil || !strings.Contains(err.Error(), "d.exhausted") {
		t.Errorf("WatchesReady = %v, want d.exhausted reported as not ready", err)
	}
	unDead()
	if err := WatchesLive(); err != nil {
		t.Errorf("WatchesLive after unregistering = %v, want nil", err)
	}
}

// With no WithOnWatchFailed, a terminal watch panics naming its collection
// and the options that handle it without one, as a stopped watch did
// before resuming was added
func TestOnWatchTerminalDefaultPanics(t *testing.T) {
	h := newHarness(t,
		openResult{stream: &fakeStream{events: []fakeEvent{{op: "insert", token: "t1"}}, err: errAuth}},
	)
	h.loop.onTerminal = onWatchTerminal("d", "c", nil)
	defer func() {
		r := recover()
		if r == nil {
			t.Fatalf("run did not panic on a terminal watch with no hook")
		}
		msg, _ := r.(string)
		for _, want := range []string{"d.c", "WithOnWatchFailed", "WithResync"} {
			if !strings.Contains(msg, want) {
				t.Errorf("panic %q does not name %s", msg, want)
			}
		}
	}()
	_ = h.loop.run(context.Background())
}

func TestOnWatchTerminalGapWithoutResyncPanics(t *testing.T) {
	h := newHarness(t,
		openResult{stream: &fakeStream{events: []fakeEvent{{op: "insert", token: "t1"}}, err: errHistory}},
		openResult{stream: &fakeStream{}},
	)
	h.loop.onResync = nil
	h.loop.onTerminal = onWatchTerminal("d", "c", nil)
	defer func() {
		if recover() == nil {
			t.Fatalf("run did not panic on a gap with no resync and no hook")
		}
	}()
	_ = h.loop.run(context.Background())
}

func TestOnWatchTerminalUsesRegisteredHook(t *testing.T) {
	calls := 0
	fn := onWatchTerminal("d", "c", func(StreamHealth) { calls++ })
	fn(StreamHealth{Terminal: true})
	if calls != 1 {
		t.Errorf("registered hook calls = %d, want 1", calls)
	}
}
