// Copyright © 2025-2026 Prabhjot Singh Sethi, All Rights reserved
// Author: Prabhjot Singh Sethi <prabhjot.sethi@gmail.com>

package sync

import (
	"context"
	"sync/atomic"
	"time"
)

// defaultResyncReadTimeout bounds one database call made by a resync hook
// of this package, as the table resync hooks bound each listing. It is a
// copy of refreshRetry.readTimeout in table/cached_generic.go, kept in step
// by hand: change both together.
const defaultResyncReadTimeout = 30 * time.Second

// resyncReadTimeout is the bound in use; tests shorten it
var resyncReadTimeout atomic.Int64

func init() {
	resyncReadTimeout.Store(int64(defaultResyncReadTimeout))
}

// withResyncDeadline derives the context for one database call made by a
// resync hook. The watch context ends only when the watch is closed, so a
// call on a server that stopped answering would otherwise hold the watch in
// Resyncing for good; bounded, the call fails, the hook returns the error
// and the watch reopens and runs the hook again.
func withResyncDeadline(ctx context.Context) (context.Context, context.CancelFunc) {
	return context.WithTimeout(ctx, time.Duration(resyncReadTimeout.Load()))
}
