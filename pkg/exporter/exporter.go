// Package exporter runs the jobs on their schedule and serves the metrics.
package exporter

import (
	"context"
	"errors"
	"fmt"
	"html"
	"log/slog"
	"net/http"
	"sync"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promhttp"

	"github.com/tentens-tech/bigquery-exporter/pkg/config"
	"github.com/tentens-tech/bigquery-exporter/pkg/job"
)

// firstRetry is the delay before the first retry of a failed query. It doubles
// with every failure until the period of the job is shorter.
const firstRetry = time.Minute

// Options configures New.
type Options struct {
	// QueryTimeout limits one collection of a job.
	QueryTimeout time.Duration
	// MaxConcurrentQueries limits the queries that run at the same time.
	MaxConcurrentQueries int
	Logger               *slog.Logger
}

// Exporter collects the jobs and exports the result of their last successful
// collection.
type Exporter struct {
	querier  job.Querier
	jobs     []*job.Job
	registry *prometheus.Registry
	timeout  time.Duration
	slots    chan struct{}
	logger   *slog.Logger

	mu        sync.RWMutex
	snapshots map[string]*job.Snapshot // by job name
	owners    map[string]string        // metric name to job name

	errors      *prometheus.CounterVec
	duration    *prometheus.GaugeVec
	lastSuccess *prometheus.GaugeVec
}

// New creates an exporter and registers its metrics. The job names must be
// unique.
func New(q job.Querier, jobs []*job.Job, registry *prometheus.Registry, opts Options) *Exporter {
	e := &Exporter{
		querier:   q,
		jobs:      jobs,
		registry:  registry,
		timeout:   opts.QueryTimeout,
		slots:     make(chan struct{}, opts.MaxConcurrentQueries),
		logger:    opts.Logger,
		snapshots: map[string]*job.Snapshot{},
		owners:    map[string]string{},
		errors: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "bigquery_exporter_collect_errors_total",
			Help: "Failed collections of the job",
		}, []string{"job_name"}),
		duration: prometheus.NewGaugeVec(prometheus.GaugeOpts{
			Name: "bigquery_exporter_last_collect_duration_seconds",
			Help: "Duration of the last collection of the job",
		}, []string{"job_name"}),
		lastSuccess: prometheus.NewGaugeVec(prometheus.GaugeOpts{
			Name: "bigquery_exporter_last_success_timestamp_seconds",
			Help: "Unix time of the last successful collection of the job",
		}, []string{"job_name"}),
	}
	for _, j := range jobs {
		e.errors.WithLabelValues(j.Name)
	}
	registry.MustRegister(e.errors, e.duration, e.lastSuccess, snapshotCollector{e})
	return e
}

// Run collects the jobs until ctx is done, and returns when all of them have
// stopped.
func (e *Exporter) Run(ctx context.Context) {
	var wg sync.WaitGroup
	for _, j := range e.jobs {
		wg.Go(func() { e.runJob(ctx, j) })
	}
	wg.Wait()
}

func (e *Exporter) runJob(ctx context.Context, j *job.Job) {
	failures := 0
	next := time.Now() // the next regular run, retries don't move it
	for {
		err := e.collect(ctx, j)
		if ctx.Err() != nil {
			return
		}

		// Skip the runs that were missed while a slow query was running
		if late := time.Since(next); late >= 0 {
			next = next.Add(j.Period * (late/j.Period + 1))
		}
		wait := time.Until(next)
		if errors.Is(err, job.ErrQuery) {
			// Don't wait a whole day to retry a daily job
			wait = min(wait, retryDelay(failures, j.Period))
			failures++
		} else {
			failures = 0
		}

		timer := time.NewTimer(wait)
		select {
		case <-ctx.Done():
			timer.Stop()
			return
		case <-timer.C:
		}
	}
}

