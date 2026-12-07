// Copyright © 2025-2026 Prabhjot Singh Sethi, All Rights reserved
// Author: Prabhjot Singh Sethi <prabhjot.sethi@gmail.com>

package sync

import (
	"context"
	base "errors"
	"testing"
	"time"

	"github.com/go-core-stack/core/errors"
)

func TestKeepaliveFor(t *testing.T) {
	interval := 10 * time.Second
	transient := base.New("server selection error: no primary")
	notFound := errors.Wrap(errors.NotFound, "No matching entries found")
	cases := []struct {
		name  string
		err   error
		since time.Duration
		want  keepaliveAction
	}{
		{"updated", nil, 25 * time.Second, keepaliveOK},
		{"aged out by another process", notFound, 10 * time.Second, keepaliveExit},
		{"transient at first miss", transient, 10 * time.Second, keepaliveRetry},
		{"transient just inside the budget", transient, 19 * time.Second, keepaliveRetry},
		// peers age the entry out past 3 intervals; the tick at 2 is the
		// last one that is still safely ahead of that
		{"transient at the budget", transient, 20 * time.Second, keepaliveExit},
		{"transient past the budget", transient, 35 * time.Second, keepaliveExit},
	}
	for _, c := range cases {
		if got := keepaliveFor(c.err, c.since, interval); got != c.want {
			t.Errorf("%s: keepaliveFor = %v, want %v", c.name, got, c.want)
		}
	}
}

// The last update that may still be retried starts just inside
// (missed-1) intervals; bounded to keepaliveTimeout, it returns before
// peers can see the entry aged out, and a timeout is retried like any
// other transient error while inside the budget
func TestKeepaliveTimeoutStaysAheadOfAgeOut(t *testing.T) {
	interval := 10 * time.Second
	lastRetry := (defaultOwnerAgeUpdateMissed-1)*interval - time.Nanosecond
	if end := lastRetry + keepaliveTimeout(interval); end >= defaultOwnerAgeUpdateMissed*interval {
		t.Errorf("an update started at %v can last until %v, past the age-out at %v", lastRetry, end, defaultOwnerAgeUpdateMissed*interval)
	}
	if got := keepaliveFor(context.DeadlineExceeded, 15*time.Second, interval); got != keepaliveRetry {
		t.Errorf("timed-out update inside the budget: keepaliveFor = %v, want retry", got)
	}
	// since is measured after the update: a timeout that pushed it to the
	// budget ends the process
	if got := keepaliveFor(context.DeadlineExceeded, 15*time.Second+keepaliveTimeout(interval), interval); got != keepaliveExit {
		t.Errorf("timed-out update reaching the budget: keepaliveFor = %v, want exit", got)
	}
}
