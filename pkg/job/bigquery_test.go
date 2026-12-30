package job

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"cloud.google.com/go/bigquery"
	"github.com/prometheus/client_golang/prometheus"
	"google.golang.org/api/googleapi"
	"google.golang.org/api/iterator"
)

const testSQL = "SELECT country, total FROM shop.orders"

// fakeBigQuery implements the part of the REST API that runs one query. The
// result has two pages.
type fakeBigQuery struct {
	insertError string // reason, makes jobs.insert fail
	queryError  string // reason, makes the query itself fail
	pageError   string // reason, makes the second page fail

	mu        sync.Mutex
	inserted  map[string]any
	auth      string
	pageSizes []string
}

func (f *fakeBigQuery) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.auth += r.Header.Get("Authorization")

	switch {
	case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/projects/example-project/jobs"):
		if f.insertError != "" {
			writeError(w, f.insertError)
			return
		}
		var body map[string]any
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		f.inserted = body
		body["status"] = map[string]any{"state": "RUNNING"}
		writeJSON(w, body)

	case r.Method == http.MethodGet && strings.Contains(r.URL.Path, "/projects/example-project/queries/"):
		query := r.URL.Query()
		if query.Get("maxResults") == "0" { // The client waits for the query
			if f.queryError != "" {
				writeError(w, f.queryError)
				return
			}
			writeJSON(w, map[string]any{
				"jobComplete": true,
				"totalRows":   "3",
				"schema": map[string]any{"fields": []any{
					map[string]any{"name": "country", "type": "STRING"},
					map[string]any{"name": "total", "type": "INTEGER"},
				}},
			})
			return
		}
		f.pageSizes = append(f.pageSizes, query.Get("maxResults"))
		page := map[string]any{"jobComplete": true, "totalRows": "3"}
		if query.Get("pageToken") == "" {
			page["pageToken"] = "page-2"
			page["rows"] = []any{tableRow("DE", "3"), tableRow("FR", nil)}
		} else {
			if f.pageError != "" {
				writeError(w, f.pageError)
				return
			}
			page["rows"] = []any{tableRow("AT", "1")}
		}
		writeJSON(w, page)

	default:
		http.Error(w, "unexpected request "+r.Method+" "+r.URL.Path, http.StatusNotImplemented)
	}
}

func tableRow(values ...any) map[string]any {
	var cells []any
	for _, v := range values {
		cells = append(cells, map[string]any{"v": v})
	}
	return map[string]any{"f": cells}
}

func writeJSON(w http.ResponseWriter, v any) {
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(v)
}

// writeError uses status 400, the client retries server errors.
func writeError(w http.ResponseWriter, reason string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusBadRequest)
	_, _ = fmt.Fprintf(w, `{"error":{"code":400,"message":"rejected","errors":[{"reason":%q,"message":"rejected"}]}}`, reason)
}

// newTestClient connects a client to f. The address has no scheme unless
// withScheme is set.
func newTestClient(t *testing.T, f *fakeBigQuery, cfg ClientConfig, withScheme bool) (*Client, context.Context) {
	t.Helper()
	srv := httptest.NewServer(f)
	t.Cleanup(srv.Close)
	// A wrong fake would make the client retry forever
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	t.Cleanup(cancel)

	cfg.ProjectID = "example-project"
	cfg.EmulatorHost = srv.URL
	if !withScheme {
		cfg.EmulatorHost = strings.TrimPrefix(srv.URL, "http://")
	}
	c, err := NewClient(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := c.Close(); err != nil {
			t.Error(err)
		}
	})
	return c, ctx
}

func readAll(rows Rows) ([][]bigquery.Value, error) {
	var all [][]bigquery.Value
	for {
		var row []bigquery.Value
		err := rows.Next(&row)
		if errors.Is(err, iterator.Done) {
			return all, nil
		}
		if err != nil {
			return all, err
		}
		all = append(all, row)
	}
}

func TestClientQuery(t *testing.T) {
	for name, withScheme := range map[string]bool{"host": false, "URL": true} {
		t.Run(name, func(t *testing.T) {
			f := &fakeBigQuery{}
			c, ctx := newTestClient(t, f, ClientConfig{JobTimeout: 90 * time.Second, MaxBytesBilled: 123456789}, withScheme)
			rows, err := c.Query(ctx, testSQL)
			if err != nil {
				t.Fatal(err)
			}
			got, err := readAll(rows)
			if err != nil {
				t.Fatal(err)
			}
			want := [][]bigquery.Value{{"DE", int64(3)}, {"FR", nil}, {"AT", int64(1)}}
			if !reflect.DeepEqual(got, want) {
				t.Errorf("got rows %v, want %v", got, want)
			}
			if s := rows.Schema(); len(s) != 2 || s[0].Name != "country" || s[1].Name != "total" {
				t.Errorf("got schema %v", s)
			}

			f.mu.Lock()
			defer f.mu.Unlock()
			conf, _ := f.inserted["configuration"].(map[string]any)
			query, _ := conf["query"].(map[string]any)
			if query["query"] != testSQL {
				t.Errorf("sent query %v", query["query"])
			}
			// The REST API encodes int64 as a string
			if conf["jobTimeoutMs"] != "90000" {
				t.Errorf("sent jobTimeoutMs %v, want 90000", conf["jobTimeoutMs"])
			}
			if query["maximumBytesBilled"] != "123456789" {
				t.Errorf("sent maximumBytesBilled %v, want 123456789", query["maximumBytesBilled"])
			}
			if want := []string{"2000", "2000"}; !reflect.DeepEqual(f.pageSizes, want) {
				t.Errorf("requested page sizes %v, want %v", f.pageSizes, want)
			}
			if f.auth != "" {
				t.Error("credentials were sent to the emulator")
			}
		})
	}
}

func TestClientQueryNoLimits(t *testing.T) {
	f := &fakeBigQuery{}
	c, ctx := newTestClient(t, f, ClientConfig{}, false)
	if _, err := c.Query(ctx, testSQL); err != nil {
		t.Fatal(err)
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	conf, _ := f.inserted["configuration"].(map[string]any)
	query, _ := conf["query"].(map[string]any)
	if v, ok := conf["jobTimeoutMs"]; ok {
		t.Errorf("sent jobTimeoutMs %v, want none", v)
	}
	if v, ok := query["maximumBytesBilled"]; ok {
		t.Errorf("sent maximumBytesBilled %v, want none", v)
	}
}

func TestClientErrors(t *testing.T) {
	tests := []struct {
		name   string
		fake   *fakeBigQuery
		reason string
	}{
		{"insert", &fakeBigQuery{insertError: "invalidQuery"}, "invalidQuery"},
		{"query", &fakeBigQuery{queryError: "bytesBilledLimitExceeded"}, "bytesBilledLimitExceeded"},
		{"second page", &fakeBigQuery{pageError: "invalid"}, "invalid"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			c, ctx := newTestClient(t, tt.fake, ClientConfig{}, false)
			s, err := testJob(prometheus.GaugeValue, "country").Collect(ctx, c)
			if s != nil {
				t.Error("got a snapshot together with an error")
			}
			if !errors.Is(err, ErrQuery) {
				t.Errorf("error %v doesn't wrap ErrQuery", err)
			}
			var apiErr *googleapi.Error
			if !errors.As(err, &apiErr) || len(apiErr.Errors) != 1 || apiErr.Errors[0].Reason != tt.reason {
				t.Errorf("got error %v, want reason %s", err, tt.reason)
			}
		})
	}
}
