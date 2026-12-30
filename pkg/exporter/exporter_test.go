package exporter

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"cloud.google.com/go/bigquery"
	"github.com/prometheus/client_golang/prometheus"
	dto "github.com/prometheus/client_model/go"
	"google.golang.org/api/iterator"

	"github.com/tentens-tech/bigquery-exporter/pkg/job"
)

// fakeRows implements job.Rows over an in-memory schema and row slice.
type fakeRows struct {
	schema    bigquery.Schema
	rows      [][]bigquery.Value
	idx       int
	err       error
	beforeEnd func()
}

func (r *fakeRows) Next(dst *[]bigquery.Value) error {
	if r.err != nil {
		return r.err
	}
	if r.idx >= len(r.rows) {
		if r.beforeEnd != nil {
			fn := r.beforeEnd
			r.beforeEnd = nil
			fn()
		}
		return iterator.Done
	}
	*dst = r.rows[r.idx]
	r.idx++
	return nil
}

func (r *fakeRows) Schema() bigquery.Schema { return r.schema }

type querierFunc func(ctx context.Context, sql string) (job.Rows, error)

func (f querierFunc) Query(ctx context.Context, sql string) (job.Rows, error) {
	return f(ctx, sql)
}

func discardLogger() *slog.Logger {
	return slog.New(slog.NewTextHandler(io.Discard, nil))
}

func newTestJob(name string, period time.Duration, labels []string) *job.Job {
	return &job.Job{
		ProjectID:   "example-project",
		Name:        name,
		Description: "test metric for " + name,
		Period:      period,
		Query:       "SELECT * FROM example_table WHERE job = '" + name + "'",
		Labels:      labels,
		Prefix:      job.GlobalPrefix,
		ValueType:   prometheus.GaugeValue,
	}
}

func singleMetricRows(col string, val int64) *fakeRows {
	return &fakeRows{
		schema: bigquery.Schema{{Name: col, Type: bigquery.IntegerFieldType}},
		rows:   [][]bigquery.Value{{val}},
	}
}

func labeledMetricRows(labelCol, metricCol string, data [][2]any) *fakeRows {
	rows := make([][]bigquery.Value, len(data))
	for i, d := range data {
		rows[i] = []bigquery.Value{d[0], d[1]}
	}
	return &fakeRows{
		schema: bigquery.Schema{
			{Name: labelCol, Type: bigquery.StringFieldType},
			{Name: metricCol, Type: bigquery.IntegerFieldType},
		},
		rows: rows,
	}
}

func metricValue(t *testing.T, m prometheus.Metric) float64 {
	t.Helper()
	var pb dto.Metric
	if err := m.Write(&pb); err != nil {
		t.Fatalf("Write() error = %v", err)
	}
	if pb.Counter != nil {
		return pb.Counter.GetValue()
	}
	if pb.Gauge != nil {
		return pb.Gauge.GetValue()
	}
	t.Fatalf("unsupported metric type in %v", &pb)
	return 0
}

func gatherMetrics(t *testing.T, reg *prometheus.Registry) map[string]*dto.MetricFamily {
	t.Helper()
	mfs, err := reg.Gather()
	if err != nil {
		t.Fatalf("Gather() error = %v", err)
	}
	out := make(map[string]*dto.MetricFamily, len(mfs))
	for _, mf := range mfs {
		out[mf.GetName()] = mf
	}
	return out
}

func metricValues(mf *dto.MetricFamily) map[string]float64 {
	if mf == nil {
		return nil
	}
	out := make(map[string]float64, len(mf.GetMetric()))
	for _, m := range mf.GetMetric() {
		var parts []string
		for _, lp := range m.GetLabel() {
			parts = append(parts, lp.GetName()+"="+lp.GetValue())
		}
		key := strings.Join(parts, ",")
		switch mf.GetType() {
		case dto.MetricType_COUNTER:
			out[key] = m.GetCounter().GetValue()
		case dto.MetricType_GAUGE:
			out[key] = m.GetGauge().GetValue()
		}
	}
	return out
}

