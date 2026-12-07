// Copyright © 2025-2026 Prabhjot Singh Sethi, All Rights reserved
// Author: Prabhjot Singh Sethi <prabhjot.sethi@gmail.com>

package db

import (
	"context"
	base "errors"
	"fmt"
	"net"
	"testing"

	"go.mongodb.org/mongo-driver/v2/mongo"
	"go.mongodb.org/mongo-driver/v2/x/mongo/driver/topology"
)

func cmdErr(code int32, labels ...string) error {
	return mongo.CommandError{Code: code, Labels: labels, Message: "fake"}
}

// poolClearedErr stands in for the driver's unexported error for a cleared
// connection pool, which is known by its Retryable method
type poolClearedErr struct{}

func (poolClearedErr) Error() string   { return "connection pool for host:27017 was cleared" }
func (poolClearedErr) Retryable() bool { return true }

func TestClassifyStreamEnd(t *testing.T) {
	alive := context.Background()
	cancelled, cancel := context.WithCancel(context.Background())
	cancel()

	tests := []struct {
		name   string
		parent context.Context
		end    streamEnd
		want   streamErrClass
	}{
		// parent context wins over any error
		{"parent cancelled, no error", cancelled, streamEnd{}, streamStopped},
		{"parent cancelled, transient error", cancelled, streamEnd{err: cmdErr(10107)}, streamStopped},
		{"parent cancelled, ctx error wrapped in server selection", cancelled,
			streamEnd{err: topology.ServerSelectionError{Wrapped: context.Canceled}}, streamStopped},

		// cursor closed by the server without an error
		{"cursor id 0, no invalidate", alive, streamEnd{}, streamTransient},
		{"cursor id 0 after invalidate", alive, streamEnd{afterInvalidate: true}, streamContinuityLost},

		{"client disconnected", alive, streamEnd{err: mongo.ErrClientDisconnected}, streamClosed},
		{"missing resume token", alive, streamEnd{err: mongo.ErrMissingResumeToken}, streamFatal},

		// inner deadline with the parent alive
		{"inner deadline", alive, streamEnd{err: context.DeadlineExceeded}, streamTransient},
		{"inner deadline in server selection", alive,
			streamEnd{err: topology.ServerSelectionError{Wrapped: context.DeadlineExceeded}}, streamTransient},

		// fatal server errors
		{"auth failed", alive, streamEnd{err: cmdErr(18)}, streamFatal},
		{"unauthorized", alive, streamEnd{err: cmdErr(13)}, streamFatal},
		{"change stream fatal (pipeline modified _id)", alive, streamEnd{err: cmdErr(280)}, streamFatal},
		{"bad pipeline 40323", alive, streamEnd{err: cmdErr(40323)}, streamFatal},
		{"bad pipeline 40324", alive, streamEnd{err: cmdErr(40324)}, streamFatal},
		{"failed to parse, no token", alive, streamEnd{err: cmdErr(9)}, streamFatal},

		// continuity lost
		{"history lost", alive, streamEnd{err: cmdErr(286)}, streamContinuityLost},
		{"history lost even if labelled", alive,
			streamEnd{err: cmdErr(286, labelResumableChangeStreamError)}, streamContinuityLost},
		{"invalid resume token", alive, streamEnd{err: cmdErr(260)}, streamContinuityLost},
		{"token rejected, failed to parse", alive,
			streamEnd{err: cmdErr(9), resumedWithToken: true}, streamContinuityLost},
		{"token rejected, bad value", alive,
			streamEnd{err: cmdErr(2), resumedWithToken: true}, streamContinuityLost},

		// transient
		{"not primary", alive, streamEnd{err: cmdErr(10107)}, streamTransient},
		{"primary stepped down", alive, streamEnd{err: cmdErr(189)}, streamTransient},
		{"interrupted due to repl state change", alive, streamEnd{err: cmdErr(11602)}, streamTransient},
		{"cursor not found", alive, streamEnd{err: cmdErr(43)}, streamTransient},
		{"resumable label on unknown code", alive,
			streamEnd{err: cmdErr(99999, labelResumableChangeStreamError)}, streamTransient},
		{"network label on unknown code", alive,
			streamEnd{err: cmdErr(99999, labelNetworkError)}, streamTransient},
		{"max time expired", alive, streamEnd{err: cmdErr(50)}, streamTransient},
		{"server selection, no primary", alive,
			streamEnd{err: topology.ServerSelectionError{Wrapped: base.New("no primary")}}, streamTransient},
		{"bare net error", alive,
			streamEnd{err: &net.OpError{Op: "read", Err: base.New("reset")}}, streamTransient},
		{"wrapped transient", alive,
			streamEnd{err: fmt.Errorf("watch: %w", cmdErr(10107))}, streamTransient},
		{"connection pool cleared", alive, streamEnd{err: poolClearedErr{}}, streamTransient},
		{"connection pool cleared in a command error with no label", alive,
			streamEnd{err: mongo.CommandError{Message: "pool cleared", Wrapped: poolClearedErr{}}}, streamTransient},

		// unknown
		{"unknown server code", alive, streamEnd{err: cmdErr(99999)}, streamUnknown},
		{"plain error", alive, streamEnd{err: base.New("something else")}, streamUnknown},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := classifyStreamEnd(tt.parent, tt.end); got != tt.want {
				t.Errorf("classifyStreamEnd() = %s, want %s", got, tt.want)
			}
		})
	}
}
