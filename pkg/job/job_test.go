package job

import (
	"bytes"
	"errors"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus"
)

const validYAML = `project_id: example-project
name: orders
description: Orders per country
period: 5m
query: |
  SELECT country, COUNT(*) AS total FROM shop.orders GROUP BY country
labels:
  - country
type: gauge
prefix: shop_
`

// jobYAML returns a minimal valid job file.
func jobYAML(project, name, period string) string {
	return "project_id: " + project + "\nname: " + name + "\nperiod: " + period +
		"\nquery: SELECT 1 AS total\ntype: gauge\n"
}

func TestParseValid(t *testing.T) {
	got, err := Parse([]byte(validYAML))
	if err != nil {
		t.Fatal(err)
	}
	want := &Job{
		ProjectID:   "example-project",
		Name:        "orders",
		Description: "Orders per country",
		Period:      5 * time.Minute,
		Query:       "SELECT country, COUNT(*) AS total FROM shop.orders GROUP BY country\n",
		Labels:      []string{"country"},
		Prefix:      "bq_shop_",
		ValueType:   prometheus.GaugeValue,
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("got %+v, want %+v", got, want)
	}
}

func TestParseOptionalFields(t *testing.T) {
	got, err := Parse([]byte(`{project_id: " example-project ", name: " orders ", period: " 10s ", query: SELECT 1, type: counter}`))
	if err != nil {
		t.Fatal(err)
	}
	want := &Job{
		ProjectID: "example-project",
		Name:      "orders",
		Period:    10 * time.Second, // MinPeriod is applied by LoadDir
		Query:     "SELECT 1",
		Prefix:    "bq_",
		ValueType: prometheus.CounterValue,
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("got %+v, want %+v", got, want)
	}
}

func TestParseInvalid(t *testing.T) {
	tests := []struct {
		name     string
		old, new string // replacement in validYAML
		want     string
	}{
		{"no project_id", "project_id: example-project\n", "", "project_id is not set"},
		{"blank project_id", "example-project", `" "`, "project_id is not set"},
		{"no name", "name: orders\n", "", "name is not set"},
		{"blank query", "query: |\n  SELECT country, COUNT(*) AS total FROM shop.orders GROUP BY country\n", "query: ' '\n", "query is not set"},
		{"no period", "period: 5m\n", "", `period ""`},
		{"period in days", "5m", "1d", `period "1d"`},
		{"negative period", "5m", "-5m", `period "-5m"`},
		{"zero period", "5m", "0s", `period "0s"`},
		{"period without a unit", "5m", "300", `period "300"`},
		{"no type", "type: gauge\n", "", `type ""`},
		{"unknown type", "type: gauge", "type: histogram", `type "histogram"`},
		{"type is case-sensitive", "type: gauge", "type: Gauge", `type "Gauge"`},
		{"invalid prefix", "shop_", "shop-", `prefix "shop-"`},
		{"label with a dash", "- country", "- country-code", `label "country-code" is not a valid`},
		{"label starts with a digit", "- country", "- 1st", `label "1st" is not a valid`},
		{"reserved label", "- country", "- __name__", `label "__name__" is not a valid`},
		{"empty label", "- country", `- ""`, `label "" is not a valid`},
		{"repeated label", "- country", "- country\n  - country", `label "country" is listed twice`},
		{"unknown key", "labels:", "label:", "field label not found"},
		{"wrong value type", "name: orders", "name: [orders]", "parse YAML"},
		{"broken YAML", "name: orders", "name: 'orders", "parse YAML"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			data := strings.Replace(validYAML, tt.old, tt.new, 1)
			if data == validYAML {
				t.Fatal("the replacement changed nothing")
			}
			j, err := Parse([]byte(data))
			if err == nil {
				t.Fatalf("got %+v, want an error", j)
			}
			if j != nil {
				t.Error("got a job together with an error")
			}
			if !strings.Contains(err.Error(), tt.want) {
				t.Errorf("error %q doesn't contain %q", err, tt.want)
			}
		})
	}
}

