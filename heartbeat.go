package main

import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"strings"
	"time"
)

const (
	heartbeatAttempts = 3
	heartbeatTimeout  = 10 * time.Second
)

var heartbeatRetryDelay = 5 * time.Second

// sendHeartbeat reports a successful pass. Failures are only logged, as the
// backup itself succeeded.
func sendHeartbeat(ctx context.Context, url, host string, completed time.Time) {
	if url == "" {
		return
	}

	body := fmt.Sprintf("bailer_last_success_timestamp_seconds{host=%q} %d\n", host, completed.Unix())

	var err error
	for attempt := range heartbeatAttempts {
		if attempt > 0 {
			select {
			case <-ctx.Done():
				slog.Error("Failed to send heartbeat", "error", ctx.Err())
				return
			case <-time.After(heartbeatRetryDelay):
			}
		}
		if err = postHeartbeat(ctx, url, body); err == nil {
			slog.Debug("Sent heartbeat", "host", host)
			return
		}
	}
	slog.Error("Failed to send heartbeat", "error", err)
}

func postHeartbeat(ctx context.Context, url, body string) error {
	ctx, cancel := context.WithTimeout(ctx, heartbeatTimeout)
	defer cancel()

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, url, strings.NewReader(body))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "text/plain")

	res, err := http.DefaultClient.Do(req)
	if err != nil {
		return err
	}
	defer res.Body.Close()

	if res.StatusCode < 200 || res.StatusCode > 299 {
		detail, _ := io.ReadAll(io.LimitReader(res.Body, outputLimit))
		return fmt.Errorf("unexpected status %s: %s", res.Status, strings.TrimSpace(string(detail)))
	}
	return nil
}