func TestScheduleRunsImmediatelyThenOncePerPeriod(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const period = 5 * time.Minute
		start := time.Now()

		var mu sync.Mutex
		var callTimes []time.Duration
		q := querierFunc(func(_ context.Context, _ string) (job.Rows, error) {
			mu.Lock()
			callTimes = append(callTimes, time.Since(start))
			n := int64(len(callTimes))
			mu.Unlock()
			return singleMetricRows("items_count", n), nil
		})

		reg := prometheus.NewRegistry()
		j := newTestJob("orders", period, nil)
		exp := New(q, []*job.Job{j}, reg, Options{
			QueryTimeout:         time.Minute,
			MaxConcurrentQueries: 1,
			Logger:               discardLogger(),
		})

		ctx, cancel := context.WithCancel(t.Context())
		done := make(chan struct{})
		go func() {
			defer close(done)
			exp.Run(ctx)
		}()

		// First collection runs immediately.
		synctest.Wait()
		mu.Lock()
		got := slices.Clone(callTimes)
		mu.Unlock()
		if !slices.Equal(got, []time.Duration{0}) {
			t.Fatalf("after start: calls = %v, want [0s]", got)
		}

		// Just before the next period, no second query has run yet.
		time.Sleep(period - time.Nanosecond)
		synctest.Wait()
		mu.Lock()
		got = slices.Clone(callTimes)
		mu.Unlock()
		if len(got) != 1 {
			t.Fatalf("before period elapsed: calls = %v, want 1 call", got)
		}

		// Crossing the period triggers the second query; another full period triggers the third.
		time.Sleep(time.Nanosecond)
		synctest.Wait()
		time.Sleep(period)
		synctest.Wait()

		cancel()
		<-done

		want := []time.Duration{0, period, 2 * period}
		if !slices.Equal(callTimes, want) {
			t.Fatalf("call times = %v, want %v", callTimes, want)
		}
		mfs := gatherMetrics(t, reg)
		if got := metricValues(mfs["bq_items_count"])[""]; got != 3 {
			t.Fatalf("bq_items_count = %v, want 3", got)
		}
	})
}

func TestSlowCollectionDoesNotOverlapAndSkipsMissedRuns(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const period = 5 * time.Minute
		start := time.Now()

		var (
			mu        sync.Mutex
			callTimes []time.Duration
			inFlight  atomic.Int32
			overlaps  atomic.Int32
		)
		q := querierFunc(func(_ context.Context, _ string) (job.Rows, error) {
			if inFlight.Add(1) > 1 {
				overlaps.Add(1)
			}
			defer inFlight.Add(-1)

			mu.Lock()
			callTimes = append(callTimes, time.Since(start))
			callNum := len(callTimes)
			mu.Unlock()

			// First query takes 12m, spanning the 5m and 10m boundaries.
			if callNum == 1 {
				time.Sleep(12 * time.Minute)
			}
			return singleMetricRows("slow_metric", int64(callNum)), nil
		})

		reg := prometheus.NewRegistry()
		j := newTestJob("slow_job", period, nil)
		exp := New(q, []*job.Job{j}, reg, Options{
			QueryTimeout:         30 * time.Minute,
			MaxConcurrentQueries: 2,
			Logger:               discardLogger(),
		})

		ctx, cancel := context.WithCancel(t.Context())
		done := make(chan struct{})
		go func() {
			defer close(done)
			exp.Run(ctx)
		}()

		// Still only the first call right before 15m (the next aligned boundary after 12m).
		time.Sleep(15*time.Minute - time.Nanosecond)
		synctest.Wait()
		mu.Lock()
		got := slices.Clone(callTimes)
		mu.Unlock()
		if !slices.Equal(got, []time.Duration{0}) {
			t.Fatalf("before 15m: calls = %v, want [0s]", got)
		}

		// At 15m the second run fires; at 20m the third fires.
		time.Sleep(time.Nanosecond)
		synctest.Wait()
		time.Sleep(period)
		synctest.Wait()

		cancel()
		<-done

		if overlaps.Load() != 0 {
			t.Fatalf("detected %d overlapping runs", overlaps.Load())
		}
		want := []time.Duration{0, 15 * time.Minute, 20 * time.Minute}
		if !slices.Equal(callTimes, want) {
			t.Fatalf("call times = %v, want %v", callTimes, want)
		}
	})
}

