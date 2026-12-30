package main

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/tentens-tech/bigquery-exporter/pkg/config"
)

func envLookup(vars map[string]string) config.LookupFunc {
	return func(key string) (string, bool) {
		v, ok := vars[key]
		return v, ok
	}
}

func writeTestJob(t *testing.T, dir, filename, projectID, name string) {
	t.Helper()
	content := fmt.Sprintf(`project_id: %s
name: %s
description: Example test metric
period: 5m
type: gauge
query: SELECT 1 AS total
`, projectID, name)
	if err := os.WriteFile(filepath.Join(dir, filename), []byte(content), 0o600); err != nil {
		t.Fatalf("write job file: %v", err)
	}
}

func freePort(t *testing.T) int {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("allocate free port: %v", err)
	}
	port := ln.Addr().(*net.TCPAddr).Port
	if err := ln.Close(); err != nil {
		t.Fatalf("close temp listener: %v", err)
	}
	return port
}

func TestRunInvalidConfig(t *testing.T) {
	var logs bytes.Buffer
	err := run(t.Context(), envLookup(map[string]string{
		config.EnvMetricsPort: "not-a-port",
	}), &logs)
	if err == nil {
		t.Fatal("run() error = nil, want configuration error")
	}
	if !strings.Contains(err.Error(), "invalid configuration") {
		t.Fatalf("run() error = %q, want substring \"invalid configuration\"", err.Error())
	}
}

func TestRunMissingJobsDir(t *testing.T) {
	missingDir := filepath.Join(t.TempDir(), "does-not-exist")
	var logs bytes.Buffer
	err := run(t.Context(), envLookup(map[string]string{
		config.EnvProjectID: "example-project",
		config.EnvJobsDir:   missingDir,
	}), &logs)
	if err == nil {
		t.Fatal("run() error = nil, want missing jobs directory error")
	}
	if !strings.Contains(err.Error(), "load jobs") {
		t.Fatalf("run() error = %q, want substring \"load jobs\"", err.Error())
	}
}

func TestRunNoMatchingJobs(t *testing.T) {
	t.Run("empty directory", func(t *testing.T) {
		var logs bytes.Buffer
		err := run(t.Context(), envLookup(map[string]string{
			config.EnvProjectID: "example-project",
			config.EnvJobsDir:   t.TempDir(),
		}), &logs)
		if err == nil {
			t.Fatal("run() error = nil, want no jobs error")
		}
		if !strings.Contains(err.Error(), "no jobs") {
			t.Fatalf("run() error = %q, want substring \"no jobs\"", err.Error())
		}
	})

	t.Run("only jobs for other projects", func(t *testing.T) {
		dir := t.TempDir()
		writeTestJob(t, dir, "other.yaml", "other-project", "other_orders")

		var logs bytes.Buffer
		err := run(t.Context(), envLookup(map[string]string{
			config.EnvProjectID: "example-project",
			config.EnvJobsDir:   dir,
		}), &logs)
		if err == nil {
			t.Fatal("run() error = nil, want no jobs error")
		}
		if !strings.Contains(err.Error(), "no jobs") {
			t.Fatalf("run() error = %q, want substring \"no jobs\"", err.Error())
		}
	})
}

func TestRunPortAlreadyInUse(t *testing.T) {
	dir := t.TempDir()
	writeTestJob(t, dir, "orders.yaml", "example-project", "daily_orders")

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	defer ln.Close()
	port := ln.Addr().(*net.TCPAddr).Port

	var bqCalls atomic.Int32
	emulator := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		bqCalls.Add(1)
		w.WriteHeader(http.StatusInternalServerError)
	}))
	defer emulator.Close()

	var logs bytes.Buffer
	err = run(t.Context(), envLookup(map[string]string{
		config.EnvProjectID:     "example-project",
		config.EnvJobsDir:       dir,
		config.EnvListenAddress: "127.0.0.1",
		config.EnvMetricsPort:   strconv.Itoa(port),
		config.EnvEmulatorHost:  emulator.URL,
	}), &logs)
	if err == nil {
		t.Fatal("run() error = nil, want port-in-use error")
	}
	if !strings.Contains(err.Error(), "http server") {
		t.Fatalf("run() error = %q, want substring \"http server\"", err.Error())
	}
	if got := bqCalls.Load(); got != 0 {
		t.Fatalf("BigQuery emulator received %d requests, want 0 when port is in use", got)
	}
}

