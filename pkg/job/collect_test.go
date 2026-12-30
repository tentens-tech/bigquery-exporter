package job

import (
	"context"
	"errors"
	"math"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"

	"cloud.google.com/go/bigquery"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promhttp"
	"google.golang.org/api/iterator"
)

// fakeQuerier returns the same result for every query.
type fakeQuerier struct {
	schema  bigquery.Schema
	rows    [][]bigquery.Value
	err     error // returned by Query
	rowErr  error // returned by Next instead of row rowErrN
	rowErrN int
}

func (q *fakeQuerier) Query(context.Context, string) (Rows, error) {
	if q.err != nil {
		return nil, q.err
	}
	return &fakeRows{q: q}, nil
}

type fakeRows struct {
	q      *fakeQuerier
	n      int
	called bool
}

func (r *fakeRows) Next(dst *[]bigquery.Value) error {
	r.called = true
	if r.q.rowErr != nil && r.n == r.q.rowErrN {
		return r.q.rowErr
	}
	if r.n == len(r.q.rows) {
		return iterator.Done
	}
	// Reuse dst, so that a row kept by the caller would be noticed
	*dst = append((*dst)[:0], r.q.rows[r.n]...)
	r.n++
	return nil
}

func (r *fakeRows) Schema() bigquery.Schema {
	if !r.called {
		return nil
	}
	return r.q.schema
}

// columns makes a schema. The type of a column only matters for STRUCT.
func columns(names ...string) bigquery.Schema {
	var s bigquery.Schema
	for _, n := range names {
		s = append(s, &bigquery.FieldSchema{Name: n, Type: bigquery.StringFieldType})
	}
	return s
}

func testJob(valueType prometheus.ValueType, labels ...string) *Job {
	return &Job{
		ProjectID:   "example-project",
		Name:        "orders",
		Description: "Orders",
		Query:       "SELECT 1",
		Labels:      labels,
		Prefix:      "bq_shop_",
		ValueType:   valueType,
	}
}

// uncheckedCollector describes nothing, like the collector of the exporter.
type uncheckedCollector struct{ s *Snapshot }

func (uncheckedCollector) Describe(chan<- *prometheus.Desc)      {}
func (c uncheckedCollector) Collect(ch chan<- prometheus.Metric) { c.s.Collect(ch) }

// scrape returns the snapshot in the text format.
func scrape(t *testing.T, s *Snapshot) string {
	t.Helper()
	reg := prometheus.NewRegistry()
	reg.MustRegister(uncheckedCollector{s})
	rec := httptest.NewRecorder()
	promhttp.HandlerFor(reg, promhttp.HandlerOpts{}).
		ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/metrics", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("scrape failed: %s", rec.Body)
	}
	return rec.Body.String()
}

