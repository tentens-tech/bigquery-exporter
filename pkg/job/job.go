// Package job loads job definitions from YAML files and turns the result of
// their queries into Prometheus metrics.
package job

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"go.yaml.in/yaml/v3"
)

const (
	// GlobalPrefix is the prefix of the metrics of every job.
	GlobalPrefix = "bq_"
	// MinPeriod is the shortest period, shorter ones are raised to it.
	MinPeriod = time.Minute

	typeGauge   = "gauge"
	typeCounter = "counter"
)

var (
	metricNameRE = regexp.MustCompile(`^[a-zA-Z_:][a-zA-Z0-9_:]*$`)
	labelNameRE  = regexp.MustCompile(`^[a-zA-Z_][a-zA-Z0-9_]*$`)
)

// definition is the content of a job file.
type definition struct {
	ProjectID   string   `yaml:"project_id"`
	Name        string   `yaml:"name"`
	Description string   `yaml:"description"`
	Period      string   `yaml:"period"`
	Query       string   `yaml:"query"`
	Labels      []string `yaml:"labels"`
	Type        string   `yaml:"type"`
	Prefix      string   `yaml:"prefix"`
}

// Job is a validated job definition.
type Job struct {
	ProjectID   string
	Name        string
	Description string
	Period      time.Duration
	Query       string
	Labels      []string
	// Prefix of the metric names, includes GlobalPrefix.
	Prefix    string
	ValueType prometheus.ValueType
}

// LoadDir loads the jobs of the given projects from the YAML files in dir and
// its subdirectories. Any invalid file is an error: a job that silently isn't
// there is harder to notice than an exporter that doesn't start.
func LoadDir(dir string, projectIDs []string, logger *slog.Logger) ([]*Job, error) {
	var (
		jobs  []*Job
		errs  []error
		files = map[string]string{} // job name to file
	)
	walkErr := walk(dir, map[string]bool{}, func(path string) {
		j, err := loadFile(path, logger)
		switch {
		case err != nil:
			errs = append(errs, fmt.Errorf("%s: %w", path, err))
		case !slices.Contains(projectIDs, j.ProjectID):
			logger.Debug("Job skipped, its project_id is not selected", "job", j.Name, "file", path)
		case files[j.Name] != "":
			errs = append(errs, fmt.Errorf("%s: job name %q is already used in %s", path, j.Name, files[j.Name]))
		default:
			files[j.Name] = path
			jobs = append(jobs, j)
		}
	})
	if walkErr != nil {
		errs = append(errs, walkErr)
	}
	if err := errors.Join(errs...); err != nil {
		return nil, err
	}
	return jobs, nil
}

// walk calls fn for every YAML file. Hidden entries are skipped: a mounted
// Kubernetes ConfigMap keeps its files in a ..<timestamp> directory and links
// to them. Links to directories are followed, seen has the real paths of the
// visited directories, so a link cycle ends.
func walk(dir string, seen map[string]bool, fn func(path string)) error {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return fmt.Errorf("read jobs directory: %w", err)
	}
	realDir, err := filepath.EvalSymlinks(dir)
	if err != nil {
		return fmt.Errorf("read jobs directory: %w", err)
	}
	if seen[realDir] {
		return nil
	}
	seen[realDir] = true
	var errs []error
	for _, e := range entries {
		if strings.HasPrefix(e.Name(), ".") {
			continue
		}
		path := filepath.Join(dir, e.Name())
		info, err := os.Stat(path) // follows links
		if err != nil {
			errs = append(errs, err)
			continue
		}
		if info.IsDir() {
			errs = append(errs, walk(path, seen, fn))
			continue
		}
		if ext := filepath.Ext(path); ext == ".yaml" || ext == ".yml" {
			fn(path)
		}
	}
	return errors.Join(errs...)
}

func loadFile(path string, logger *slog.Logger) (*Job, error) {
	data, err := os.ReadFile(path) // #nosec G304 -- the operator chooses the jobs directory
	if err != nil {
		return nil, err
	}
	j, err := Parse(data)
	if err != nil {
		return nil, err
	}
	if j.Period < MinPeriod {
		logger.Warn("Job period is too short, using the minimum", "job", j.Name, "period", j.Period, "minimum", MinPeriod)
		j.Period = MinPeriod
	}
	return j, nil
}

// Parse parses and validates a job file. It doesn't apply MinPeriod.
func Parse(data []byte) (*Job, error) {
	dec := yaml.NewDecoder(bytes.NewReader(data))
	// A typo in a key must not turn a label into a metric
	dec.KnownFields(true)
	var d definition
	if err := dec.Decode(&d); err != nil {
		if errors.Is(err, io.EOF) {
			return nil, errors.New("file is empty")
		}
		return nil, fmt.Errorf("parse YAML: %w", err)
	}
	if err := dec.Decode(new(yaml.Node)); !errors.Is(err, io.EOF) {
		return nil, errors.New("want one YAML document per file")
	}
	return d.validate()
}

func (d definition) validate() (*Job, error) {
	j := &Job{
		ProjectID:   strings.TrimSpace(d.ProjectID),
		Name:        strings.TrimSpace(d.Name),
		Description: strings.TrimSpace(d.Description),
		Query:       d.Query,
		Labels:      d.Labels,
		Prefix:      GlobalPrefix + d.Prefix,
	}
	var errs []error
	if j.ProjectID == "" {
		errs = append(errs, errors.New("project_id is not set"))
	}
	if j.Name == "" {
		errs = append(errs, errors.New("name is not set"))
	}
	if strings.TrimSpace(j.Query) == "" {
		errs = append(errs, errors.New("query is not set"))
	}

	period, err := time.ParseDuration(strings.TrimSpace(d.Period))
	if err != nil || period <= 0 {
		errs = append(errs, fmt.Errorf("period %q: want a positive duration in s, m or h, e.g. 5m or 24h", d.Period))
	}
	j.Period = period

	switch d.Type {
	case typeGauge:
		j.ValueType = prometheus.GaugeValue
	case typeCounter:
		j.ValueType = prometheus.CounterValue
	default:
		errs = append(errs, fmt.Errorf("type %q: want %s or %s", d.Type, typeGauge, typeCounter))
	}

	if !metricNameRE.MatchString(j.Prefix) {
		errs = append(errs, fmt.Errorf("prefix %q: want letters, digits and underscores", d.Prefix))
	}
	for i, l := range j.Labels {
		if !labelNameRE.MatchString(l) || strings.HasPrefix(l, "__") {
			errs = append(errs, fmt.Errorf("label %q is not a valid Prometheus label name", l))
		}
		if slices.Contains(j.Labels[:i], l) {
			errs = append(errs, fmt.Errorf("label %q is listed twice", l))
		}
	}
	if err := errors.Join(errs...); err != nil {
		return nil, err
	}
	return j, nil
}
