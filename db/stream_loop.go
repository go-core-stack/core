// Copyright © 2025-2026 Prabhjot Singh Sethi, All Rights reserved
// Author: Prabhjot Singh Sethi <prabhjot.sethi@gmail.com>

package db

import (
	"bytes"
	"context"
	base "errors"
	"log"
	"math/rand/v2"
	"sync"
	"time"

	"go.mongodb.org/mongo-driver/v2/bson"
)

// StreamState is where a change stream watched by the library stands
type StreamState int

const (
	// StreamLive: events are being delivered
	StreamLive StreamState = iota
	// StreamResuming: the stream ended and is being reopened from its last
	// resume token, no event has been missed so far
	StreamResuming
	// StreamResyncing: the stream could not be resumed, events may have been
	// missed and the resync hook is running
	StreamResyncing
	// StreamFailed: the stream needs attention. Either it ended with an
	// error retrying cannot fix (the loop has stopped), or it has not
	// recovered within the resume budget (the loop keeps reopening from its
	// last resume token and returns to live once it does), or it lost
	// continuity with no resync hook registered (the loop keeps delivering
	// from where it reopened, but events were missed and nothing reloaded
	// them, so it stays failed for the life of the watch)
	StreamFailed
	// StreamStopped: the stream ended because its context ended or the
	// client was closed
	StreamStopped
)

func (s StreamState) String() string {
	switch s {
	case StreamLive:
		return "live"
	case StreamResuming:
		return "resuming"
	case StreamResyncing:
		return "resyncing"
	case StreamFailed:
		return "failed"
	case StreamStopped:
		return "stopped"
	}
	return "invalid"
}

// StreamHealth is a snapshot of a watched change stream, for reporting
// and metrics
type StreamHealth struct {
	State StreamState
	// Since is when the stream entered State
	Since time.Time
	// LastEvent is when the last event was delivered
	LastEvent time.Time
	// Resumes counts reopens from a resume token
	Resumes int
	// Resyncs counts times continuity was lost and the resync hook ran
	Resyncs int
	// Skipped counts events dropped because they could not be decoded
	Skipped int
	// Gaps counts times continuity was lost with no resync hook to make up
	// for the missed events
	Gaps int
	// LastErr is the error that last ended the stream
	LastErr error
	// Terminal is set once the stream will not recover by itself: it
	// stopped on an error resuming cannot fix (authorization, a bad
	// pipeline), or it lost continuity with no resync registered, so the
	// events it missed are never made up. A restart, or fixing the cause,
	// is needed; waiting is not enough.
	Terminal bool
}

// Ready tells whether the stream can be relied on: live, or resuming from
// its token within the resume budget, so no event has been missed
func (h StreamHealth) Ready() bool {
	return h.State == StreamLive || h.State == StreamResuming
}

// changeStream is the part of *mongo.ChangeStream the watch loop uses, so
// the loop can be tested without a server
type changeStream interface {
	Next(ctx context.Context) bool
	Decode(val any) error
	ResumeToken() bson.Raw
	Err() error
	ID() int64
	Close(ctx context.Context) error
}

// streamOpener opens a change stream, resuming after token when it is not
// nil, otherwise from now (or from where the caller asked the first open to
// start)
type streamOpener func(ctx context.Context, token bson.Raw) (changeStream, error)

// eventHandler handles one event of a stream. It returns the event's
// operationType. A non-nil error means the event could not be decoded; the
// loop skips it and treats the skip as a loss of continuity, since the
// consumer never saw that change.
type eventHandler func(stream changeStream) (string, error)

// default bounds of the watch loop, design choices to be tuned from
// failover measurements
const (
	defaultBackoffBase  = 500 * time.Millisecond
	defaultBackoffCap   = 30 * time.Second
	defaultResumeBudget = 5 * time.Minute
	// defaultStableAfter is how long a reopened stream must stay open to
	// count as recovered, which resets the backoff and the resume budget; a
	// stream on a quiet collection delivers no event to show it. An open
	// alone is no progress: a stream that opens and fails its first read
	// keeps its budget running, so it ends failed rather than resuming
	// forever.
	defaultStableAfter = 30 * time.Second
	// streamCloseTimeout bounds closing a stream that ended
	streamCloseTimeout = 5 * time.Second
)