func TestRunCleanStartServesHealthBeforeQueryFinishesAndShutsDown(t *testing.T) {
	dir := t.TempDir()
	writeTestJob(t, dir, "orders.yaml", "example-project", "daily_orders")

	queryStarted := make(chan struct{})
	var startOnce sync.Once
	unblock := make(chan struct{})

	// Fake BigQuery endpoint that keeps the initial query in flight until cancelled.
	emulator := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		startOnce.Do(func() { close(queryStarted) })
		select {
		case <-r.Context().Done():
		case <-unblock:
		}
	}))
	defer func() {
		close(unblock)
		emulator.Close()
	}()

	port := freePort(t)
	baseURL := fmt.Sprintf("http://127.0.0.1:%d", port)

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()

	var logs bytes.Buffer
	errCh := make(chan error, 1)
	go func() {
		errCh <- run(ctx, envLookup(map[string]string{
			config.EnvProjectID:     "example-project",
			config.EnvJobsDir:       dir,
			config.EnvListenAddress: "127.0.0.1",
			config.EnvMetricsPort:   strconv.Itoa(port),
			config.EnvEmulatorHost:  emulator.URL,
		}), &logs)
	}()

	httpClient := &http.Client{Timeout: time.Second}

	// Wait for the query to be in flight so we prove /health responds while it is still running.
	select {
	case <-queryStarted:
	case err := <-errCh:
		t.Fatalf("run() exited before query started: %v", err)
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for initial BigQuery request")
	}

	// Poll /health until ready while the query has not finished.
	deadline := time.Now().Add(5 * time.Second)
	for {
		resp, err := httpClient.Get(baseURL + config.HealthPath)
		if err == nil {
			body, _ := io.ReadAll(resp.Body)
			resp.Body.Close()
			if resp.StatusCode == http.StatusOK && string(body) == "ok\n" {
				break
			}
			t.Fatalf("GET /health = %d %q, want 200 \"ok\\n\"", resp.StatusCode, string(body))
		}
		select {
		case runErr := <-errCh:
			t.Fatalf("run() exited unexpectedly: %v", runErr)
		default:
		}
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for /health: last error = %v", err)
		}
		time.Sleep(10 * time.Millisecond)
	}

	// /metrics is also reachable before the first query finishes and exposes build info.
	resp, err := httpClient.Get(baseURL + config.DefaultMetricsPath)
	if err != nil {
		t.Fatalf("GET /metrics: %v", err)
	}
	metricsBody, err := io.ReadAll(resp.Body)
	resp.Body.Close()
	if err != nil {
		t.Fatalf("read /metrics body: %v", err)
	}
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET /metrics status = %d, want 200", resp.StatusCode)
	}
	if !strings.Contains(string(metricsBody), "bigquery_exporter_build_info") {
		t.Fatalf("GET /metrics missing bigquery_exporter_build_info:\n%s", metricsBody)
	}
	if !strings.Contains(string(metricsBody), `bigquery_exporter_collect_errors_total{job_name="daily_orders"} 0`) {
		t.Fatalf("GET /metrics missing initialized collect_errors_total:\n%s", metricsBody)
	}

	// Cancel context and verify clean shutdown with no error.
	cancel()
	select {
	case err := <-errCh:
		if err != nil {
			t.Fatalf("run() returned error on cancel: %v", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("timed out waiting for run() to shut down")
	}

	logOutput := logs.String()
	if !strings.Contains(logOutput, "Exporter started") || !strings.Contains(logOutput, "Shutting down") {
		t.Fatalf("unexpected log output:\n%s", logOutput)
	}
}