func TestQueryFailureRetryBackoffCapAndRecovery(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const period = 6 * time.Minute
		start := time.Now()

		var (
			mu        sync.Mutex
			callTimes []time.Duration
		)
		// Fail calls 1..5, succeed on 6..7, then fail call 8 to confirm backoff resets.
		q := querierFunc(func(_ context.Context, _ string) (job.Rows, error) {
			mu.Lock()
			callTimes = append(callTimes, time.Since(start))
			callNum := len(callTimes)
			mu.Unlock()

			if callNum <= 5 || callNum == 8 {
				return nil, errors.New("temporary backend error")
			}
			return singleMetricRows("recovered_value", int64(callNum)), nil
		})

		reg := prometheus.NewRegistry()
		j := newTestJob("flaky", period, nil)
		exp := New(q, []*job.Job{j}, reg, Options{
			QueryTimeout:         time.Minute,
			MaxConcurrentQueries: 1,
			Logger:               discardLogger(),
		})

		ctx, cancel := context.WithCancel(t.Context())
		done := make(chan struct{})
		go func() {
			defer close(done)
			exp.Run(ctx)
		}()

		// Expected schedule:
		// 0m  (fail -> +1m)
		// 1m  (fail -> +2m)
		// 3m  (fail -> +4m would be 7m)
		// 6m  (fail -> the regular run comes before the retry)
		// 12m (fail -> the regular run again)
		// 18m (ok   -> +6m)
		// 24m (ok   -> +6m)
		// 30m (fail -> +1m, backoff reset)
		// 31m (ok   -> the regular run at 36m, not at 37m)
		// 36m (ok)
		time.Sleep(36 * time.Minute)
		synctest.Wait()

		cancel()
		<-done

		want := []time.Duration{
			0,
			1 * time.Minute,
			3 * time.Minute,
			6 * time.Minute,
			12 * time.Minute,
			18 * time.Minute,
			24 * time.Minute,
			30 * time.Minute,
			31 * time.Minute,
			36 * time.Minute,
		}
		if !slices.Equal(callTimes, want) {
			t.Fatalf("call times = %v, want %v", callTimes, want)
		}
		mfs := gatherMetrics(t, reg)
		if got := metricValues(mfs["bq_recovered_value"])[""]; got != 10 {
			t.Fatalf("bq_recovered_value = %v, want 10", got)
		}
		if got := metricValue(t, exp.errors.WithLabelValues("flaky")); got != 6 {
			t.Fatalf("collect_errors_total = %v, want 6", got)
		}
	})
}

func TestDataErrorIsNotRetriedEarly(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const period = 10 * time.Minute
		start := time.Now()

		var (
			mu        sync.Mutex
			callTimes []time.Duration
		)
		q := querierFunc(func(_ context.Context, _ string) (job.Rows, error) {
			mu.Lock()
			callTimes = append(callTimes, time.Since(start))
			mu.Unlock()
			// Missing required label column "env".
			return singleMetricRows("total", 42), nil
		})

		reg := prometheus.NewRegistry()
		j := newTestJob("bad_schema", period, []string{"env"})
		exp := New(q, []*job.Job{j}, reg, Options{
			QueryTimeout:         time.Minute,
			MaxConcurrentQueries: 1,
			Logger:               discardLogger(),
		})

		ctx, cancel := context.WithCancel(t.Context())
		done := make(chan struct{})
		go func() {
			defer close(done)
			exp.Run(ctx)
		}()

		// Still only one attempt just before the full period elapses.
		time.Sleep(period - time.Nanosecond)
		synctest.Wait()
		mu.Lock()
		got := slices.Clone(callTimes)
		mu.Unlock()
		if !slices.Equal(got, []time.Duration{0}) {
			t.Fatalf("before full period: calls = %v, want [0s]", got)
		}

		// Second attempt happens only at the regular period.
		time.Sleep(time.Nanosecond)
		synctest.Wait()

		cancel()
		<-done

		want := []time.Duration{0, period}
		if !slices.Equal(callTimes, want) {
			t.Fatalf("call times = %v, want %v", callTimes, want)
		}
		if got := metricValue(t, exp.errors.WithLabelValues("bad_schema")); got != 2 {
			t.Fatalf("collect_errors_total = %v, want 2", got)
		}
	})
}