func TestParseReportsAllErrors(t *testing.T) {
	_, err := Parse([]byte("prefix: '-'\nlabels: [a-b]\n"))
	if err == nil {
		t.Fatal("want an error")
	}
	for _, want := range []string{"project_id", "name", "query", "period", "type", "prefix", "label"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("error doesn't mention %s:\n%v", want, err)
		}
	}
}

func TestParseDocuments(t *testing.T) {
	tests := []struct{ name, data, want string }{
		{"empty", "", "file is empty"},
		{"only a comment", "# nothing here\n", "file is empty"},
		{"two documents", validYAML + "---\n" + validYAML, "one YAML document"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, err := Parse([]byte(tt.data))
			if err == nil || !strings.Contains(err.Error(), tt.want) {
				t.Errorf("got error %v, want %q", err, tt.want)
			}
		})
	}
}

func FuzzParse(f *testing.F) {
	for _, s := range []string{
		"", validYAML, validYAML + "---\n" + validYAML, "a: &a [*a]", "labels: {a: b}", "\xff\x00", "- - -", "? !!binary x",
	} {
		f.Add([]byte(s))
	}
	f.Fuzz(func(t *testing.T, data []byte) {
		j, err := Parse(data)
		if (j == nil) == (err == nil) {
			t.Fatalf("got job %v and error %v", j, err)
		}
		if err == nil && (j.Name == "" || j.ProjectID == "" || j.Period <= 0 || !metricNameRE.MatchString(j.Prefix)) {
			t.Fatalf("invalid job accepted: %+v", j)
		}
	})
}

func writeFiles(t *testing.T, dir string, files map[string]string) {
	t.Helper()
	for name, content := range files {
		path := filepath.Join(dir, name)
		if err := os.MkdirAll(filepath.Dir(path), 0o750); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}
}

func symlink(t *testing.T, target, link string) {
	t.Helper()
	if err := os.Symlink(target, link); err != nil {
		t.Skipf("symlinks are not available: %v", err)
	}
}

func jobNames(jobs []*Job) []string {
	names := make([]string, 0, len(jobs))
	for _, j := range jobs {
		names = append(names, j.Name)
	}
	slices.Sort(names)
	return names
}

func TestLoadDir(t *testing.T) {
	dir := t.TempDir()
	writeFiles(t, dir, map[string]string{
		"a.yaml":            jobYAML("example-project", "a", "5m"),
		"b.yml":             jobYAML("example-project", "b", "5m"),
		"sub/deeper/c.yaml": jobYAML("example-project-2", "c", "5m"),
		"other.yaml":        jobYAML("not-selected", "other", "5m"),
		"same-name.yaml":    jobYAML("not-selected", "a", "5m"), // not loaded, so not a duplicate
		"README.md":         "not a job",
		"job.yaml.bak":      "not a job",
		"job.json":          "{}",
		".hidden.yaml":      "not a job",
		".git/config.yaml":  "not a job",
	})
	jobs, err := LoadDir(dir, []string{"example-project", "example-project-2"}, slog.New(slog.DiscardHandler))
	if err != nil {
		t.Fatal(err)
	}
	if got, want := jobNames(jobs), []string{"a", "b", "c"}; !slices.Equal(got, want) {
		t.Errorf("got jobs %v, want %v", got, want)
	}
}

func TestLoadDirEmpty(t *testing.T) {
	jobs, err := LoadDir(t.TempDir(), []string{"example-project"}, slog.New(slog.DiscardHandler))
	if err != nil || len(jobs) != 0 {
		t.Errorf("got %v, %v, want no jobs and no error", jobs, err)
	}
}

func TestLoadDirMissing(t *testing.T) {
	_, err := LoadDir(filepath.Join(t.TempDir(), "missing"), nil, slog.New(slog.DiscardHandler))
	if !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("got error %v, want a missing directory", err)
	}
}