func TestCollect(t *testing.T) {
	const (
		gauge   = prometheus.GaugeValue
		counter = prometheus.CounterValue
	)
	type rows = [][]bigquery.Value
	tests := []struct {
		name   string
		job    *Job
		schema bigquery.Schema
		rows   rows
		series int
		want   string
	}{
		{
			name:   "gauge",
			job:    testJob(gauge, "country"),
			schema: columns("total", "country", "amount"),
			rows:   rows{{int64(3), "DE", 1.5}, {int64(4), "FR", 2.5}},
			series: 4,
			want: `# HELP bq_shop_amount Orders
# TYPE bq_shop_amount gauge
bq_shop_amount{country="DE"} 1.5
bq_shop_amount{country="FR"} 2.5
# HELP bq_shop_total Orders
# TYPE bq_shop_total gauge
bq_shop_total{country="DE"} 3
bq_shop_total{country="FR"} 4
`,
		},
		{
			name:   "counter",
			job:    testJob(counter, "country"),
			schema: columns("country", "total"),
			rows:   rows{{"DE", int64(3)}},
			series: 1,
			want: `# HELP bq_shop_total Orders
# TYPE bq_shop_total counter
bq_shop_total{country="DE"} 3
`,
		},
		{
			name:   "labels in another order than the columns",
			job:    testJob(gauge, "zone", "area"),
			schema: columns("area", "total", "zone"),
			rows:   rows{{"a", int64(1), "z"}},
			series: 1,
			want: `# HELP bq_shop_total Orders
# TYPE bq_shop_total gauge
bq_shop_total{area="a",zone="z"} 1
`,
		},
		{
			name:   "no labels",
			job:    testJob(gauge),
			schema: columns("total"),
			rows:   rows{{int64(7)}},
			series: 1,
			want: `# HELP bq_shop_total Orders
# TYPE bq_shop_total gauge
bq_shop_total 7
`,
		},
		{
			name:   "no labels, the last row wins",
			job:    testJob(gauge),
			schema: columns("total"),
			rows:   rows{{int64(7)}, {int64(8)}},
			series: 1,
			want: `# HELP bq_shop_total Orders
# TYPE bq_shop_total gauge
bq_shop_total 8
`,
		},
		{
			name:   "NULL leaves out one series",
			job:    testJob(gauge, "country"),
			schema: columns("country", "total", "amount"),
			rows:   rows{{"DE", nil, 1.5}, {"FR", int64(4), 2.5}},
			series: 3,
			want: `# HELP bq_shop_amount Orders
# TYPE bq_shop_amount gauge
bq_shop_amount{country="DE"} 1.5
bq_shop_amount{country="FR"} 2.5
# HELP bq_shop_total Orders
# TYPE bq_shop_total gauge
bq_shop_total{country="FR"} 4
`,
		},
		{
			name:   "NULL and invalid UTF-8 labels",
			job:    testJob(gauge, "country"),
			schema: columns("country", "total"),
			rows:   rows{{nil, int64(1)}, {"\xff", int64(2)}},
			series: 2,
			want: `# HELP bq_shop_total Orders
# TYPE bq_shop_total gauge
bq_shop_total{country="<nil>"} 1
bq_shop_total{country="` + "\uFFFD" + `"} 2
`,
		},
		{
			name:   "zero rows",
			job:    testJob(gauge, "country"),
			schema: columns("country", "total"),
		},
		{
			name:   "repeated gauge, the last value wins",
			job:    testJob(gauge, "country"),
			schema: columns("country", "total"),
			rows:   rows{{"DE", int64(3)}, {"FR", int64(1)}, {"DE", int64(2)}},
			series: 2,
			want: `# HELP bq_shop_total Orders
# TYPE bq_shop_total gauge
bq_shop_total{country="DE"} 2
bq_shop_total{country="FR"} 1
`,
		},
		{
			name:   "repeated counter is summed",
			job:    testJob(counter, "country"),
			schema: columns("country", "total"),
			rows:   rows{{"DE", int64(3)}, {"FR", int64(1)}, {"DE", int64(2)}},
			series: 2,
			want: `# HELP bq_shop_total Orders
# TYPE bq_shop_total counter
bq_shop_total{country="DE"} 5
bq_shop_total{country="FR"} 1
`,
		},
		{
			name:   "NULL removes an earlier gauge",
			job:    testJob(gauge, "country"),
			schema: columns("country", "total"),
			rows:   rows{{"DE", int64(3)}, {"DE", nil}},
		},
		{
			name:   "NULL restarts the sum of a counter",
			job:    testJob(counter, "country"),
			schema: columns("country", "total"),
			rows:   rows{{"DE", int64(3)}, {"DE", nil}, {"DE", int64(2)}},
			series: 1,
			want: `# HELP bq_shop_total Orders
# TYPE bq_shop_total counter
bq_shop_total{country="DE"} 2
`,
		},
		{
			name:   "similar label sets stay apart",
			job:    testJob(counter, "x", "y"),
			schema: columns("x", "y", "total"),
			rows: rows{
				{"a", "bc", int64(1)}, {"ab", "c", int64(2)},
				{"", "1:a", int64(3)}, {"1:a", "", int64(4)},
			},
			series: 4,
			want: `# HELP bq_shop_total Orders
# TYPE bq_shop_total counter
bq_shop_total{x="",y="1:a"} 3
bq_shop_total{x="1:a",y=""} 4
bq_shop_total{x="a",y="bc"} 1
bq_shop_total{x="ab",y="c"} 2
`,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			s, err := tt.job.Collect(t.Context(), &fakeQuerier{schema: tt.schema, rows: tt.rows})
			if err != nil {
				t.Fatal(err)
			}
			if s.Series() != tt.series {
				t.Errorf("got %d series, want %d", s.Series(), tt.series)
			}
			if got := scrape(t, s); got != tt.want {
				t.Errorf("got:\n%s\nwant:\n%s", got, tt.want)
			}
		})
	}
}

func TestCollectMetricNames(t *testing.T) {
	s, err := testJob(prometheus.GaugeValue, "country").
		Collect(t.Context(), &fakeQuerier{schema: columns("total", "country", "amount")})
	if err != nil {
		t.Fatal(err)
	}
	// The names are known even without rows
	if got, want := s.MetricNames(), []string{"bq_shop_total", "bq_shop_amount"}; !slices.Equal(got, want) {
		t.Errorf("got %v, want %v", got, want)
	}
}