func TestSnapshotRetentionRemovalAndGatherDuringCollection(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const period = 5 * time.Minute

		var call atomic.Int32
		thirdStarted := make(chan struct{})
		releaseThird := make(chan struct{})

		q := querierFunc(func(ctx context.Context, _ string) (job.Rows, error) {
			switch call.Add(1) {
			case 1:
				return labeledMetricRows("env", "active_users", [][2]any{
					{"prod", int64(10)},
					{"staging", int64(20)},
				}), nil
			case 2:
				return nil, errors.New("transient failure")
			default:
				rows := labeledMetricRows("env", "active_users", [][2]any{
					{"prod", int64(30)},
				})
				// Pause after the first row is consumed so Gather runs mid-collection.
				rows.beforeEnd = func() {
					close(thirdStarted)
					select {
					case <-releaseThird:
					case <-ctx.Done():
					}
				}
				return rows, nil
			}
		})

		reg := prometheus.NewRegistry()
		j := newTestJob("users", period, []string{"env"})
		exp := New(q, []*job.Job{j}, reg, Options{
			QueryTimeout:         time.Minute,
			MaxConcurrentQueries: 1,
			Logger:               discardLogger(),
		})

		ctx, cancel := context.WithCancel(t.Context())
		done := make(chan struct{})
		go func() {
			defer close(done)
			exp.Run(ctx)
		}()

		// 1) Initial successful collection exports both series.
		synctest.Wait()
		got := metricValues(gatherMetrics(t, reg)["bq_active_users"])
		if len(got) != 2 || got["env=prod"] != 10 || got["env=staging"] != 20 {
			t.Fatalf("after 1st collection: got %v, want prod=10 and staging=20", got)
		}

		// 2) Failed collection keeps the previous result intact.
		time.Sleep(period)
		synctest.Wait()
		got = metricValues(gatherMetrics(t, reg)["bq_active_users"])
		if len(got) != 2 || got["env=prod"] != 10 || got["env=staging"] != 20 {
			t.Fatalf("after failed collection: got %v, want previous series kept", got)
		}

		// 3) Retry starts after 1m and blocks mid-collection; gather sees complete old result.
		time.Sleep(time.Minute)
		<-thirdStarted
		synctest.Wait()

		got = metricValues(gatherMetrics(t, reg)["bq_active_users"])
		if len(got) != 2 || got["env=prod"] != 10 || got["env=staging"] != 20 {
			t.Fatalf("during 3rd collection: got %v, want complete old snapshot", got)
		}

		// Let 3rd collection finish: updated series replaces old and removed series is gone.
		close(releaseThird)
		synctest.Wait()

		got = metricValues(gatherMetrics(t, reg)["bq_active_users"])
		if len(got) != 1 || got["env=prod"] != 30 {
			t.Fatalf("after 3rd collection: got %v, want only prod=30", got)
		}

		cancel()
		<-done
	})
}

func TestQueryTimeoutCancelsStuckQueryAndCountsAsError(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const (
			timeout = 2 * time.Minute
			period  = 10 * time.Minute
		)

		var queryErr error
		var mu sync.Mutex
		q := querierFunc(func(ctx context.Context, _ string) (job.Rows, error) {
			<-ctx.Done()
			mu.Lock()
			queryErr = ctx.Err()
			mu.Unlock()
			return nil, ctx.Err()
		})

		reg := prometheus.NewRegistry()
		j := newTestJob("stuck", period, nil)
		exp := New(q, []*job.Job{j}, reg, Options{
			QueryTimeout:         timeout,
			MaxConcurrentQueries: 1,
			Logger:               discardLogger(),
		})

		ctx, cancel := context.WithCancel(t.Context())
		done := make(chan struct{})
		go func() {
			defer close(done)
			exp.Run(ctx)
		}()

		// Still running just before the timeout expires.
		time.Sleep(timeout - time.Nanosecond)
		synctest.Wait()
		if got := metricValue(t, exp.errors.WithLabelValues("stuck")); got != 0 {
			t.Fatalf("before timeout: errors = %v, want 0", got)
		}

		// Timeout fires and records an error with the 2m duration.
		time.Sleep(time.Nanosecond)
		synctest.Wait()

		cancel()
		<-done

		mu.Lock()
		gotErr := queryErr
		mu.Unlock()
		if !errors.Is(gotErr, context.DeadlineExceeded) {
			t.Fatalf("query ctx.Err() = %v, want context.DeadlineExceeded", gotErr)
		}
		if got := metricValue(t, exp.errors.WithLabelValues("stuck")); got != 1 {
			t.Fatalf("after timeout: errors = %v, want 1", got)
		}
		if got := metricValue(t, exp.duration.WithLabelValues("stuck")); got != timeout.Seconds() {
			t.Fatalf("last_collect_duration_seconds = %v, want %v", got, timeout.Seconds())
		}
		if _, ok := gatherMetrics(t, reg)["bigquery_exporter_last_success_timestamp_seconds"]; ok {
			t.Fatalf("last_success_timestamp_seconds should not be set after a timed-out query")
		}
	})
}

