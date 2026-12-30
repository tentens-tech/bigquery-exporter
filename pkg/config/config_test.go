package config

import (
	"log/slog"
	"reflect"
	"strings"
	"testing"
	"time"
)

func lookupIn(env map[string]string) LookupFunc {
	return func(key string) (string, bool) {
		v, ok := env[key]
		return v, ok
	}
}

// withProject returns env with a valid PROJECT_ID added.
func withProject(env map[string]string) map[string]string {
	out := map[string]string{EnvProjectID: "example-project"}
	for k, v := range env {
		out[k] = v
	}
	return out
}

func defaultConfig() Config {
	return Config{
		ProjectID:            "example-project",
		JobProjectIDs:        []string{"example-project"},
		JobsDir:              "metrics",
		LogLevel:             slog.LevelInfo,
		MetricsPath:          "/metrics",
		ListenAddress:        ":8080",
		QueryTimeout:         10 * time.Minute,
		MaxConcurrentQueries: 4,
	}
}

func TestLoadDefaults(t *testing.T) {
	blank := map[string]string{}
	for _, key := range []string{
		EnvMetricsProjectIDs, EnvJobsDir, EnvLogLevel, EnvMetricsPath, EnvMetricsPort, EnvListenAddress,
		EnvQueryTimeout, EnvMaxConcurrentQueries, EnvMaxBytesBilled, EnvEmulatorHost,
	} {
		blank[key] = "  "
	}
	for name, env := range map[string]map[string]string{"unset": nil, "blank": blank} {
		t.Run(name, func(t *testing.T) {
			got, err := Load(lookupIn(withProject(env)))
			if err != nil {
				t.Fatal(err)
			}
			if want := defaultConfig(); !reflect.DeepEqual(got, want) {
				t.Errorf("got %+v, want %+v", got, want)
			}
		})
	}
}

func TestLoadValid(t *testing.T) {
	tests := []struct {
		name, key, value string
		want             func(*Config)
	}{
		{"project is trimmed", EnvProjectID, " other-project ", func(c *Config) {
			c.ProjectID = "other-project"
			c.JobProjectIDs = []string{"other-project"}
		}},
		{"job projects are trimmed", EnvMetricsProjectIDs, " project-a, ,project-b ,", func(c *Config) {
			c.JobProjectIDs = []string{"project-a", "project-b"}
		}},
		{"only commas fall back to the project", EnvMetricsProjectIDs, " , ,, ", func(*Config) {}},
		{"jobs dir", EnvJobsDir, "/etc/jobs", func(c *Config) { c.JobsDir = "/etc/jobs" }},
		{"debug", EnvLogLevel, "debug", func(c *Config) { c.LogLevel = slog.LevelDebug }},
		{"info", EnvLogLevel, "Info", func(c *Config) { c.LogLevel = slog.LevelInfo }},
		{"warn", EnvLogLevel, "warn", func(c *Config) { c.LogLevel = slog.LevelWarn }},
		{"warning", EnvLogLevel, "WARNING", func(c *Config) { c.LogLevel = slog.LevelWarn }},
		{"error", EnvLogLevel, "error", func(c *Config) { c.LogLevel = slog.LevelError }},
		{"path", EnvMetricsPath, "/internal/metrics", func(c *Config) { c.MetricsPath = "/internal/metrics" }},
		{"root path", EnvMetricsPath, "/", func(c *Config) { c.MetricsPath = "/" }},
		{"path under health", EnvMetricsPath, "/health/metrics", func(c *Config) { c.MetricsPath = "/health/metrics" }},
		{"lowest port", EnvMetricsPort, "1", func(c *Config) { c.ListenAddress = ":1" }},
		{"highest port", EnvMetricsPort, "65535", func(c *Config) { c.ListenAddress = ":65535" }},
		{"IPv4 address", EnvListenAddress, "127.0.0.1", func(c *Config) { c.ListenAddress = "127.0.0.1:8080" }},
		{"IPv6 address", EnvListenAddress, "::1", func(c *Config) { c.ListenAddress = "[::1]:8080" }},
		{"shortest timeout", EnvQueryTimeout, "1s", func(c *Config) { c.QueryTimeout = time.Second }},
		{"timeout", EnvQueryTimeout, "1h30m", func(c *Config) { c.QueryTimeout = 90 * time.Minute }},
		{"concurrency", EnvMaxConcurrentQueries, "1", func(c *Config) { c.MaxConcurrentQueries = 1 }},
		{"no bytes limit", EnvMaxBytesBilled, "0", func(*Config) {}},
		{"bytes limit", EnvMaxBytesBilled, "5000000000", func(c *Config) { c.MaxBytesBilled = 5_000_000_000 }},
		{"emulator", EnvEmulatorHost, "localhost:9050", func(c *Config) { c.EmulatorHost = "localhost:9050" }},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			want := defaultConfig()
			tt.want(&want)
			got, err := Load(lookupIn(withProject(map[string]string{tt.key: tt.value})))
			if err != nil {
				t.Fatal(err)
			}
			if !reflect.DeepEqual(got, want) {
				t.Errorf("got %+v, want %+v", got, want)
			}
		})
	}
}