func TestCollectDataErrors(t *testing.T) {
	structLabel := columns("country", "total")
	structLabel[0].Type = bigquery.RecordFieldType

	type rows = [][]bigquery.Value
	tests := []struct {
		name      string
		valueType prometheus.ValueType
		schema    bigquery.Schema
		rows      rows
		want      string
	}{
		{"missing label column", prometheus.GaugeValue, columns("total"), nil, `doesn't return label column "country"`},
		{"duplicate column", prometheus.GaugeValue, columns("country", "total", "total"), nil, `column "total" twice`},
		{"only label columns", prometheus.GaugeValue, columns("country"), nil, "no metric columns"},
		{"invalid column name", prometheus.GaugeValue, columns("country", "total-eur"), nil, `column "total-eur"`},
		{"STRUCT label", prometheus.GaugeValue, structLabel, nil, `label column "country" is a STRUCT`},
		{"negative counter", prometheus.CounterValue, columns("country", "total"), rows{{"DE", int64(-987)}}, "metric bq_shop_total: a counter can't be negative"},
		{"NaN counter", prometheus.CounterValue, columns("country", "total"), rows{{"DE", math.NaN()}}, "metric bq_shop_total: a counter can't be negative or NaN"},
		{"text metric", prometheus.GaugeValue, columns("country", "total"), rows{{"DE", "s3cret"}}, "metric bq_shop_total: a STRING value"},
		{"error after a valid row", prometheus.GaugeValue, columns("country", "total"), rows{{"DE", int64(1)}, {"FR", []byte("s3cret")}}, "metric bq_shop_total: a value of type"},
		{"short row", prometheus.GaugeValue, columns("country", "total"), rows{{"DE"}}, "a row has 1 values"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			s, err := testJob(tt.valueType, "country").
				Collect(t.Context(), &fakeQuerier{schema: tt.schema, rows: tt.rows})
			if err == nil {
				t.Fatal("want an error")
			}
			if s != nil {
				t.Error("got a snapshot together with an error")
			}
			if errors.Is(err, ErrQuery) {
				t.Errorf("error %q wraps ErrQuery", err)
			}
			if !strings.Contains(err.Error(), tt.want) {
				t.Errorf("error %q doesn't contain %q", err, tt.want)
			}
			for _, value := range []string{"s3cret", "987"} {
				if strings.Contains(err.Error(), value) {
					t.Errorf("error %q contains the value", err)
				}
			}
		})
	}
}

func TestCollectQueryErrors(t *testing.T) {
	cause := errors.New("backend is down")
	schema := columns("country", "total")
	rows := [][]bigquery.Value{{"DE", int64(1)}, {"FR", int64(2)}}
	tests := map[string]*fakeQuerier{
		"query":          {err: cause},
		"first row":      {schema: schema, rows: rows, rowErr: cause, rowErrN: 0},
		"middle row":     {schema: schema, rows: rows, rowErr: cause, rowErrN: 1},
		"after the last": {schema: schema, rows: rows, rowErr: cause, rowErrN: 2},
	}
	for name, q := range tests {
		t.Run(name, func(t *testing.T) {
			s, err := testJob(prometheus.GaugeValue, "country").Collect(t.Context(), q)
			if s != nil {
				t.Error("got a partial snapshot")
			}
			if !errors.Is(err, ErrQuery) || !errors.Is(err, cause) {
				t.Errorf("error %v doesn't wrap ErrQuery and its cause", err)
			}
		})
	}
}

// Run with -race: scrapes and collections of one job may overlap.
func TestSnapshotConcurrentCollect(t *testing.T) {
	j := testJob(prometheus.GaugeValue, "zone", "area")
	q := &fakeQuerier{
		schema: columns("area", "zone", "total", "amount"),
		rows:   [][]bigquery.Value{{"a", "z", int64(1), 1.5}, {"b", "z", nil, 2.5}, {"c", "y", int64(3), nil}},
	}
	s, err := j.Collect(t.Context(), q)
	if err != nil {
		t.Fatal(err)
	}
	reg := prometheus.NewRegistry()
	reg.MustRegister(uncheckedCollector{s})

	var wg sync.WaitGroup
	for range 16 {
		wg.Go(func() {
			for range 20 {
				families, err := reg.Gather()
				if err != nil {
					t.Error(err)
					return
				}
				n := 0
				for _, f := range families {
					n += len(f.GetMetric())
				}
				if n != s.Series() {
					t.Errorf("gathered %d series, want %d", n, s.Series())
				}
			}
		})
		wg.Go(func() {
			if _, err := j.Collect(t.Context(), q); err != nil {
				t.Error(err)
			}
		})
	}
	wg.Wait()
}