func TestMaxConcurrentQueriesRespected(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const (
			maxConcurrent = 2
			totalJobs     = 5
		)

		var (
			inFlight    atomic.Int32
			maxObserved atomic.Int32
			completed   atomic.Int32
		)
		release := make(chan struct{})

		q := querierFunc(func(ctx context.Context, _ string) (job.Rows, error) {
			cur := inFlight.Add(1)
			for {
				prev := maxObserved.Load()
				if cur <= prev || maxObserved.CompareAndSwap(prev, cur) {
					break
				}
			}
			defer inFlight.Add(-1)

			select {
			case <-release:
			case <-ctx.Done():
				return nil, ctx.Err()
			}
			n := completed.Add(1)
			return singleMetricRows("m_"+string(rune('a'+n-1)), int64(n)), nil
		})

		jobs := make([]*job.Job, totalJobs)
		for i := range jobs {
			jobs[i] = newTestJob("job_"+string(rune('a'+i)), time.Hour, nil)
		}

		reg := prometheus.NewRegistry()
		exp := New(q, jobs, reg, Options{
			QueryTimeout:         10 * time.Minute,
			MaxConcurrentQueries: maxConcurrent,
			Logger:               discardLogger(),
		})

		ctx, cancel := context.WithCancel(t.Context())
		done := make(chan struct{})
		go func() {
			defer close(done)
			exp.Run(ctx)
		}()

		synctest.Wait()
		if got := inFlight.Load(); got != maxConcurrent {
			t.Fatalf("inFlight = %d, want %d", got, maxConcurrent)
		}

		// Release each job one at a time and confirm concurrency never exceeds the cap.
		for i := range totalJobs {
			release <- struct{}{}
			synctest.Wait()
			if got := maxObserved.Load(); got > maxConcurrent {
				t.Fatalf("after release %d: maxObserved = %d, want <= %d", i+1, got, maxConcurrent)
			}
		}

		cancel()
		<-done

		if got := completed.Load(); got != totalJobs {
			t.Fatalf("completed = %d, want %d", got, totalJobs)
		}
		if got := maxObserved.Load(); got != maxConcurrent {
			t.Fatalf("maxObserved = %d, want %d", got, maxConcurrent)
		}
	})
}

func TestDuplicateMetricNameOwnershipAndHandover(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const period = 5 * time.Minute

		secondProceed1 := make(chan struct{})
		secondProceed2 := make(chan struct{})

		var firstCalls, secondCalls atomic.Int32
		q := querierFunc(func(ctx context.Context, sql string) (job.Rows, error) {
			if strings.Contains(sql, "'job_first'") {
				if firstCalls.Add(1) == 1 {
					return singleMetricRows("shared_count", 100), nil
				}
				// Second collection drops shared_count and exports other_count instead.
				return singleMetricRows("other_count", 50), nil
			}
			// job_second waits until job_first has finished each round.
			n := secondCalls.Add(1)
			gate := secondProceed1
			if n == 2 {
				gate = secondProceed2
			}
			select {
			case <-gate:
			case <-ctx.Done():
				return nil, ctx.Err()
			}
			return singleMetricRows("shared_count", 200), nil
		})

		var logBuf bytes.Buffer
		logger := slog.New(slog.NewJSONHandler(&logBuf, &slog.HandlerOptions{Level: slog.LevelError}))
		reg := prometheus.NewRegistry()
		jobs := []*job.Job{
			newTestJob("job_first", period, nil),
			newTestJob("job_second", period, nil),
		}
		exp := New(q, jobs, reg, Options{
			QueryTimeout:         time.Minute,
			MaxConcurrentQueries: 2,
			Logger:               logger,
		})
		handler := exp.Handler("/metrics")

		ctx, cancel := context.WithCancel(t.Context())
		done := make(chan struct{})
		go func() {
			defer close(done)
			exp.Run(ctx)
		}()

		// Let job_first claim bq_shared_count before job_second publishes.
		synctest.Wait()
		close(secondProceed1)
		synctest.Wait()

		if got := metricValue(t, exp.errors.WithLabelValues("job_first")); got != 0 {
			t.Fatalf("job_first errors = %v, want 0", got)
		}
		if got := metricValue(t, exp.errors.WithLabelValues("job_second")); got != 1 {
			t.Fatalf("job_second errors = %v, want 1", got)
		}

		// /metrics still succeeds and exports job_first's value.
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/metrics", nil))
		if rec.Code != http.StatusOK {
			t.Fatalf("GET /metrics status = %d, want 200", rec.Code)
		}
		body := rec.Body.String()
		if !strings.Contains(body, "bq_shared_count 100\n") {
			t.Fatalf("/metrics missing job_first value:\n%s", body)
		}
		if strings.Contains(body, "bq_shared_count 200") {
			t.Fatalf("/metrics unexpectedly contains job_second value:\n%s", body)
		}

		// Next period: job_first stops exporting bq_shared_count, then job_second takes it.
		time.Sleep(period)
		synctest.Wait()
		close(secondProceed2)
		synctest.Wait()

		if got := metricValue(t, exp.errors.WithLabelValues("job_second")); got != 1 {
			t.Fatalf("after handover: job_second errors = %v, want still 1", got)
		}

		rec = httptest.NewRecorder()
		handler.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/metrics", nil))
		if rec.Code != http.StatusOK {
			t.Fatalf("GET /metrics after handover status = %d, want 200", rec.Code)
		}
		body = rec.Body.String()
		if !strings.Contains(body, "bq_other_count 50\n") || !strings.Contains(body, "bq_shared_count 200\n") {
			t.Fatalf("/metrics after handover missing expected series:\n%s", body)
		}

		cancel()
		<-done

		if !strings.Contains(logBuf.String(), "bq_shared_count") || !strings.Contains(logBuf.String(), "job_first") {
			t.Fatalf("expected conflict error log, got: %s", logBuf.String())
		}
	})
}

