// Copyright © 2025-2026 Prabhjot Singh Sethi, All Rights reserved
// Author: Prabhjot Singh Sethi <prabhjot.sethi@gmail.com>

package db

import (
	"fmt"
	"sort"
	"strings"
	"sync"
)

// WatchStatus is the health of one change stream the library watches
type WatchStatus struct {
	// Database and Collection name the watched collection
	Database   string
	Collection string
	StreamHealth
}

// watchRegistry holds every watch loop of the process, from when its
// stream is first opened until it stops. A loop that stopped because it
// failed stays, so Watches and WatchesReady keep reporting it.
var watchRegistry = struct {
	mu    sync.Mutex
	next  uint64
	loops map[uint64]*registeredWatch
}{loops: map[uint64]*registeredWatch{}}

type registeredWatch struct {
	db, coll string
	loop     *watchLoop
}

// registerWatch adds loop to the registry and returns the function that
// removes it
func registerWatch(db, coll string, loop *watchLoop) func() {
	watchRegistry.mu.Lock()
	defer watchRegistry.mu.Unlock()
	id := watchRegistry.next
	watchRegistry.next++
	watchRegistry.loops[id] = &registeredWatch{db: db, coll: coll, loop: loop}
	return func() {
		watchRegistry.mu.Lock()
		defer watchRegistry.mu.Unlock()
		delete(watchRegistry.loops, id)
	}
}

// Watches returns the health of every change stream the process watches
// through this package, ordered by database and collection
func Watches() []WatchStatus {
	watchRegistry.mu.Lock()
	ws := make([]WatchStatus, 0, len(watchRegistry.loops))
	for _, r := range watchRegistry.loops {
		ws = append(ws, WatchStatus{Database: r.db, Collection: r.coll, StreamHealth: r.loop.Health()})
	}
	watchRegistry.mu.Unlock()
	sort.SliceStable(ws, func(i, j int) bool {
		if ws[i].Database != ws[j].Database {
			return ws[i].Database < ws[j].Database
		}
		return ws[i].Collection < ws[j].Collection
	})
	return ws
}

// WatchesReady returns nil when every change stream the process watches is
// ready (see StreamHealth.Ready), and otherwise an error naming those that
// are not, for reporting. A process whose streams are resyncing or failed
// may serve stale state, but every replica watching the same database is
// in that state at the same moment, so a readiness probe on it takes every
// replica out at once; see docs/change-streams.md before using it as one.
func WatchesReady() error {
	var bad []string
	for _, w := range Watches() {
		if w.Ready() {
			continue
		}
		s := fmt.Sprintf("%s.%s %s", w.Database, w.Collection, w.State)
		if w.LastErr != nil {
			s += ": " + w.LastErr.Error()
		}
		bad = append(bad, s)
	}
	if len(bad) == 0 {
		return nil
	}
	return fmt.Errorf("change streams not ready: %s", strings.Join(bad, "; "))
}

// WatchesLive returns nil unless a change stream the process watches is
// Terminal (see StreamHealth.Terminal), and otherwise an error naming
// those that are. Unlike WatchesReady it ignores streams that are resuming,
// resyncing or past their resume budget, since those recover by themselves
// once the cluster does; it is meant for a liveness probe or an alert, for
// streams that only a restart or a fix brings back.
func WatchesLive() error {
	var bad []string
	for _, w := range Watches() {
		if !w.Terminal {
			continue
		}
		s := fmt.Sprintf("%s.%s %s", w.Database, w.Collection, w.State)
		if w.LastErr != nil {
			s += ": " + w.LastErr.Error()
		}
		bad = append(bad, s)
	}
	if len(bad) == 0 {
		return nil
	}
	return fmt.Errorf("change streams that will not recover by themselves: %s", strings.Join(bad, "; "))
}
