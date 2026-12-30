// Package config reads the exporter configuration from environment variables.
package config

import (
	"errors"
	"fmt"
	"log/slog"
	"net"
	"strconv"
	"strings"
	"time"
)

// Environment variables.
const (
	EnvProjectID            = "PROJECT_ID"
	EnvMetricsProjectIDs    = "METRICS_PROJECT_IDS"
	EnvJobsDir              = "JOBS_DIR"
	EnvLogLevel             = "LOG_LEVEL"
	EnvMetricsPath          = "METRICS_PATH"
	EnvMetricsPort          = "METRICS_PORT"
	EnvListenAddress        = "LISTEN_ADDRESS"
	EnvQueryTimeout         = "QUERY_TIMEOUT"
	EnvMaxConcurrentQueries = "MAX_CONCURRENT_QUERIES"
	EnvMaxBytesBilled       = "MAX_BYTES_BILLED"
	EnvEmulatorHost         = "BIGQUERY_EMULATOR_HOST"
)

// Defaults.
const (
	DefaultJobsDir              = "metrics"
	DefaultMetricsPath          = "/metrics"
	DefaultMetricsPort          = 8080
	DefaultQueryTimeout         = 10 * time.Minute
	DefaultMaxConcurrentQueries = 4
)

// HealthPath is the path of the health endpoint, METRICS_PATH can't use it.
const HealthPath = "/health"

var logLevels = map[string]slog.Level{
	"debug":   slog.LevelDebug,
	"info":    slog.LevelInfo,
	"warn":    slog.LevelWarn,
	"warning": slog.LevelWarn,
	"error":   slog.LevelError,
}

// Config is the exporter configuration.
type Config struct {
	// ProjectID is the project that runs the queries and is billed for them.
	ProjectID string
	// JobProjectIDs selects the jobs to load by their project_id.
	JobProjectIDs []string
	JobsDir       string
	LogLevel      slog.Level
	MetricsPath   string
	// ListenAddress of the HTTP server, host:port.
	ListenAddress        string
	QueryTimeout         time.Duration
	MaxConcurrentQueries int
	// MaxBytesBilled is the limit of a single query, 0 means no limit.
	MaxBytesBilled int64
	// EmulatorHost is the address of a BigQuery emulator, for tests only.
	EmulatorHost string
}

// LookupFunc looks up an environment variable, like os.LookupEnv.
type LookupFunc func(string) (string, bool)

// Load reads and validates the configuration. It reports every invalid
// variable, not only the first one.
func Load(lookup LookupFunc) (Config, error) {
	get := func(key, def string) string {
		if v, ok := lookup(key); ok && strings.TrimSpace(v) != "" {
			return strings.TrimSpace(v)
		}
		return def
	}
	var errs []error
	invalid := func(key, value, want string) {
		errs = append(errs, fmt.Errorf("%s=%q: want %s", key, value, want))
	}

	c := Config{
		ProjectID:            get(EnvProjectID, ""),
		JobProjectIDs:        splitList(get(EnvMetricsProjectIDs, "")),
		JobsDir:              get(EnvJobsDir, DefaultJobsDir),
		MetricsPath:          get(EnvMetricsPath, DefaultMetricsPath),
		QueryTimeout:         DefaultQueryTimeout,
		MaxConcurrentQueries: DefaultMaxConcurrentQueries,
		EmulatorHost:         get(EnvEmulatorHost, ""),
	}

	if c.ProjectID == "" {
		errs = append(errs, fmt.Errorf("%s is not set", EnvProjectID))
	}
	if len(c.JobProjectIDs) == 0 && c.ProjectID != "" {
		c.JobProjectIDs = []string{c.ProjectID}
	}

	level := get(EnvLogLevel, "info")
	var ok bool
	if c.LogLevel, ok = logLevels[strings.ToLower(level)]; !ok {
		invalid(EnvLogLevel, level, "debug, info, warn or error")
	}

	if !strings.HasPrefix(c.MetricsPath, "/") || strings.ContainsAny(c.MetricsPath, " \t{}?#") {
		invalid(EnvMetricsPath, c.MetricsPath, "a path that starts with /")
	} else if c.MetricsPath == HealthPath {
		invalid(EnvMetricsPath, c.MetricsPath, "a path other than "+HealthPath)
	}

	port := DefaultMetricsPort
	if v := get(EnvMetricsPort, ""); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil || n < 1 || n > 65535 {
			invalid(EnvMetricsPort, v, "a port number between 1 and 65535")
		}
		port = n
	}
	host := get(EnvListenAddress, "")
	if strings.ContainsAny(host, ":[]") && net.ParseIP(host) == nil {
		invalid(EnvListenAddress, host, "an address without a port, e.g. 127.0.0.1 or ::1")
	}
	c.ListenAddress = net.JoinHostPort(host, strconv.Itoa(port))

	if v := get(EnvQueryTimeout, ""); v != "" {
		d, err := time.ParseDuration(v)
		if err != nil || d < time.Second {
			invalid(EnvQueryTimeout, v, "a duration of at least 1s, e.g. 5m")
		}
		c.QueryTimeout = d
	}

	if v := get(EnvMaxConcurrentQueries, ""); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil || n < 1 {
			invalid(EnvMaxConcurrentQueries, v, "a positive number")
		}
		c.MaxConcurrentQueries = n
	}

	if v := get(EnvMaxBytesBilled, ""); v != "" {
		n, err := strconv.ParseInt(v, 10, 64)
		if err != nil || n < 0 {
			invalid(EnvMaxBytesBilled, v, "a number of bytes, 0 for no limit")
		}
		c.MaxBytesBilled = n
	}

	return c, errors.Join(errs...)
}

// splitList splits a comma-separated list and drops empty items.
func splitList(s string) []string {
	var items []string
	for item := range strings.SplitSeq(s, ",") {
		if item = strings.TrimSpace(item); item != "" {
			items = append(items, item)
		}
	}
	return items
}
