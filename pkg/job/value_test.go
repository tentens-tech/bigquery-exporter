package job

import (
	"math"
	"math/big"
	"strings"
	"testing"
	"time"

	"cloud.google.com/go/bigquery"
)

func TestMetricValue(t *testing.T) {
	tests := []struct {
		name string
		in   bigquery.Value
		want float64
	}{
		{"INT64", int64(-42), -42},
		{"FLOAT64", 1.25, 1.25},
		{"FLOAT64 NaN", math.NaN(), math.NaN()},
		{"FLOAT64 +Inf", math.Inf(1), math.Inf(1)},
		{"FLOAT64 -Inf", math.Inf(-1), math.Inf(-1)},
		{"NUMERIC fraction", big.NewRat(5, 2), 2.5},
		{"NUMERIC integer", big.NewRat(10, 1), 10},
		{"BOOL true", true, 1},
		{"BOOL false", false, 0},
		{"TIMESTAMP", time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC), 1767225600},
		{"TIMESTAMP with a fraction", time.UnixMicro(1_500_000), 1.5},
		{"TIMESTAMP before 1970", time.UnixMicro(-1_500_000), -1.5},
		{"STRING integer", "17", 17},
		{"STRING exponent", "-1.5e3", -1500},
		{"STRING NaN", "NaN", math.NaN()},
		{"STRING Inf", "+Inf", math.Inf(1)},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := metricValue(tt.in)
			if err != nil {
				t.Fatal(err)
			}
			if got != tt.want && !(math.IsNaN(got) && math.IsNaN(tt.want)) {
				t.Errorf("got %v, want %v", got, tt.want)
			}
		})
	}
}

func TestMetricValueErrors(t *testing.T) {
	const secret = "s3cret"
	tests := []struct {
		name string
		in   bigquery.Value
		want string
	}{
		{"text", secret, "STRING"},
		{"number with a unit", "5 " + secret, "STRING"},
		{"empty string", "", "STRING"},
		{"BYTES", []byte(secret), "[]uint8"},
		{"ARRAY", []bigquery.Value{secret}, "[]bigquery.Value"},
		{"STRUCT", map[string]bigquery.Value{secret: secret}, "map[string]bigquery.Value"},
		{"INTERVAL", &bigquery.IntervalValue{Days: 1}, "*bigquery.IntervalValue"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, err := metricValue(tt.in)
			if err == nil {
				t.Fatal("want an error")
			}
			if !strings.Contains(err.Error(), tt.want) {
				t.Errorf("error %q doesn't name the type %s", err, tt.want)
			}
			if strings.Contains(err.Error(), secret) {
				t.Errorf("error %q contains the value", err)
			}
		})
	}
}

func TestLabelValue(t *testing.T) {
	tests := []struct {
		name string
		in   bigquery.Value
		want string
	}{
		{"NULL", nil, "<nil>"},
		{"STRING", "Zürich", "Zürich"},
		{"empty STRING", "", ""},
		{"INT64", int64(1234567), "1234567"},
		{"FLOAT64", 0.5, "0.5"},
		{"whole FLOAT64", 3.0, "3"},
		{"large FLOAT64", 1234567890.0, "1.23456789e+09"},
		{"NUMERIC fraction", big.NewRat(5, 2), "5/2"},
		{"NUMERIC integer", big.NewRat(10, 1), "10/1"},
		{"BOOL", true, "true"},
		{"TIMESTAMP", time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC), "2026-01-01 00:00:00 +0000 UTC"},
		{"invalid UTF-8", "a\xffb", "a\uFFFDb"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := labelValue(tt.in); got != tt.want {
				t.Errorf("got %q, want %q", got, tt.want)
			}
		})
	}
}
