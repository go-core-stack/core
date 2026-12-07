// Copyright © 2025-2026 Prabhjot Singh Sethi, All Rights reserved
// Author: Prabhjot Singh Sethi <prabhjot.sethi@gmail.com>

package db

import (
	"bytes"
	"runtime"
	"testing"
)

// A loop of an earlier test that ends after a test took its snapshot does
// not count against the loops the test waits on (#173).
func TestStreamLoopsScopedToTest(t *testing.T) {
	dump := func(ids ...string) []byte {
		out := ""
		for i, id := range ids {
			if i > 0 {
				out += "\n\n"
			}
			out += "goroutine " + id + " [select]:\n" +
				"github.com/go-core-stack/core/db.(*mongoCollection).Watch.func1()\n" +
				"\t/src/db/mongo.go:600 +0x1\n"
		}
		out += "\n\ngoroutine 1 [running]:\nmain.main()\n\t/src/main.go:1 +0x1\n"
		return []byte(out)
	}

	before := streamLoopsIn(dump("7", "9"))
	if len(before) != 2 {
		t.Fatalf("parsed %d loops, want 2: %v", len(before), before)
	}
	// loop 7 of an earlier test ends; this test starts loop 42
	now := streamLoopsIn(dump("9", "42"))
	if got := newStreamLoops(before, now); got != 1 {
		t.Errorf("new loops = %d, want 1", got)
	}
	// this test's loop ends; loop 7 having ended too does not make it -1
	now = streamLoopsIn(dump("9"))
	if got := newStreamLoops(before, now); got != 0 {
		t.Errorf("new loops after this test's loop ended = %d, want 0", got)
	}
}

// The live dump parses: the header parser streamLoopsIn uses finds this
// goroutine's own id in a dump of every goroutine, so a change in the
// header format fails here instead of making every wait count nothing.
func TestStreamLoopsLiveDumpParses(t *testing.T) {
	own := make([]byte, 1<<10)
	own = own[:runtime.Stack(own, false)]
	id, ok := goroutineID(own)
	if !ok {
		t.Fatalf("no goroutine id in this goroutine's stack header: %q", firstLine(own))
	}
	all := make([]byte, 1<<20)
	all = all[:runtime.Stack(all, true)]
	for _, g := range bytes.Split(all, []byte("\n\n")) {
		if got, ok := goroutineID(g); ok && got == id {
			return
		}
	}
	t.Fatalf("goroutine %s not found in the dump of every goroutine", id)
}

func firstLine(b []byte) string {
	if i := bytes.IndexByte(b, '\n'); i >= 0 {
		return string(b[:i])
	}
	return string(b)
}
