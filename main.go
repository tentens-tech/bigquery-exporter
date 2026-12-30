// Command bigquery-exporter runs SQL queries in BigQuery on a schedule and
// exports the results as Prometheus metrics.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/signal"
	"runtime"
	"strings"
	"syscall"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/collectors"

	"github.com/tentens-tech/bigquery-exporter/pkg/config"
	"github.com/tentens-tech/bigquery-exporter/pkg/exporter"
	"github.com/tentens-tech/bigquery-exporter/pkg/job"
)

const shutdownTimeout = 5 * time.Second

// version is set at build time with -ldflags "-X main.version=..."
var version = "dev"

func main() {
	showVersion := flag.Bool("version", false, "print the version and exit")
	flag.Parse()
	if *showVersion {
		fmt.Println(version)
		return
	}

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	err := run(ctx, os.LookupEnv, os.Stdout)
	stop()
	if err != nil {
		slog.New(slog.NewJSONHandler(os.Stdout, nil)).Error("Exporter stopped", "error", err)
		os.Exit(1)
	}
}

// run runs the exporter until ctx is done or the HTTP server fails.
func run(ctx context.Context, lookup config.LookupFunc, logOutput io.Writer) error {
	cfg, err := config.Load(lookup)
	if err != nil {
		return fmt.Errorf("invalid configuration: %w", err)
	}
	logger := slog.New(slog.NewJSONHandler(logOutput, &slog.HandlerOptions{Level: cfg.LogLevel}))

	jobs, err := job.LoadDir(cfg.JobsDir, cfg.JobProjectIDs, logger)
	if err != nil {
		return fmt.Errorf("load jobs: %w", err)
	}
	if len(jobs) == 0 {
		return fmt.Errorf("no jobs in %s for project_id %s", cfg.JobsDir, strings.Join(cfg.JobProjectIDs, ", "))
	}

	client, err := job.NewClient(ctx, job.ClientConfig{
		ProjectID:      cfg.ProjectID,
		JobTimeout:     cfg.QueryTimeout,
		MaxBytesBilled: cfg.MaxBytesBilled,
		EmulatorHost:   cfg.EmulatorHost,
	})
	if err != nil {
		return fmt.Errorf("create BigQuery client: %w", err)
	}
	defer func() { _ = client.Close() }()

	registry := prometheus.NewRegistry()
	registry.MustRegister(
		collectors.NewGoCollector(),
		collectors.NewProcessCollector(collectors.ProcessCollectorOpts{}),
		buildInfo(),
	)
	exp := exporter.New(client, jobs, registry, exporter.Options{
		QueryTimeout:         cfg.QueryTimeout,
		MaxConcurrentQueries: cfg.MaxConcurrentQueries,
		Logger:               logger,
	})

	// Listen before the first query: a port that is in use must not cost money
	listener, err := new(net.ListenConfig).Listen(ctx, "tcp", cfg.ListenAddress)
	if err != nil {
		return fmt.Errorf("http server: %w", err)
	}
	srv := &http.Server{
		Handler:           exp.Handler(cfg.MetricsPath),
		ReadHeaderTimeout: 5 * time.Second,
		ReadTimeout:       10 * time.Second,
		WriteTimeout:      60 * time.Second,
		IdleTimeout:       120 * time.Second,
	}
	serveErr := make(chan error, 1)
	go func() { serveErr <- srv.Serve(listener) }()
	logger.Info("Exporter started", "version", version, "address", listener.Addr().String(), "jobs", len(jobs))

	runCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	done := make(chan struct{})
	go func() {
		exp.Run(runCtx)
		close(done)
	}()

	select {
	case err = <-serveErr:
		err = fmt.Errorf("http server: %w", err)
	case <-ctx.Done():
		logger.Info("Shutting down")
	}

	cancel()
	shutdownCtx, cancelShutdown := context.WithTimeout(context.WithoutCancel(ctx), shutdownTimeout)
	defer cancelShutdown()
	shutdownErr := srv.Shutdown(shutdownCtx)
	select {
	case <-done:
	case <-shutdownCtx.Done():
		shutdownErr = errors.Join(shutdownErr, errors.New("queries didn't stop in time"))
	}
	return errors.Join(err, shutdownErr)
}

func buildInfo() prometheus.Collector {
	g := prometheus.NewGaugeVec(prometheus.GaugeOpts{
		Name: "bigquery_exporter_build_info",
		Help: "Version of the exporter and of Go it was built with, the value is always 1",
	}, []string{"version", "goversion"})
	g.WithLabelValues(version, runtime.Version()).Set(1)
	return g
}