func TestExporterInternalMetrics(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const period = 10 * time.Minute
		start := time.Now()

		var call atomic.Int32
		q := querierFunc(func(_ context.Context, _ string) (job.Rows, error) {
			if call.Add(1) == 1 {
				time.Sleep(3 * time.Second)
				return nil, errors.New("boom")
			}
			time.Sleep(5 * time.Second)
			return singleMetricRows("ok_metric", 1), nil
		})

		reg := prometheus.NewRegistry()
		j := newTestJob("billing", period, nil)
		exp := New(q, []*job.Job{j}, reg, Options{
			QueryTimeout:         time.Minute,
			MaxConcurrentQueries: 1,
			Logger:               discardLogger(),
		})

		// collect_errors_total is initialized to 0 before Run starts.
		mfs := gatherMetrics(t, reg)
		errVals := metricValues(mfs["bigquery_exporter_collect_errors_total"])
		if val, ok := errVals["job_name=billing"]; !ok || val != 0 {
			t.Fatalf("initial collect_errors_total = %v (ok=%v), want 0", val, ok)
		}
		if _, ok := mfs["bigquery_exporter_last_collect_duration_seconds"]; ok {
			t.Fatalf("last_collect_duration_seconds should not exist before first collection")
		}
		if _, ok := mfs["bigquery_exporter_last_success_timestamp_seconds"]; ok {
			t.Fatalf("last_success_timestamp_seconds should not exist before first success")
		}

		ctx, cancel := context.WithCancel(t.Context())
		done := make(chan struct{})
		go func() {
			defer close(done)
			exp.Run(ctx)
		}()

		// First collection fails after 3s.
		time.Sleep(3 * time.Second)
		synctest.Wait()

		mfs = gatherMetrics(t, reg)
		if got := metricValues(mfs["bigquery_exporter_collect_errors_total"])["job_name=billing"]; got != 1 {
			t.Fatalf("after failure: collect_errors_total = %v, want 1", got)
		}
		if got := metricValues(mfs["bigquery_exporter_last_collect_duration_seconds"])["job_name=billing"]; got != 3 {
			t.Fatalf("after failure: last_collect_duration_seconds = %v, want 3", got)
		}
		if _, ok := mfs["bigquery_exporter_last_success_timestamp_seconds"]; ok {
			t.Fatalf("after failure: last_success_timestamp_seconds should still be absent")
		}

		// Retry happens after 1m and succeeds after 5s (total elapsed 1m8s from start).
		time.Sleep(time.Minute + 5*time.Second)
		synctest.Wait()

		cancel()
		<-done

		mfs = gatherMetrics(t, reg)
		if got := metricValues(mfs["bigquery_exporter_collect_errors_total"])["job_name=billing"]; got != 1 {
			t.Fatalf("after success: collect_errors_total = %v, want 1", got)
		}
		if got := metricValues(mfs["bigquery_exporter_last_collect_duration_seconds"])["job_name=billing"]; got != 5 {
			t.Fatalf("after success: last_collect_duration_seconds = %v, want 5", got)
		}
		wantTS := float64(start.Add(time.Minute+8*time.Second).UnixNano()) / 1e9
		if got := metricValues(mfs["bigquery_exporter_last_success_timestamp_seconds"])["job_name=billing"]; got != wantTS {
			t.Fatalf("last_success_timestamp_seconds = %v, want %v", got, wantTS)
		}
	})
}

