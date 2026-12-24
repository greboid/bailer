package main

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

func TestSendHeartbeat(t *testing.T) {
	heartbeatRetryDelay = 0

	tests := []struct {
		name     string
		failures int
		requests int
	}{
		{"succeeds first time", 0, 1},
		{"retries after a failure", 1, 2},
		{"gives up after the last attempt", 10, heartbeatAttempts},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var bodies []string
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method != http.MethodPost {
					t.Errorf("method = %s, want POST", r.Method)
				}
				body, _ := io.ReadAll(r.Body)
				bodies = append(bodies, string(body))
				if len(bodies) <= tt.failures {
					w.WriteHeader(http.StatusInternalServerError)
					return
				}
				w.WriteHeader(http.StatusNoContent)
			}))
			defer server.Close()

			sendHeartbeat(context.Background(), server.URL, "n1", time.Unix(1797580800, 0), map[string]bool{}, true)

			if len(bodies) != tt.requests {
				t.Fatalf("got %d requests, want %d", len(bodies), tt.requests)
			}
			want := `bailer_last_success_timestamp_seconds{host="n1"} 1797580800 1797580800000
bailer_backup_inventory_volumes{host="n1"} 0 1797580800000
`
			for _, body := range bodies {
				if body != want {
					t.Errorf("body = %q, want %q", body, want)
				}
			}
		})
	}
}

func TestHeartbeatReportsCoverageAfterFailedPass(t *testing.T) {
	got := heartbeatMetrics("n1", time.Unix(1797580800, 123000000), map[string]bool{
		"data": true,
		"dump": false,
	}, false)
	want := `bailer_backup_inventory_volumes{host="n1"} 2 1797580800123
bailer_volume_backup_timestamp_seconds{host="n1",volume="data"} 1797580800 1797580800123
bailer_volume_backup_timestamp_seconds{host="n1",volume="dump"} 0 1797580800123
`
	if got != want {
		t.Errorf("metrics = %q, want %q", got, want)
	}
}