func TestLoadInvalid(t *testing.T) {
	tests := map[string][]string{
		EnvLogLevel:             {"verbose", "1"},
		EnvMetricsPath:          {"metrics", "/my metrics", "/a\tb", "/{name}", "/a?b", "/a#b", "/health"},
		EnvMetricsPort:          {"0", "-1", "65536", "http", "80.5"},
		EnvQueryTimeout:         {"0", "999ms", "-5m", "10", "1d"},
		EnvMaxConcurrentQueries: {"0", "-1", "many", "1.5"},
		EnvMaxBytesBilled:       {"-1", "1GB", "9223372036854775808"},
	}
	for key, values := range tests {
		for _, value := range values {
			t.Run(key+"="+value, func(t *testing.T) {
				_, err := Load(lookupIn(withProject(map[string]string{key: value})))
				if err == nil {
					t.Fatal("want an error")
				}
				if !strings.HasPrefix(err.Error(), key+"=") {
					t.Errorf("error %q doesn't name %s", err, key)
				}
			})
		}
	}
}

func TestLoadProjectIDRequired(t *testing.T) {
	for name, env := range map[string]map[string]string{
		"unset":                 {},
		"blank":                 {EnvProjectID: " "},
		"only the job projects": {EnvMetricsProjectIDs: "project-a"},
	} {
		t.Run(name, func(t *testing.T) {
			_, err := Load(lookupIn(env))
			if err == nil || err.Error() != "PROJECT_ID is not set" {
				t.Errorf("got error %v", err)
			}
		})
	}
}

func TestLoadReportsAllErrors(t *testing.T) {
	_, err := Load(lookupIn(map[string]string{
		EnvLogLevel:             "loud",
		EnvMetricsPath:          "metrics",
		EnvMetricsPort:          "0",
		EnvQueryTimeout:         "soon",
		EnvMaxConcurrentQueries: "0",
		EnvMaxBytesBilled:       "-1",
	}))
	if err == nil {
		t.Fatal("want an error")
	}
	lines := strings.Split(err.Error(), "\n")
	want := []string{
		EnvProjectID, EnvLogLevel, EnvMetricsPath, EnvMetricsPort,
		EnvQueryTimeout, EnvMaxConcurrentQueries, EnvMaxBytesBilled,
	}
	if len(lines) != len(want) {
		t.Fatalf("got %d errors, want %d:\n%v", len(lines), len(want), err)
	}
	for i, key := range want {
		if !strings.HasPrefix(lines[i], key) {
			t.Errorf("error %d is %q, want one about %s", i, lines[i], key)
		}
	}
}

func TestLoadListenAddress(t *testing.T) {
	for addr, want := range map[string]string{
		"127.0.0.1": "127.0.0.1:8080", "::1": "[::1]:8080", "localhost": "localhost:8080",
		"0.0.0.0:9090": "", "[::1]": "",
	} {
		c, err := Load(lookupIn(withProject(map[string]string{EnvListenAddress: addr})))
		if want == "" {
			if err == nil || !strings.Contains(err.Error(), EnvListenAddress) {
				t.Errorf("%s: got error %v, want one that names the variable", addr, err)
			}
		} else if err != nil || c.ListenAddress != want {
			t.Errorf("%s: got %q, %v, want %q", addr, c.ListenAddress, err, want)
		}
	}
}