func TestCancelStopsRunWithoutErrorOrGoroutineLeak(t *testing.T) {
	// synctest.Test fails if any goroutine spawned in the bubble is still running
	// when the test returns, verifying there are no goroutine leaks.
	synctest.Test(t, func(t *testing.T) {
		inQuery := make(chan struct{})
		q := querierFunc(func(ctx context.Context, sql string) (job.Rows, error) {
			if strings.Contains(sql, "'fast_idle'") {
				return singleMetricRows("idle_val", 1), nil
			}
			select {
			case inQuery <- struct{}{}:
			default:
			}
			<-ctx.Done()
			return nil, ctx.Err()
		})

		var logBuf bytes.Buffer
		logger := slog.New(slog.NewJSONHandler(&logBuf, &slog.HandlerOptions{Level: slog.LevelError}))
		reg := prometheus.NewRegistry()
		// MaxConcurrentQueries=1 with two blocking jobs exercises both in-flight
		// query cancellation and slot-wait cancellation, plus an idle timer job.
		jobs := []*job.Job{
			newTestJob("blocking_a", 10*time.Minute, nil),
			newTestJob("blocking_b", 10*time.Minute, nil),
			newTestJob("fast_idle", 10*time.Minute, nil),
		}
		exp := New(q, jobs, reg, Options{
			QueryTimeout:         time.Hour,
			MaxConcurrentQueries: 1,
			Logger:               logger,
		})

		ctx, cancel := context.WithCancel(t.Context())
		done := make(chan struct{})
		go func() {
			defer close(done)
			exp.Run(ctx)
		}()

		<-inQuery
		synctest.Wait()

		cancel()
		<-done

		for _, j := range jobs {
			if got := metricValue(t, exp.errors.WithLabelValues(j.Name)); got != 0 {
				t.Fatalf("job %s errors after cancel = %v, want 0", j.Name, got)
			}
		}
		if logBuf.Len() != 0 {
			t.Fatalf("unexpected error logs on shutdown: %s", logBuf.String())
		}
	})
}

func TestLoggingSQLOnlyAtDebugAndErrorIncludesJobAndCause(t *testing.T) {
	const testSQL = "SELECT region, COUNT(*) AS orders FROM example_dataset.orders GROUP BY region"
	const errCause = "quota exceeded on example-project"

	runOnce := func(t *testing.T, level slog.Level, fail bool) []map[string]any {
		t.Helper()
		var buf bytes.Buffer
		synctest.Test(t, func(t *testing.T) {
			q := querierFunc(func(_ context.Context, _ string) (job.Rows, error) {
				if fail {
					return nil, errors.New(errCause)
				}
				return singleMetricRows("orders", 7), nil
			})
			j := newTestJob("daily_orders", time.Hour, nil)
			j.Query = testSQL
			logger := slog.New(slog.NewJSONHandler(&buf, &slog.HandlerOptions{Level: level}))
			exp := New(q, []*job.Job{j}, prometheus.NewRegistry(), Options{
				QueryTimeout:         time.Minute,
				MaxConcurrentQueries: 1,
				Logger:               logger,
			})

			ctx, cancel := context.WithCancel(t.Context())
			done := make(chan struct{})
			go func() {
				defer close(done)
				exp.Run(ctx)
			}()
			synctest.Wait()
			cancel()
			<-done
		})

		var records []map[string]any
		for line := range strings.SplitSeq(strings.TrimSpace(buf.String()), "\n") {
			if line == "" {
				continue
			}
			var rec map[string]any
			if err := json.Unmarshal([]byte(line), &rec); err != nil {
				t.Fatalf("invalid JSON log %q: %v", line, err)
			}
			records = append(records, rec)
		}
		return records
	}

	t.Run("info hides SQL and logs error job and cause", func(t *testing.T) {
		okLogs := runOnce(t, slog.LevelInfo, false)
		for _, rec := range okLogs {
			if _, hasQuery := rec["query"]; hasQuery {
				t.Fatalf("SQL logged at info level: %v", rec)
			}
		}

		errLogs := runOnce(t, slog.LevelInfo, true)
		var foundErr bool
		for _, rec := range errLogs {
			if _, hasQuery := rec["query"]; hasQuery {
				t.Fatalf("SQL logged at info level on error: %v", rec)
			}
			if rec["level"] == "ERROR" {
				foundErr = true
				if rec["job"] != "daily_orders" {
					t.Errorf("error log job = %v, want daily_orders", rec["job"])
				}
				errStr, _ := rec["error"].(string)
				if !strings.Contains(errStr, errCause) {
					t.Errorf("error log error = %q, want substring %q", errStr, errCause)
				}
			}
		}
		if !foundErr {
			t.Fatalf("no ERROR log record found in %v", errLogs)
		}
	})

	t.Run("debug logs SQL", func(t *testing.T) {
		debugLogs := runOnce(t, slog.LevelDebug, false)
		var foundSQL bool
		for _, rec := range debugLogs {
			if rec["level"] == "DEBUG" && rec["query"] == testSQL && rec["job"] == "daily_orders" {
				foundSQL = true
			}
		}
		if !foundSQL {
			t.Fatalf("expected DEBUG log with SQL %q, got %v", testSQL, debugLogs)
		}
	})
}

