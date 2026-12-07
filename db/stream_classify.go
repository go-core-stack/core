// Copyright © 2025-2026 Prabhjot Singh Sethi, All Rights reserved
// Author: Prabhjot Singh Sethi <prabhjot.sethi@gmail.com>

package db

import (
	"context"
	base "errors"
	"net"

	"go.mongodb.org/mongo-driver/v2/mongo"
	"go.mongodb.org/mongo-driver/v2/x/mongo/driver"
	"go.mongodb.org/mongo-driver/v2/x/mongo/driver/topology"
)

// streamErrClass is the outcome of classifying why a change stream stopped
// delivering events. The watch loop decides whether to resume, resync or stop
// from it.
type streamErrClass int

const (
	// streamStopped: the caller's context is done; end the stream quietly.
	streamStopped streamErrClass = iota
	// streamClosed: the client was disconnected; end the stream quietly.
	streamClosed
	// streamFatal: retrying cannot help (auth, bad pipeline, events without
	// a resume token); surface the error to the owner of the stream.
	streamFatal
	// streamContinuityLost: the stream cannot be resumed from its token, so
	// events may have been missed; resync, then open the stream from now.
	streamContinuityLost
	// streamTransient: the cluster may recover; reopen from the last resume
	// token after a backoff.
	streamTransient
	// streamUnknown: an unrecognised server error; handled like transient
	// and logged under its own name, so it can be classified once seen.
	streamUnknown
)

func (c streamErrClass) String() string {
	switch c {
	case streamStopped:
		return "stopped"
	case streamClosed:
		return "closed"
	case streamFatal:
		return "fatal"
	case streamContinuityLost:
		return "continuity-lost"
	case streamTransient:
		return "transient"
	case streamUnknown:
		return "unknown"
	}
	return "invalid"
}

// server error labels and codes used for classification, as defined by the
// MongoDB server and checked against mongo-go-driver v2.2.0
const (
	labelNetworkError               = "NetworkError"
	labelResumableChangeStreamError = "ResumableChangeStreamError"

	codeBadValue                int32 = 2
	codeFailedToParse           int32 = 9
	codeUnauthorized            int32 = 13
	codeAuthenticationFailed    int32 = 18
	codeCursorNotFound          int32 = 43
	codeInvalidResumeToken      int32 = 260
	codeChangeStreamFatalError  int32 = 280
	codeChangeStreamHistoryLost int32 = 286
	codeBadPipelineStage1       int32 = 40323
	codeBadPipelineStage2       int32 = 40324
)

// resumableCodes is the driver's allowlist of resumable change stream error
// codes. The driver consults it only for servers older than 4.4 (newer ones
// label resumable errors), the watch loop uses it on every version so an
// error the driver gave up on is still retried.
var resumableCodes = map[int32]struct{}{
	6:                  {}, // HostUnreachable
	7:                  {}, // HostNotFound
	89:                 {}, // NetworkTimeout
	91:                 {}, // ShutdownInProgress
	189:                {}, // PrimarySteppedDown
	262:                {}, // ExceededTimeLimit
	9001:               {}, // SocketException
	10107:              {}, // NotPrimary
	11600:              {}, // InterruptedAtShutdown
	11602:              {}, // InterruptedDueToReplStateChange
	13435:              {}, // NotPrimaryNoSecondaryOK
	13436:              {}, // NotPrimaryOrSecondary
	63:                 {}, // StaleShardVersion
	150:                {}, // StaleEpoch
	13388:              {}, // StaleConfig
	234:                {}, // RetryChangeStream
	133:                {}, // FailedToSatisfyReadPreference
	codeCursorNotFound: {},
}

// streamEnd describes how a change stream stopped delivering events
type streamEnd struct {
	// err is the stream's error, nil when the cursor was closed by the
	// server without one
	err error
	// afterInvalidate is set when the last event seen was an invalidate
	afterInvalidate bool
	// resumedWithToken is set when the failing attempt carried a resume
	// token, so token parse errors mean the token itself was rejected
	resumedWithToken bool
}

// classifyStreamEnd decides what the watch loop does after a change stream
// stopped delivering events. parent is the caller's context, it is checked
// first because the driver treats context errors as resumable and surfaces
// them wrapped in a server selection error.
func classifyStreamEnd(parent context.Context, end streamEnd) streamErrClass {
	if parent.Err() != nil {
		return streamStopped
	}
	err := end.err
	// a failed resync hook reopens and runs again, with backoff
	if base.Is(err, errResyncFailed) {
		return streamTransient
	}
	if err == nil {
		// cursor closed by the server without an error
		if end.afterInvalidate {
			return streamContinuityLost
		}
		return streamTransient
	}
	if base.Is(err, mongo.ErrClientDisconnected) {
		return streamClosed
	}
	if base.Is(err, mongo.ErrMissingResumeToken) {
		return streamFatal
	}
	// the parent is alive, so a context error comes from an inner,
	// per-attempt deadline
	if base.Is(err, context.DeadlineExceeded) {
		return streamTransient
	}
	if base.Is(err, context.Canceled) {
		return streamStopped
	}

	// a connection pool cleared or paused after the driver found its server
	// unreachable; checked before command errors, which may wrap it with no
	// label
	var poolErr driver.RetryablePoolError
	if base.As(err, &poolErr) && poolErr.Retryable() {
		return streamTransient
	}

	var cmdErr mongo.CommandError
	if base.As(err, &cmdErr) {
		switch cmdErr.Code {
		case codeAuthenticationFailed, codeUnauthorized,
			codeBadPipelineStage1, codeBadPipelineStage2,
			codeChangeStreamFatalError:
			return streamFatal
		case codeChangeStreamHistoryLost, codeInvalidResumeToken:
			return streamContinuityLost
		case codeFailedToParse, codeBadValue:
			if end.resumedWithToken {
				return streamContinuityLost
			}
			return streamFatal
		}
		if cmdErr.HasErrorLabel(labelNetworkError) ||
			cmdErr.HasErrorLabel(labelResumableChangeStreamError) {
			return streamTransient
		}
		if _, ok := resumableCodes[cmdErr.Code]; ok {
			return streamTransient
		}
		if mongo.IsTimeout(err) {
			return streamTransient
		}
		return streamUnknown
	}

	var selErr topology.ServerSelectionError
	if base.As(err, &selErr) {
		return streamTransient
	}
	if mongo.IsNetworkError(err) || mongo.IsTimeout(err) {
		return streamTransient
	}
	// bare network errors that may not carry a driver error label
	var netErr net.Error
	if base.As(err, &netErr) {
		return streamTransient
	}
	return streamUnknown
}
