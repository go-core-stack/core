// Copyright © 2025-2026 Prabhjot Singh Sethi, All Rights reserved
// Author: Prabhjot Singh Sethi <prabhjot.sethi@gmail.com>

package table

import (
	"context"
	"log"
	"time"
)

// listKeysForResync lists keys with list after a table's change stream lost
// continuity. The stream is held open from now while it runs, so changes
// made meanwhile are delivered once it returns; a failed listing is retried
// with backoff, as a failed refresh is, until it succeeds or ctx ends. It
// reports false only when ctx ended first.
func listKeysForResync(ctx context.Context, b retryBounds, list func(context.Context) ([]any, error)) ([]any, bool) {
	wait := b.minDelay
	for {
		readCtx, cancel := context.WithTimeout(ctx, b.readTimeout)
		keys, err := list(readCtx)
		cancel()
		if err == nil {
			return keys, true
		}
		if ctx.Err() != nil {
			return nil, false
		}
		log.Printf("table resync: failed to list keys, retrying in %s: %s", wait, err)
		select {
		case <-ctx.Done():
			return nil, false
		case <-time.After(wait):
		}
		wait = min(2*wait, b.maxDelay)
	}
}

// resync runs when the table's change stream lost continuity and was
// reopened from now. A Table keeps no copy of its rows, so every key stored
// now is notified to the reconcilers again; a key deleted while events were
// missed is not known to it and is not notified.
func (t *Table[K, E]) resync(ctx context.Context) error {
	log.Printf("table: change stream lost continuity, reconciling every key again")
	keys, ok := listKeysForResync(ctx, refreshRetry, t.ReconcilerListKeys)
	if !ok {
		return ctx.Err()
	}
	for _, key := range keys {
		t.NotifyCallback(key)
	}
	return nil
}

// resync runs when the table's change stream lost continuity and was
// reopened from now. Every key that is cached or stored now is read again
// and applied as a change event is: a row written in the gap is stored, a
// row deleted in the gap is evicted, a failed read leaves the key pending
// for the retrier, and each key's reconcilers are notified. In read-through
// mode only cached keys are read again, so the cache does not fill up; the
// rest are only notified.
func (t *CachedTable[K, E]) resync(ctx context.Context) error {
	log.Printf("cached table: change stream lost continuity, reloading the cache")
	refresh := map[K]struct{}{}
	func() {
		t.cacheMu.RLock()
		defer t.cacheMu.RUnlock()
		for k := range t.cache {
			refresh[k] = struct{}{}
		}
	}()
	listed, ok := listKeysForResync(ctx, refreshRetry, t.ReconcilerListKeys)
	if !ok {
		return ctx.Err()
	}
	notifyOnly := []*K{}
	for _, wKey := range listed {
		key, ok := wKey.(*K)
		if !ok {
			continue
		}
		if _, cached := refresh[*key]; cached {
			continue
		}
		if t.readThrough {
			notifyOnly = append(notifyOnly, key)
		} else {
			refresh[*key] = struct{}{}
		}
	}
	for k := range refresh {
		t.callback("update", &k)
	}
	for _, key := range notifyOnly {
		t.NotifyCallback(key)
	}
	return nil
}