func TestHandler(t *testing.T) {
	newHandler := func(metricsPath string) http.Handler {
		reg := prometheus.NewRegistry()
		exp := New(nil, []*job.Job{newTestJob("sample", time.Minute, nil)}, reg, Options{
			QueryTimeout:         time.Minute,
			MaxConcurrentQueries: 1,
			Logger:               discardLogger(),
		})
		return exp.Handler(metricsPath)
	}

	t.Run("default metrics path", func(t *testing.T) {
		h := newHandler("/metrics")

		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/metrics", nil))
		if rec.Code != http.StatusOK {
			t.Fatalf("GET /metrics = %d, want 200", rec.Code)
		}
		if !strings.Contains(rec.Body.String(), `bigquery_exporter_collect_errors_total{job_name="sample"} 0`) {
			t.Fatalf("GET /metrics missing expected metric:\n%s", rec.Body.String())
		}

		rec = httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/health", nil))
		if rec.Code != http.StatusOK || rec.Body.String() != "ok\n" {
			t.Fatalf("GET /health = %d %q, want 200 \"ok\\n\"", rec.Code, rec.Body.String())
		}
		if ct := rec.Header().Get("Content-Type"); !strings.HasPrefix(ct, "text/plain") {
			t.Fatalf("GET /health Content-Type = %q, want text/plain", ct)
		}

		rec = httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/", nil))
		if rec.Code != http.StatusOK {
			t.Fatalf("GET / = %d, want 200", rec.Code)
		}
		if ct := rec.Header().Get("Content-Type"); !strings.HasPrefix(ct, "text/html") {
			t.Fatalf("GET / Content-Type = %q, want text/html", ct)
		}
		if !strings.Contains(rec.Body.String(), `<a href="/metrics">Metrics</a>`) {
			t.Fatalf("GET / body missing metrics link:\n%s", rec.Body.String())
		}

		rec = httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/does-not-exist", nil))
		if rec.Code != http.StatusNotFound {
			t.Fatalf("GET /does-not-exist = %d, want 404", rec.Code)
		}
	})

	t.Run("custom metrics path", func(t *testing.T) {
		h := newHandler("/custom/prom")

		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/custom/prom", nil))
		if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "bigquery_exporter_collect_errors_total") {
			t.Fatalf("GET /custom/prom = %d, body:\n%s", rec.Code, rec.Body.String())
		}

		rec = httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/metrics", nil))
		if rec.Code != http.StatusNotFound {
			t.Fatalf("GET /metrics on custom path = %d, want 404", rec.Code)
		}

		rec = httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/", nil))
		if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `<a href="/custom/prom">Metrics</a>`) {
			t.Fatalf("GET / with custom path = %d, body:\n%s", rec.Code, rec.Body.String())
		}
	})

	t.Run("HTML escaping of metrics path", func(t *testing.T) {
		h := newHandler(`/m"<script>&x`)

		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/", nil))
		if rec.Code != http.StatusOK {
			t.Fatalf("GET / = %d, want 200", rec.Code)
		}
		body := rec.Body.String()
		if strings.Contains(body, "<script>") {
			t.Fatalf("landing page did not escape metrics path:\n%s", body)
		}
		if !strings.Contains(body, `href="/m&#34;&lt;script&gt;&amp;x"`) {
			t.Fatalf("landing page missing escaped href:\n%s", body)
		}
	})

	t.Run("METRICS_PATH=/ serves metrics at root", func(t *testing.T) {
		h := newHandler("/")

		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/", nil))
		if rec.Code != http.StatusOK {
			t.Fatalf("GET / = %d, want 200", rec.Code)
		}
		body := rec.Body.String()
		if !strings.Contains(body, "bigquery_exporter_collect_errors_total") {
			t.Fatalf("GET / did not serve metrics:\n%s", body)
		}
		if strings.Contains(body, "<!doctype html>") {
			t.Fatalf("GET / served landing page instead of metrics:\n%s", body)
		}

		rec = httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/health", nil))
		if rec.Code != http.StatusOK || rec.Body.String() != "ok\n" {
			t.Fatalf("GET /health = %d %q, want 200 \"ok\\n\"", rec.Code, rec.Body.String())
		}

		rec = httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/metrics", nil))
		if rec.Code != http.StatusNotFound {
			t.Fatalf("GET /metrics = %d, want 404", rec.Code)
		}
	})
}
