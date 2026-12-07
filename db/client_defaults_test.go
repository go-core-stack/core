// Copyright © 2025-2026 Prabhjot Singh Sethi, All Rights reserved
// Author: Prabhjot Singh Sethi <prabhjot.sethi@gmail.com>

package db

import (
	"testing"
	"time"

	"go.mongodb.org/mongo-driver/v2/mongo/options"
)

func TestApplyClientDefaults(t *testing.T) {
	cases := []struct {
		name          string
		uri           string
		wantConnect   time.Duration
		wantHeartbeat time.Duration
	}{
		{"unset in the URI", "mongodb://localhost:27017", defaultConnectTimeout, defaultHeartbeatInterval},
		{"set in the URI", "mongodb://localhost:27017/?connectTimeoutMS=7000&heartbeatFrequencyMS=3000", 7 * time.Second, 3 * time.Second},
		{"only connect set", "mongodb://localhost:27017/?connectTimeoutMS=30000", 30 * time.Second, defaultHeartbeatInterval},
		{"only heartbeat set", "mongodb://localhost:27017/?heartbeatFrequencyMS=10000", defaultConnectTimeout, 10 * time.Second},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			opts := options.Client().ApplyURI(c.uri)
			applyClientDefaults(opts)
			if opts.ConnectTimeout == nil || *opts.ConnectTimeout != c.wantConnect {
				t.Errorf("ConnectTimeout = %v, want %s", opts.ConnectTimeout, c.wantConnect)
			}
			if opts.HeartbeatInterval == nil || *opts.HeartbeatInterval != c.wantHeartbeat {
				t.Errorf("HeartbeatInterval = %v, want %s", opts.HeartbeatInterval, c.wantHeartbeat)
			}
		})
	}
}
