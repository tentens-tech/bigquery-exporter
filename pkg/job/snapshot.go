package job

import (
	"github.com/prometheus/client_golang/prometheus"
	dto "github.com/prometheus/client_model/go"
)

// Snapshot is the immutable result of one collection. It keeps the values in
// flat slices and builds the Prometheus metrics on a scrape: a ready-made
// metric per series takes many times more memory.
type Snapshot struct {
	valueType  prometheus.ValueType
	names      []string
	descs      []*prometheus.Desc
	labelCount int
	rows       int
	labels     []string // rows * labelCount
	samples    []sample // rows * len(names)
}

// sample is a value of a series, ok is false when the value is NULL.
type sample struct {
	value float64
	ok    bool
}

// MetricNames returns the names of the metrics, also of those without series.
func (s *Snapshot) MetricNames() []string { return s.names }

// Series returns the number of series.
func (s *Snapshot) Series() int {
	n := 0
	for _, smp := range s.samples {
		if smp.ok {
			n++
		}
	}
	return n
}

// Collect sends the metrics of the snapshot to ch.
func (s *Snapshot) Collect(ch chan<- prometheus.Metric) {
	for row := range s.rows {
		labels := s.labels[row*s.labelCount : (row+1)*s.labelCount]
		// The metrics of a row have the same labels and share them
		pairs := prometheus.MakeLabelPairs(s.descs[0], labels)
		for i, desc := range s.descs {
			if smp := s.samples[row*len(s.descs)+i]; smp.ok {
				ch <- &metric{desc: desc, labels: pairs, value: smp.value, valueType: s.valueType}
			}
		}
	}
}

// metric is one series of a snapshot.
type metric struct {
	desc      *prometheus.Desc
	labels    []*dto.LabelPair
	value     float64
	valueType prometheus.ValueType
}

func (m *metric) Desc() *prometheus.Desc { return m.desc }

func (m *metric) Write(out *dto.Metric) error {
	out.Label = m.labels
	if m.valueType == prometheus.CounterValue {
		out.Counter = &dto.Counter{Value: &m.value}
	} else {
		out.Gauge = &dto.Gauge{Value: &m.value}
	}
	return nil
}
