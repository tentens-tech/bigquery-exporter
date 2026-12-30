package job

import (
	"context"
	"errors"
	"fmt"
	"math"
	"slices"
	"strconv"
	"strings"

	"cloud.google.com/go/bigquery"
	"github.com/prometheus/client_golang/prometheus"
	"google.golang.org/api/iterator"
)

// Rows is the result of a query.
type Rows interface {
	// Next reads the next row into dst and returns iterator.Done after the
	// last one. The values are in the order of the schema, NULL is nil.
	Next(dst *[]bigquery.Value) error
	// Schema is available after the first call of Next, even without rows.
	Schema() bigquery.Schema
}

// Querier runs queries.
type Querier interface {
	Query(ctx context.Context, sql string) (Rows, error)
}

// ErrQuery is returned by Collect when BigQuery fails to run a query or to
// return its rows. Other errors mean that the result can't be exported, and
// running the same query again soon would only cost money.
var ErrQuery = errors.New("query failed")

// Collect runs the query of the job and returns its complete result. There is
// no partial result: any error means no snapshot.
func (j *Job) Collect(ctx context.Context, q Querier) (*Snapshot, error) {
	rows, err := q.Query(ctx, j.Query)
	if err != nil {
		return nil, fmt.Errorf("%w: %w", ErrQuery, err)
	}

	var row []bigquery.Value
	err = rows.Next(&row)
	if err != nil && !errors.Is(err, iterator.Done) {
		return nil, fmt.Errorf("%w: %w", ErrQuery, err)
	}
	b, schemaErr := j.newBuilder(rows.Schema())
	if schemaErr != nil {
		return nil, schemaErr
	}
	for !errors.Is(err, iterator.Done) {
		if err != nil {
			return nil, fmt.Errorf("%w: read rows: %w", ErrQuery, err)
		}
		if err := b.add(row); err != nil {
			return nil, err
		}
		err = rows.Next(&row)
	}
	return b.snapshot(), nil
}

// builder builds a snapshot row by row.
type builder struct {
	job *Job
	// Column positions of the labels, in the order of job.Labels, and of the
	// metrics, in the order of the snapshot metrics.
	labelCols  []int
	metricCols []int
	columns    int
	snap       *Snapshot

	index   map[string]int    // label values to row
	strings map[string]string // repeated label values share memory
	key     strings.Builder
}

func (j *Job) newBuilder(schema bigquery.Schema) (*builder, error) {
	b := &builder{
		job:     j,
		columns: len(schema),
		snap:    &Snapshot{valueType: j.ValueType, labelCount: len(j.Labels)},
		index:   map[string]int{},
		strings: map[string]string{},
	}
	cols := make(map[string]int, len(schema))
	for i, f := range schema {
		if _, ok := cols[f.Name]; ok {
			return nil, fmt.Errorf("the query returns column %q twice", f.Name)
		}
		cols[f.Name] = i
	}
	for _, l := range j.Labels {
		i, ok := cols[l]
		if !ok {
			return nil, fmt.Errorf("the query doesn't return label column %q", l)
		}
		if schema[i].Type == bigquery.RecordFieldType {
			return nil, fmt.Errorf("label column %q is a STRUCT", l)
		}
		b.labelCols = append(b.labelCols, i)
	}
	for i, f := range schema {
		if slices.Contains(j.Labels, f.Name) {
			continue
		}
		name := j.Prefix + f.Name
		if !metricNameRE.MatchString(name) {
			return nil, fmt.Errorf("column %q doesn't make a valid metric name", f.Name)
		}
		b.metricCols = append(b.metricCols, i)
		b.snap.names = append(b.snap.names, name)
		b.snap.descs = append(b.snap.descs, prometheus.NewDesc(name, j.Description, j.Labels, nil))
	}
	if len(b.metricCols) == 0 {
		return nil, errors.New("the query returns no metric columns, every column is a label")
	}
	return b, nil
}

// add adds a row. Rows with the same labels are merged: the last value of a
// gauge wins, counters are summed, and NULL removes the value.
func (b *builder) add(row []bigquery.Value) error {
	if len(row) != b.columns {
		return fmt.Errorf("a row has %d values, the schema has %d columns", len(row), b.columns)
	}

	b.key.Reset()
	labels := make([]string, len(b.labelCols))
	for i, col := range b.labelCols {
		v := labelValue(row[col])
		if s, ok := b.strings[v]; ok {
			v = s
		} else {
			b.strings[v] = v
		}
		labels[i] = v
		b.key.WriteString(strconv.Itoa(len(v)))
		b.key.WriteByte(':')
		b.key.WriteString(v)
	}

	s := b.snap
	n, seen := b.index[b.key.String()]
	if !seen {
		n = len(b.index)
		b.index[b.key.String()] = n
		s.labels = append(s.labels, labels...)
		for range b.metricCols {
			s.samples = append(s.samples, sample{})
		}
	}

	for i, col := range b.metricCols {
		smp := &s.samples[n*len(b.metricCols)+i]
		if row[col] == nil {
			*smp = sample{}
			continue
		}
		v, err := metricValue(row[col])
		if err != nil {
			return fmt.Errorf("metric %s: %w", s.names[i], err)
		}
		if b.job.ValueType == prometheus.CounterValue {
			if v < 0 || math.IsNaN(v) {
				return fmt.Errorf("metric %s: a counter can't be negative or NaN", s.names[i])
			}
			v += smp.value
		}
		*smp = sample{value: v, ok: true}
	}
	return nil
}

func (b *builder) snapshot() *Snapshot {
	b.snap.rows = len(b.index)
	b.snap.labels = slices.Clip(b.snap.labels)
	b.snap.samples = slices.Clip(b.snap.samples)
	return b.snap
}