// retryDelay returns the delay after the given number of previous failures.
func retryDelay(failures int, period time.Duration) time.Duration {
	delay := firstRetry
	for range failures {
		if delay >= period {
			break
		}
		delay *= 2
	}
	return min(delay, period)
}

// collect runs one collection. When it fails, the previous result stays.
func (e *Exporter) collect(ctx context.Context, j *job.Job) error {
	select {
	case e.slots <- struct{}{}:
		defer func() { <-e.slots }()
	case <-ctx.Done():
		return ctx.Err()
	}

	logger := e.logger.With("job", j.Name)
	logger.Debug("Collection started", "query", j.Query)
	queryCtx, cancel := context.WithTimeout(ctx, e.timeout)
	defer cancel()

	start := time.Now()
	snap, err := j.Collect(queryCtx, e.querier)
	if err == nil {
		err = e.publish(j, snap)
	}
	duration := time.Since(start)
	if err != nil {
		if ctx.Err() != nil {
			return err // Shutdown, not a failure of the job
		}
		e.duration.WithLabelValues(j.Name).Set(duration.Seconds())
		e.errors.WithLabelValues(j.Name).Inc()
		logger.Error("Collection failed", "error", err, "duration", duration.String())
		return err
	}
	e.duration.WithLabelValues(j.Name).Set(duration.Seconds())
	e.lastSuccess.WithLabelValues(j.Name).SetToCurrentTime()
	logger.Info("Collection finished", "series", snap.Series(), "duration", duration.String())
	return nil
}

// publish replaces the snapshot of the job. A metric name belongs to the first
// job that exports it: the same series from two jobs would break the scrape.
func (e *Exporter) publish(j *job.Job, snap *job.Snapshot) error {
	e.mu.Lock()
	defer e.mu.Unlock()
	for _, name := range snap.MetricNames() {
		if owner, ok := e.owners[name]; ok && owner != j.Name {
			return fmt.Errorf("metric %s is already exported by job %q", name, owner)
		}
	}
	if old := e.snapshots[j.Name]; old != nil {
		for _, name := range old.MetricNames() {
			delete(e.owners, name)
		}
	}
	for _, name := range snap.MetricNames() {
		e.owners[name] = j.Name
	}
	e.snapshots[j.Name] = snap
	return nil
}

// snapshotCollector exports the snapshots. It describes no metrics, because
// their names are known only after the first query.
type snapshotCollector struct{ e *Exporter }

func (c snapshotCollector) Describe(chan<- *prometheus.Desc) {}

func (c snapshotCollector) Collect(ch chan<- prometheus.Metric) {
	c.e.mu.RLock()
	snapshots := make([]*job.Snapshot, 0, len(c.e.snapshots))
	for _, s := range c.e.snapshots {
		snapshots = append(snapshots, s)
	}
	c.e.mu.RUnlock()
	for _, s := range snapshots {
		s.Collect(ch)
	}
}

// Handler serves the metrics, the health endpoint and a landing page.
func (e *Exporter) Handler(metricsPath string) http.Handler {
	metrics := promhttp.InstrumentMetricHandler(e.registry, promhttp.HandlerFor(e.registry, promhttp.HandlerOpts{
		ErrorLog:      slog.NewLogLogger(e.logger.Handler(), slog.LevelError),
		ErrorHandling: promhttp.ContinueOnError,
	}))
	page := fmt.Sprintf(`<!doctype html>
<html><head><title>BigQuery exporter</title></head>
<body><h1>BigQuery exporter</h1><p><a href="%s">Metrics</a></p></body></html>
`, html.EscapeString(metricsPath))

	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case metricsPath:
			metrics.ServeHTTP(w, r)
		case config.HealthPath:
			w.Header().Set("Content-Type", "text/plain; charset=utf-8")
			_, _ = w.Write([]byte("ok\n"))
		case "/":
			w.Header().Set("Content-Type", "text/html; charset=utf-8")
			_, _ = w.Write([]byte(page))
		default:
			http.NotFound(w, r)
		}
	})
}