// errContinuityLost is reported in the health of a watch loop that lost
// continuity and has no resync hook to make up for the events it may have
// missed
var errContinuityLost = base.New("change stream lost continuity and no resync is registered")

// errResyncFailed wraps the error a resync hook returned: the stream is
// closed and reopened from now with backoff, and the hook runs again, until
// it succeeds
var errResyncFailed = base.New("change stream resync failed")

// errEventSkipped is the loss of continuity an event that could not be
// decoded causes: the consumer never saw that change
var errEventSkipped = base.New("change stream event could not be decoded and was skipped")

// watchLoop keeps one change stream delivering events across failovers:
// it reopens from the last resume token with jittered backoff while the
// cluster recovers, and resyncs once events may have been missed
type watchLoop struct {
	open   streamOpener
	handle eventHandler
	// onResync runs after continuity was lost and the stream was reopened
	// from now, so the consumer can reload what it may have missed; changes
	// made while it runs are delivered after it returns. Without it, a loss
	// of continuity reopens from now too, but leaves the stream failed with
	// errContinuityLost, since nothing made up for the missed events. When it
	// returns an error, nothing was made up for either: the stream is closed,
	// stays resyncing and is reopened from now with backoff, and the hook
	// runs again. lost is the stream's health when continuity was first
	// lost, kept across failed runs, so a hook can tell where the gap
	// starts (lost.LastEvent).
	onResync func(ctx context.Context, lost StreamHealth) error
	// onTerminal runs once, when the stream first becomes Terminal
	onTerminal func(h StreamHealth)
	// first is a stream already opened by the caller, used for the first
	// iteration instead of calling open
	first changeStream

	backoffBase  time.Duration
	backoffCap   time.Duration
	resumeBudget time.Duration
	stableAfter  time.Duration

	// replaceable for tests
	now    func() time.Time
	sleep  func(ctx context.Context, d time.Duration) bool
	jitter func(n int64) int64

	mu     sync.Mutex
	health StreamHealth
	// opens counts the streams opened; a stable timer acts only for the
	// stream it was started for
	opens uint64
}

// stableAfterFor returns how long a stream must stay open to count as
// recovered when each of its reads may take up to readTimeout before it is
// taken as stuck: at least defaultStableAfter, and two read timeouts, so a
// stream whose every read hangs until its deadline never counts as progress
func stableAfterFor(readTimeout time.Duration) time.Duration {
	return max(defaultStableAfter, 2*readTimeout)
}

func newWatchLoop(open streamOpener, handle eventHandler) *watchLoop {
	return &watchLoop{
		open:         open,
		handle:       handle,
		backoffBase:  defaultBackoffBase,
		backoffCap:   defaultBackoffCap,
		resumeBudget: defaultResumeBudget,
		stableAfter:  defaultStableAfter,
		now:          time.Now,
		sleep:        sleepCtx,
		jitter:       rand.Int64N,
	}
}

func sleepCtx(ctx context.Context, d time.Duration) bool {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-t.C:
		return true
	}
}

// Health returns a snapshot of the stream
func (w *watchLoop) Health() StreamHealth {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.health
}

func (w *watchLoop) setState(s StreamState, err error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.health.State != s || w.health.Since.IsZero() {
		w.health.State = s
		w.health.Since = w.now()
	}
	if err != nil {
		w.health.LastErr = err
	}
}

// terminal marks the stream as one that will not recover by itself and
// runs the onTerminal hook the first time
func (w *watchLoop) terminal() {
	w.mu.Lock()
	first := !w.health.Terminal
	w.health.Terminal = true
	h := w.health
	w.mu.Unlock()
	if first && w.onTerminal != nil {
		w.onTerminal(h)
	}
}

func (w *watchLoop) update(fn func(h *StreamHealth)) {
	w.mu.Lock()
	defer w.mu.Unlock()
	fn(&w.health)
}

