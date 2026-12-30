package job

import (
	"context"
	"strings"
	"time"

	"cloud.google.com/go/bigquery"
	"google.golang.org/api/option"
)

// pageSize limits the rows held in memory while a result is read. The default
// page is up to 10 MB of JSON, which takes several times more once decoded.
const pageSize = 2000

// ClientConfig configures NewClient.
type ClientConfig struct {
	// ProjectID is the project that runs the queries and is billed for them.
	ProjectID string
	// JobTimeout makes BigQuery stop a query that runs longer.
	JobTimeout time.Duration
	// MaxBytesBilled makes BigQuery reject a more expensive query, 0 means no
	// limit.
	MaxBytesBilled int64
	// EmulatorHost is the address of a BigQuery emulator. Requests to it are
	// not authenticated.
	EmulatorHost string
}

// Client runs queries in BigQuery.
type Client struct {
	bq  *bigquery.Client
	cfg ClientConfig
}

// NewClient returns a client that uses Application Default Credentials.
func NewClient(ctx context.Context, cfg ClientConfig) (*Client, error) {
	var opts []option.ClientOption
	if cfg.EmulatorHost != "" {
		endpoint := cfg.EmulatorHost
		if !strings.Contains(endpoint, "://") {
			endpoint = "http://" + endpoint
		}
		opts = append(opts, option.WithEndpoint(endpoint), option.WithoutAuthentication())
	}
	c, err := bigquery.NewClient(ctx, cfg.ProjectID, opts...)
	if err != nil {
		return nil, err
	}
	return &Client{bq: c, cfg: cfg}, nil
}

// Close closes the client.
func (c *Client) Close() error { return c.bq.Close() }

// Query implements Querier.
func (c *Client) Query(ctx context.Context, sql string) (Rows, error) {
	q := c.bq.Query(sql)
	q.JobTimeout = c.cfg.JobTimeout
	q.MaxBytesBilled = c.cfg.MaxBytesBilled
	// Run and Read instead of q.Read: q.Read fetches the first page before its
	// size can be set.
	bqJob, err := q.Run(ctx)
	if err != nil {
		return nil, err
	}
	it, err := bqJob.Read(ctx)
	if err != nil {
		return nil, err
	}
	it.PageInfo().MaxSize = pageSize
	return clientRows{it}, nil
}

type clientRows struct{ it *bigquery.RowIterator }

func (r clientRows) Next(dst *[]bigquery.Value) error { return r.it.Next(dst) }

func (r clientRows) Schema() bigquery.Schema { return r.it.Schema }
