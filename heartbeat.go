package main

import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"maps"
	"net/http"
	"slices"
	"strings"
	"time"
)

const (
	heartbeatAttempts = 3
	heartbeatTimeout  = 10 * time.Second
)

var heartbeatRetryDelay = 5 * time.Second

func sendHeartbeat(ctx context.Context, url, host string, completed time.Time, coverage map[string]bool, succeeded bool) {
	if url == "" || coverage == nil {
		return
	}

	body := heartbeatMetrics(host, completed, coverage, succeeded)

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

func heartbeatMetrics(host string, completed time.Time, coverage map[string]bool, succeeded bool) string {
	var body strings.Builder
	labels := fmt.Sprintf("host=%q", host)
	timestamp := completed.UnixMilli()
	if succeeded {
		fmt.Fprintf(&body, "bailer_last_success_timestamp_seconds{%s} %d %d\n", labels, completed.Unix(), timestamp)
	}
	// Use the same sample time for the inventory and all of its volumes.
	fmt.Fprintf(&body, "bailer_backup_inventory_volumes{%s} %d %d\n", labels, len(coverage), timestamp)
	for _, volume := range slices.Sorted(maps.Keys(coverage)) {
		success := int64(0)
		if coverage[volume] {
			success = completed.Unix()
		}
		fmt.Fprintf(&body, "bailer_volume_backup_timestamp_seconds{%s,volume=%q} %d %d\n", labels, volume, success, timestamp)
	}
	return body.String()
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