// backoff returns the wait before reopen attempt n (from 0): full jitter
// over base*2^n, capped
func (w *watchLoop) backoff(n int) time.Duration {
	d := w.backoffCap
	if n < 32 {
		if e := w.backoffBase << n; e > 0 && e < d {
			d = e
		}
	}
	return time.Duration(w.jitter(int64(d) + 1))
}

// startStable reports the stream live once it has stayed open for
// stableAfter, unless continuity was lost with no resync; the returned stop
// is called when the stream ends, after which the timer changes nothing
func (w *watchLoop) startStable(gap bool) (stop func()) {
	w.mu.Lock()
	w.opens++
	n := w.opens
	w.mu.Unlock()
	t := time.AfterFunc(w.stableAfter, func() {
		w.mu.Lock()
		defer w.mu.Unlock()
		if w.opens != n || gap || w.health.State == StreamLive {
			return
		}
		w.health.State = StreamLive
		w.health.Since = w.now()
	})
	return func() {
		t.Stop()
		w.mu.Lock()
		w.opens++
		w.mu.Unlock()
	}
}

// run delivers events until the stream stops or fails. It returns nil when
// ctx ended or the client was closed, and the error otherwise.
func (w *watchLoop) run(ctx context.Context) error {
	var (
		token      bson.Raw
		stream     changeStream
		attempt    int
		budgetFrom time.Time
		openedAt   time.Time
		resync     bool
		// lost is the health when continuity was lost, for the resync hook
		lost StreamHealth
		// gap is set once continuity was lost with no resync hook; the
		// stream then stays failed
		gap bool
		// exhausted is set once an outage outlasted the resume budget; the
		// stream stays failed until it makes progress
		exhausted bool
		// skips counts reopens for an undecodable event in a row, with no
		// event delivered between them; they back off as reopens after a
		// failure do, so a writer of undecodable documents does not drive
		// back-to-back resyncs
		skips int
	)
	// progress ends an outage: the cluster has recovered
	progress := func() {
		attempt = 0
		budgetFrom = time.Time{}
		exhausted = false
	}
	w.setState(StreamLive, nil)

	// continuityLost drops the token so the next open starts from now, and
	// asks for the resync hook to run once it is open
	continuityLost := func(err error) {
		token = nil
		progress()
		if w.onResync == nil {
			gap = true
			w.update(func(h *StreamHealth) { h.Gaps++ })
			if err == nil {
				err = errContinuityLost
			} else {
				err = base.Join(errContinuityLost, err)
			}
			w.setState(StreamFailed, err)
			w.terminal()
			return
		}
		w.setState(StreamResyncing, err)
		// a resync already pending keeps the snapshot of the first loss:
		// the gap the hook makes up for starts there. It is taken after the
		// state is set, so lost.LastErr is the error that lost continuity
		// and lost.State is StreamResyncing
		if !resync {
			lost = w.Health()
		}
		resync = true
	}
	// ended decides what to do after an open failed or a stream ended; it
	// returns false with the loop's result when the loop must end
	ended := func(end streamEnd) (bool, error) {
		// a stream that stayed open long enough had recovered, so this end
		// starts the backoff and the budget over
		if !openedAt.IsZero() && w.now().Sub(openedAt) >= w.stableAfter {
			progress()
		}
		openedAt = time.Time{}
		class := classifyStreamEnd(ctx, end)
		if class != streamStopped && class != streamClosed {
			log.Printf("change stream ended (%s), attempt %d: %v", class, attempt, end.err)
		}
		switch class {
		case streamStopped, streamClosed:
			w.setState(StreamStopped, end.err)
			return false, nil
		case streamFatal:
			w.setState(StreamFailed, end.err)
			w.terminal()
			return false, end.err
		case streamContinuityLost:
			log.Printf("change stream lost continuity: %v", end.err)
			if w.onResync == nil {
				log.Printf("no resync is registered for the change stream, reopening from now; events were missed")
			}
			continuityLost(end.err)
		default:
			if budgetFrom.IsZero() {
				budgetFrom = w.now()
			}
			// past the budget the token may still be good, so keep
			// reopening from it and report the stream failed; a token the
			// server no longer holds ends with history lost, which resyncs
			if w.now().Sub(budgetFrom) > w.resumeBudget {
				log.Printf("change stream not recovered within the resume budget: %v", end.err)
				exhausted = true
				w.setState(StreamFailed, end.err)
			} else if !resync && !gap {
				w.setState(StreamResuming, end.err)
			}
		}
		if !w.sleep(ctx, w.backoff(attempt)) {
			w.setState(StreamStopped, nil)
			return false, nil
		}
		attempt++
		return true, nil
	}

	for {
		var err error
		if w.first != nil {
			stream, w.first = w.first, nil
		} else {
			stream, err = w.open(ctx, token)
		}
		if err != nil {
			if ok, res := ended(streamEnd{err: err, resumedWithToken: token != nil}); !ok {
				return res
			}
			continue
		}
		openedAt = w.now()
		// an accepted open is no progress by itself: the budget keeps
		// running until an event arrives, the resume token advances or the
		// stream stays open for stableAfter
		if token != nil {
			w.update(func(h *StreamHealth) { h.Resumes++ })
			log.Printf("change stream resumed from its resume token after %d attempts", attempt)
		}
		resumedWithToken := token != nil
		if resync {
			// the stream is open from now, so changes made while the hook
			// reloads are delivered after it
			if err := w.onResync(ctx, lost); err != nil {
				err = base.Join(errResyncFailed, err)
				log.Printf("change stream resync failed, reopening to run it again: %v", err)
				w.setState(StreamResyncing, err)
				// the events since this open are not delivered, so the
				// next open starts from now and the hook runs again
				w.closeStream(stream)
				// a hook that ran long is no progress: the budget keeps
				// running until it succeeds
				openedAt = time.Time{}
				if ok, res := ended(streamEnd{err: err}); !ok {
					return res
				}
				continue
			}
			resync = false
			w.update(func(h *StreamHealth) { h.Resyncs++ })
		}
		if t := stream.ResumeToken(); t != nil {
			token = t
		}
		openToken := token
		stable := w.startStable(gap)
		switch {
		case gap:
			w.setState(StreamFailed, nil)
		case !exhausted:
			w.setState(StreamLive, nil)
		}

		afterInvalidate := false
		var skipped error
		for stream.Next(ctx) {
			op, err := w.handle(stream)
			if err != nil {
				log.Printf("skipping change stream event that cannot be decoded: %s", err)
				w.update(func(h *StreamHealth) { h.Skipped++ })
				// the server delivered it, so the cluster is up; the
				// change it carried is lost to the consumer, which is a
				// loss of continuity
				progress()
				skipped = base.Join(errEventSkipped, err)
				break
			} else {
				afterInvalidate = op == "invalidate"
				skips = 0
				w.update(func(h *StreamHealth) { h.LastEvent = w.now() })
			}
			if t := stream.ResumeToken(); t != nil {
				token = t
			}
			// an event was delivered, so the cluster has recovered
			progress()
			if !gap {
				w.setState(StreamLive, nil)
			}
			resumedWithToken = false
		}
		stable()
		if skipped != nil {
			// reopen from now and resync, as after history lost; with no
			// resync registered the gap is terminal
			w.closeStream(stream)
			openedAt = time.Time{}
			continuityLost(skipped)
			if !w.sleep(ctx, w.backoff(skips)) {
				w.setState(StreamStopped, nil)
				return nil
			}
			skips++
			continue
		}
		// the server moved the stream's resume token on with no event: the
		// stream was reading, so the cluster had recovered
		if t := stream.ResumeToken(); t != nil && openToken != nil && !bytes.Equal(t, openToken) {
			token = t
			progress()
		}
		end := streamEnd{
			err:              stream.Err(),
			afterInvalidate:  afterInvalidate,
			resumedWithToken: resumedWithToken,
		}
		w.closeStream(stream)
		if ok, res := ended(end); !ok {
			return res
		}
	}
}

// closeStream closes a stream that ended, bounded, since closing a stream
// stuck on a server that stopped answering would otherwise wait on that
// server
func (w *watchLoop) closeStream(stream changeStream) {
	cctx, cancel := context.WithTimeout(context.Background(), streamCloseTimeout)
	defer cancel()
	_ = stream.Close(cctx)
}