func TestLoadDirMinPeriod(t *testing.T) {
	dir := t.TempDir()
	writeFiles(t, dir, map[string]string{
		"short.yaml": jobYAML("example-project", "short", "10s"),
		"exact.yaml": jobYAML("example-project", "exact", "1m"),
		"long.yaml":  jobYAML("example-project", "long", "61s"),
	})
	var log bytes.Buffer
	jobs, err := LoadDir(dir, []string{"example-project"}, slog.New(slog.NewTextHandler(&log, nil)))
	if err != nil {
		t.Fatal(err)
	}
	want := map[string]time.Duration{"short": time.Minute, "exact": time.Minute, "long": 61 * time.Second}
	if len(jobs) != len(want) {
		t.Fatalf("got %d jobs, want %d", len(jobs), len(want))
	}
	for _, j := range jobs {
		if j.Period != want[j.Name] {
			t.Errorf("job %s has period %s, want %s", j.Name, j.Period, want[j.Name])
		}
	}
	if n := strings.Count(log.String(), "level=WARN"); n != 1 || !strings.Contains(log.String(), "job=short") {
		t.Errorf("want one warning about the short period, got:\n%s", log.String())
	}
}

func TestLoadDirReportsAllErrors(t *testing.T) {
	dir := t.TempDir()
	writeFiles(t, dir, map[string]string{
		"1.yaml":         jobYAML("example-project", "same", "5m"),
		"2.yaml":         jobYAML("example-project", "same", "5m"),
		"empty.yaml":     "",
		"sub/typo.yaml":  "nmae: x\n",
		"sub/valid.yaml": jobYAML("example-project", "valid", "5m"),
	})
	// A dangling link stands for a file that can't be read
	symlink(t, filepath.Join(dir, "nowhere"), filepath.Join(dir, "dangling.yaml"))

	jobs, err := LoadDir(dir, []string{"example-project"}, slog.New(slog.DiscardHandler))
	if err == nil {
		t.Fatal("want an error")
	}
	if jobs != nil {
		t.Errorf("got jobs %v together with an error", jobNames(jobs))
	}
	for _, want := range []string{
		filepath.Join(dir, "2.yaml") + `: job name "same" is already used in ` + filepath.Join(dir, "1.yaml"),
		filepath.Join(dir, "empty.yaml") + ": file is empty",
		filepath.Join(dir, "sub", "typo.yaml") + ": parse YAML",
		filepath.Join(dir, "dangling.yaml") + ": ",
	} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("error doesn't contain %q:\n%v", want, err)
		}
	}
}

// A mounted ConfigMap has its files in ..<timestamp>, a ..data link to that
// directory and a link through ..data for every file.
func TestLoadDirConfigMap(t *testing.T) {
	dir := t.TempDir()
	writeFiles(t, filepath.Join(dir, "..2026_01_01"), map[string]string{
		"a.yaml": jobYAML("example-project", "a", "5m"),
		"b.yml":  jobYAML("example-project", "b", "5m"),
	})
	symlink(t, "..2026_01_01", filepath.Join(dir, "..data"))
	for _, name := range []string{"a.yaml", "b.yml"} {
		symlink(t, filepath.Join("..data", name), filepath.Join(dir, name))
	}

	jobs, err := LoadDir(dir, []string{"example-project"}, slog.New(slog.DiscardHandler))
	if err != nil {
		t.Fatal(err)
	}
	if got, want := jobNames(jobs), []string{"a", "b"}; !slices.Equal(got, want) {
		t.Errorf("got jobs %v, want %v", got, want)
	}
}

// A ConfigMap volume with items like team/a.yaml links to the directory.
func TestLoadDirFollowsDirectoryLinks(t *testing.T) {
	dir := t.TempDir()
	writeFiles(t, filepath.Join(dir, "..2026_01_01"), map[string]string{
		"team/a.yaml": jobYAML("example-project", "a", "5m"),
	})
	symlink(t, "..2026_01_01", filepath.Join(dir, "..data"))
	symlink(t, filepath.Join("..data", "team"), filepath.Join(dir, "team"))
	symlink(t, dir, filepath.Join(dir, "cycle"))
	jobs, err := LoadDir(dir, []string{"example-project"}, slog.New(slog.DiscardHandler))
	if err != nil {
		t.Fatal(err)
	}
	if len(jobs) != 1 {
		t.Errorf("got %d jobs, want 1", len(jobs))
	}
}
