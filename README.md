# bigquery-exporter

[![CI](https://github.com/tentens-tech/bigquery-exporter/actions/workflows/ci.yml/badge.svg)](https://github.com/tentens-tech/bigquery-exporter/actions/workflows/ci.yml)
[![CodeQL](https://github.com/tentens-tech/bigquery-exporter/actions/workflows/codeql.yml/badge.svg)](https://github.com/tentens-tech/bigquery-exporter/actions/workflows/codeql.yml)
[![OpenSSF Scorecard](https://api.securityscorecards.dev/projects/github.com/tentens-tech/bigquery-exporter/badge)](https://scorecard.dev/viewer/?uri=github.com/tentens-tech/bigquery-exporter)
[![codecov](https://codecov.io/gh/tentens-tech/bigquery-exporter/branch/main/graph/badge.svg)](https://codecov.io/gh/tentens-tech/bigquery-exporter)
[![Go Report Card](https://goreportcard.com/badge/github.com/tentens-tech/bigquery-exporter)](https://goreportcard.com/report/github.com/tentens-tech/bigquery-exporter)
[![License](https://img.shields.io/badge/License-Apache%202.0-blue.svg)](LICENSE)
[![Release](https://img.shields.io/github/v/release/tentens-tech/bigquery-exporter)](https://github.com/tentens-tech/bigquery-exporter/releases)
[![Go Version](https://img.shields.io/github/go-mod/go-version/tentens-tech/bigquery-exporter)](https://go.dev/)

Prometheus exporter for [BigQuery](https://cloud.google.com/bigquery). You write SQL queries in YAML files. The
exporter runs each query on its own schedule and serves the results on `:8080/metrics`.

- **One file is one job**: a query, a period and a list of label columns. Every other column becomes a metric.
- **A scrape never runs a query.** It returns the last good result, so scrapes are fast and cost nothing.
- **A failed query doesn't remove metrics.** The last good result stays, and self metrics show the failure.
- **Cost limits**: a limit of billed bytes per query, a query timeout and a limit of parallel queries.

## Contents

- [Quick start](#quick-start)
- [Installation](#installation)
- [Configuration](#configuration)
- [Job files](#job-files)
- [From rows to metrics](#from-rows-to-metrics)
- [Schedule and failures](#schedule-and-failures)
- [Endpoints](#endpoints)
- [Self metrics and alerts](#self-metrics-and-alerts)
- [IAM roles](#iam-roles)
- [Cost control](#cost-control)
- [Label cardinality and privacy](#label-cardinality-and-privacy)
- [Security](#security)
- [Development](#development)
- [Contributing](#contributing)
- [License](#license)

## Quick start

### Docker

You need a Google Cloud project with the BigQuery API enabled, and the [gcloud CLI](https://cloud.google.com/sdk/docs/install).

1. Create Application Default Credentials:

   ```sh
   gcloud auth application-default login
   ```

2. Create a job file in a new directory `jobs`:

   ```yaml
   # jobs/shakespeare_words.yaml
   project_id: my-project
   name: shakespeare_words
   description: Words in the works of Shakespeare
   type: gauge
   period: 24h
   prefix: shakespeare_
   labels: [corpus]
   query: |
     SELECT corpus, SUM(word_count) AS words
     FROM `bigquery-public-data.samples.shakespeare`
     GROUP BY corpus
   ```

3. Run the exporter. Use your project ID in the job file and in `PROJECT_ID`:

   ```sh
   docker run -d --name bigquery-exporter \
     -p 127.0.0.1:8080:8080 \
     --user "$(id -u):$(id -g)" \
     -v "$PWD/jobs:/app/metrics:ro" \
     -v "$HOME/.config/gcloud/application_default_credentials.json:/credentials.json:ro" \
     -e GOOGLE_APPLICATION_CREDENTIALS=/credentials.json \
     -e PROJECT_ID=my-project \
     ghcr.io/tentens-tech/bigquery-exporter:latest

   curl -s localhost:8080/metrics | grep ^bq_
   ```

The first result needs a few seconds. If there are no `bq_` metrics, look at `docker logs bigquery-exporter`.

**Why `--user`?** The image runs as UID 1010. The credentials file belongs to you and other users can't read it, so on
Linux UID 1010 gets `permission denied`. With `--user` the exporter runs as you and can read the file. The image works
with any UID. On a server, you can keep UID 1010 and give it its own copy of the file instead:

```sh
sudo install -o 1010 -g 1010 -m 0400 credentials.json /etc/bigquery-exporter/credentials.json
```

Don't make the file readable for everyone: it gives access to your Google Cloud account.

[examples/docker-compose.yaml](examples/docker-compose.yaml) runs the image with the jobs of
[examples/jobs](examples/jobs):

```sh
PROJECT_ID=my-project EXPORTER_USER="$(id -u):$(id -g)" \
  docker compose -f examples/docker-compose.yaml up
```

| Example | Shows |
| --- | --- |
| [shakespeare_words.yaml](examples/jobs/shakespeare_words.yaml) | A public table, two metrics with one label |
| [active_jobs.yaml](examples/jobs/active_jobs.yaml) | BigQuery jobs that wait or run, no labels, always one row |
| [finished_jobs.yaml](examples/jobs/finished_jobs.yaml) | Finished and failed BigQuery jobs as counters |
| [table_storage.yaml](examples/jobs/table_storage.yaml) | Rows, size and last write time of tables |

The last three read `INFORMATION_SCHEMA` views in the `US` multi-region and need more [IAM roles](#iam-roles).

### Kubernetes

In GKE, use [Workload Identity Federation](https://cloud.google.com/kubernetes-engine/docs/how-to/workload-identity).
Then there is no key file. It must be enabled in the cluster.

1. Create a Google service account and let it run queries:

   ```sh
   gcloud iam service-accounts create bigquery-exporter --project example-project

   gcloud projects add-iam-policy-binding example-project \
     --member "serviceAccount:bigquery-exporter@example-project.iam.gserviceaccount.com" \
     --role roles/bigquery.jobUser

   # for the example job, it reads INFORMATION_SCHEMA.JOBS
   gcloud projects add-iam-policy-binding example-project \
     --member "serviceAccount:bigquery-exporter@example-project.iam.gserviceaccount.com" \
     --role roles/bigquery.resourceViewer
   ```

2. Let the Kubernetes service account `monitoring/bigquery-exporter` use it:

   ```sh
   gcloud iam service-accounts add-iam-policy-binding \
     bigquery-exporter@example-project.iam.gserviceaccount.com \
     --project example-project \
     --role roles/iam.workloadIdentityUser \
     --member "serviceAccount:example-project.svc.id.goog[monitoring/bigquery-exporter]"
   ```

3. Replace `example-project` in [examples/kubernetes/deployment.yaml](examples/kubernetes/deployment.yaml) and apply it:

   ```sh
   kubectl create namespace monitoring
   kubectl apply -f examples/kubernetes/deployment.yaml
   ```

The manifest has a ServiceAccount, a ConfigMap with a job, a Deployment and a Service. Run one replica: every replica
runs every query, so two replicas cost twice as much. After a change of the ConfigMap, restart the Deployment, because
jobs are read only at the start.

## Installation

### Docker image

Images for linux/amd64 and linux/arm64 are in the GitHub Container Registry:

```sh
docker pull ghcr.io/tentens-tech/bigquery-exporter:latest   # latest release
docker pull ghcr.io/tentens-tech/bigquery-exporter:v1.0.0   # a specific release
```

The image is based on `distroless/static`, runs as UID:GID `1010:1010` and works with a read-only root filesystem.
Images are signed with cosign and have an SBOM and a provenance attestation,
see [Verifying releases](SECURITY.md#verifying-releases).

### Binary

Every [GitHub release](https://github.com/tentens-tech/bigquery-exporter/releases) has binaries for linux/amd64 and
linux/arm64 and a `checksums.txt`:

```sh
VERSION=v1.0.0
curl -fsSLO "https://github.com/tentens-tech/bigquery-exporter/releases/download/${VERSION}/bigquery-exporter_${VERSION}_linux_amd64.tar.gz"
tar xzf "bigquery-exporter_${VERSION}_linux_amd64.tar.gz" bigquery-exporter
PROJECT_ID=my-project JOBS_DIR=./jobs ./bigquery-exporter
```

### Go

```sh
go install github.com/tentens-tech/bigquery-exporter@latest
```

A binary from `go install` reports the version `dev`.

## Configuration

The exporter is configured with environment variables. An empty variable is the same as an unset one. The only flag is
`-version`, it prints the version and exits.

| Variable | Default | Description |
| --- | --- | --- |
| `PROJECT_ID` | required | Project that runs the queries and pays for them |
| `METRICS_PROJECT_IDS` | value of `PROJECT_ID` | Comma-separated list. Only jobs with one of these values in `project_id` are loaded |
| `JOBS_DIR` | `metrics` | Directory with the job files. The default is relative to the working directory, in the image it is `/app/metrics` |
| `LOG_LEVEL` | `info` | `debug`, `info`, `warn` or `error`. `debug` also logs the text of every query |
| `METRICS_PATH` | `/metrics` | Path of the metrics. It can't be `/health` |
| `METRICS_PORT` | `8080` | Port of the HTTP server |
| `LISTEN_ADDRESS` | all interfaces | Address of the HTTP server without the port, e.g. `127.0.0.1` |
| `QUERY_TIMEOUT` | `10m` | Time limit of one run of a job: the query and the reading of its rows. A Go duration of at least `1s` |
| `MAX_CONCURRENT_QUERIES` | `4` | How many jobs run at the same time, the others wait |
| `MAX_BYTES_BILLED` | `0`, no limit | BigQuery rejects a query that would bill more bytes than this, see [Cost control](#cost-control) |
| `BIGQUERY_EMULATOR_HOST` | none | **For tests only.** Address of a BigQuery emulator. Requests are sent there without authentication |

Credentials come from [Application Default Credentials](https://cloud.google.com/docs/authentication/application-default-credentials):
the file in `GOOGLE_APPLICATION_CREDENTIALS`, the file of `gcloud auth application-default login`, or the service
account of the machine or pod.

The exporter exits with status 1 when the configuration is invalid, when any job file is invalid, or when no job is
selected. It checks everything first and reports all the errors it finds. Logs are JSON on standard output.

## Job files

The exporter reads all `.yaml` and `.yml` files in `JOBS_DIR` and its subdirectories. It skips files and directories
that start with a dot, and follows links to files and directories. Files are read once, at the start: restart the
exporter after a change.

```yaml
project_id: my-project
name: table_storage
description: Rows and last write time of BigQuery tables
type: gauge
period: 1h
prefix: table_
labels:
  - dataset
  - table_name
query: |
  SELECT
    table_schema AS dataset,
    table_name,
    total_rows,
    storage_last_modified_time AS last_modified_timestamp_seconds
  FROM `region-us`.INFORMATION_SCHEMA.TABLE_STORAGE
  WHERE NOT deleted
  ORDER BY total_logical_bytes DESC
  LIMIT 100
```

| Field | Required | Description |
| --- | --- | --- |
| `project_id` | yes | Selects the job, see below. It doesn't change where the query runs |
| `name` | yes | Name of the job in logs and self metrics. It must be unique among the selected jobs |
| `type` | yes | `gauge` or `counter`, for all metrics of the job |
| `period` | yes | How often the query runs, e.g. `5m`, `1h30m` or `24h` |
| `query` | yes | The query, in GoogleSQL |
| `labels` | no | Columns that become labels. All other columns become metrics |
| `prefix` | no | Added to the metric names after `bq_` |
| `description` | no | Help text of all metrics of the job |

- **One job per file.** An unknown field is an error, so a typo can't go unnoticed.
- **`period` is a [Go duration](https://pkg.go.dev/time#ParseDuration).** The largest unit is the hour: write `24h`,
  because `1d` is an error. The minimum is one minute. A shorter period is raised to `1m` with a warning in the log.
- **`project_id` only selects jobs.** A job is loaded when its `project_id` is in `METRICS_PROJECT_IDS`. So one
  directory can hold the jobs of several exporters. The query always runs in `PROJECT_ID`, and `PROJECT_ID` pays.
  Files of jobs that are not selected must be valid too.
- **Name the project in the query** to read data of another project: `` `other-project.dataset.table` `` or
  `` `other-project`.`region-us`.INFORMATION_SCHEMA.JOBS ``. Without it, BigQuery uses `PROJECT_ID`.
- **There is no location setting.** BigQuery finds the location from the tables in the query. For
  `INFORMATION_SCHEMA` views, put the region in the query, e.g. `` `region-eu` ``.

## From rows to metrics

Each row gives one series for each metric column. The metric name is `bq_` + `prefix` + column name. No underscore is
added between them, so end the prefix with one.

| dataset | table_name | total_rows | last_modified_timestamp_seconds |
| --- | --- | --- | --- |
| shop | orders | 1200 | 2026-01-01 00:00:00 UTC |

With the job above, this row becomes:

```text
bq_table_total_rows{dataset="shop",table_name="orders"} 1200
bq_table_last_modified_timestamp_seconds{dataset="shop",table_name="orders"} 1.7672256e+09
```

Give every column a name with `AS`. The query must return all the columns in `labels` and at least one more. Names are
case-sensitive.

### Type conversion

| BigQuery type | As a metric | As a label |
| --- | --- | --- |
| `INT64` | The number | The number |
| `FLOAT64` | The number, `NaN` and infinity too | Large values look like `1e+06` |
| `NUMERIC`, `BIGNUMERIC` | The nearest float | A fraction such as `5/2`. Use `CAST(x AS STRING)` |
| `BOOL` | `1` or `0` | `true` or `false` |
| `TIMESTAMP` | Unix time in seconds | Like `2026-01-01 00:00:00 +0000 UTC`. Use `FORMAT_TIMESTAMP` |
| `STRING` | Parsed as a number, an error if it isn't one | The text. Invalid UTF-8 is replaced |
| `DATE` | Error | Like `2026-01-01` |
| `STRUCT` | Error | Error |
| `NULL` | No series | `<nil>`. Use `IFNULL(x, '')` |

Other types, such as `DATETIME`, `TIME`, `BYTES` and arrays, can't be metrics. Convert them in the query.
One value that can't be converted fails the whole run. There are no partial results.

Avoid the labels `job` and `instance`. Prometheus sets them itself and renames yours to `exported_job` and
`exported_instance`.

### Rows with the same labels

Prometheus allows one value per label set. The exporter merges rows with the same labels:

- **Gauge**: the last row wins. BigQuery doesn't promise an order of rows without `ORDER BY`.
- **Counter**: the values are added.
- **`NULL`** removes the value collected so far, for both types. A counter starts again from the next row.

It is better to use `GROUP BY` on all the label columns, so that this never happens.

### Counters

Use `type: counter` for a value that only grows, and end the column name with `_total`. The exporter exports the number
from the query as it is. It doesn't add up the results of different runs. So a count over a moving window, such as
"the last hour", is a gauge.

A count since midnight can be a counter: Prometheus treats the drop at midnight as a counter reset, see
[finished_jobs.yaml](examples/jobs/finished_jobs.yaml). A negative value or `NaN` fails the run.

### One metric name belongs to one job

Two jobs can't export the same metric name, even with different labels. The first job that gets a result owns the name.
The other job fails with `metric ... is already exported by job ...`. Which job is first can change after a restart, so
use a different `prefix` for every job.

## Schedule and failures

All jobs run once at the start, at most `MAX_CONCURRENT_QUERIES` at the same time. Then each job runs once per period.
If a run takes longer than the period, the missed runs are skipped.

A new result replaces the old one as a whole. Series that are not in it disappear. An empty result is a success and
removes all series of the job.

When a run fails:

- The last good result stays on `/metrics`. It can be old, so [alert on stale jobs](#self-metrics-and-alerts).
- `bigquery_exporter_collect_errors_total` grows, and the error is logged.
- **If the query failed**, the exporter tries again after 1 minute, then after 2, 4, 8 minutes and so on, but never
  later than the next normal run. This covers all errors from BigQuery: no permission, a mistake in the SQL, the byte
  limit, a timeout.
- **If the result can't be exported**, for example a missing label column or a text in a metric column, there is no
  early retry. The same query would only cost money again. The job runs again after its period.

Results are only in memory. After a restart, a job has no metrics until its first query is done.

## Endpoints

| Path | Description |
| --- | --- |
| `/metrics` | Prometheus metrics, the path can be changed with `METRICS_PATH` |
| `/health` | Always `200 ok` while the process serves HTTP. It doesn't show failed queries, use the self metrics for that |
| `/` | A page with a link to the metrics |

## Self metrics and alerts

| Metric | Type | Description |
| --- | --- | --- |
| `bigquery_exporter_collect_errors_total{job_name}` | counter | Failed runs of the job |
| `bigquery_exporter_last_success_timestamp_seconds{job_name}` | gauge | Unix time of the last good run. Missing until the first one |
| `bigquery_exporter_last_collect_duration_seconds{job_name}` | gauge | Duration of the last run, good or failed |
| `bigquery_exporter_build_info{version,goversion}` | gauge | Always `1` |

The Go runtime (`go_*`), process (`process_*`) and scrape handler (`promhttp_*`) metrics are exported as well.

The label `job_name` is the `name` of the job file. It is not `job`, which Prometheus sets to the name of the scrape job.

```yaml
groups:
  - name: bigquery-exporter
    rules:
      # The job fails now
      - alert: BigQueryExporterJobFailing
        expr: increase(bigquery_exporter_collect_errors_total[30m]) > 0
        for: 15m
        labels:
          severity: warning
        annotations:
          summary: "BigQuery job {{ $labels.job_name }} fails"

      # The job never had a good run since the start of the exporter
      - alert: BigQueryExporterJobNeverSucceeded
        expr: bigquery_exporter_collect_errors_total > 0 unless bigquery_exporter_last_success_timestamp_seconds
        for: 15m
        labels:
          severity: warning
        annotations:
          summary: "BigQuery job {{ $labels.job_name }} has no result"

      # The metrics are old. Use two or three periods of the job as the limit
      - alert: BigQueryExporterJobStale
        expr: time() - bigquery_exporter_last_success_timestamp_seconds{job_name="table_storage"} > 3 * 3600
        labels:
          severity: warning
        annotations:
          summary: "BigQuery job {{ $labels.job_name }} had no good run for {{ $value | humanizeDuration }}"
```

The stale alert is the most important one. The period is not a metric, so write one rule for each group of jobs with
the same period. The failing alert can resolve while a job with a long period still fails, because its retries become
rare.

## IAM roles

| Role | Grant it on | Needed for |
| --- | --- | --- |
| `roles/bigquery.jobUser` | The project in `PROJECT_ID` | Running queries, always needed |
| `roles/bigquery.dataViewer` | The datasets that the queries read | Reading tables and views, and `INFORMATION_SCHEMA.PARTITIONS` |
| `roles/bigquery.resourceViewer` | The project whose jobs you read | `INFORMATION_SCHEMA.JOBS` views |
| `roles/bigquery.metadataViewer` | The project whose tables you read | `INFORMATION_SCHEMA.TABLE_STORAGE`, without access to the data |

Google public datasets need only `roles/bigquery.jobUser`.

Grant `dataViewer` on single datasets and not on the project. Then a job can't read anything else:

```sql
GRANT `roles/bigquery.dataViewer`
ON SCHEMA `example-project`.example_dataset
TO "serviceAccount:bigquery-exporter@example-project.iam.gserviceaccount.com";
```

See [BigQuery IAM roles](https://cloud.google.com/bigquery/docs/access-control) for the permissions of each role.

## Cost control

Every run of a job is a normal BigQuery query, and `PROJECT_ID` pays for it. With on-demand pricing a query bills at
least 10 MB. A job with `period: 5m` runs 288 times a day, so it bills at least 2.9 GB a day, even on a tiny table.

- **Set `MAX_BYTES_BILLED`.** BigQuery then rejects a more expensive query before it runs, for free. The limit is for
  one query, not for a day. A value below `10485760` (10 MiB) rejects every query that isn't free. For clustered tables
  BigQuery compares its upper estimate, so a query can be rejected although it would bill less.
- **Filter on the partition column.** `INFORMATION_SCHEMA.JOBS` is partitioned by `creation_time`: without a filter on
  it, a query can read up to 180 days of history. `LIMIT` doesn't make a query on a normal table cheaper.
- **Select only the columns you need.** BigQuery bills the columns that a query reads.
- **Choose a long period.** Data that is loaded once a day doesn't need a query every five minutes.
- **Know the query cache.** The exporter leaves it on. The same query on unchanged tables is free for about 24 hours.
  It doesn't work for queries with `CURRENT_TIMESTAMP()` or `CURRENT_DATE()`, for `INFORMATION_SCHEMA` views, and for
  tables with recent streaming inserts.
- **Every start runs every query once.** A pod that restarts in a loop also runs its queries in a loop.
- **A stopped exporter doesn't cancel its queries.** A query that runs in BigQuery at that moment can finish and be
  billed. `QUERY_TIMEOUT` is also sent to BigQuery as the time limit of the query.
- **An unreachable BigQuery is reported late.** The client library retries network errors until `QUERY_TIMEOUT`. Only
  then does the exporter count and log the error. The waiting jobs also hold the slots of `MAX_CONCURRENT_QUERIES`.

For a limit per day, set a [custom quota](https://cloud.google.com/bigquery/docs/custom-quotas) on the project.
To see what a query reads before you add it, use a dry run:

```sh
bq query --use_legacy_sql=false --dry_run 'SELECT ...'
```

## Label cardinality and privacy

Every combination of label values is a new series in Prometheus, and the exporter keeps all of them in memory.

- Use labels with few values, such as a dataset, a state or a region. Don't use IDs, timestamps or free text.
- Use `ORDER BY ... LIMIT` in the query to keep only the most important rows.
- Watch the number of series: the log line `Collection finished` has it in `series`.

Labels are copied to Prometheus, to its backups, to dashboards and to alert messages. More people can read them there
than in BigQuery. Two columns of the `INFORMATION_SCHEMA.JOBS` views need care:

- `query` is the text of a query. It can contain personal data and secrets in its literals, and it is long. Use
  `query_info.query_hashes.normalized_literals` or `job_id` to find the query in BigQuery instead.
- `user_email` is personal data for users who are people. Export a count, or only the service accounts.

## Security

- **Job files are trusted code.** The exporter runs any SQL in them with the rights of its service account, also
  statements that change or delete data. Let only trusted people change them, and review them like code.
- **Give the service account only read roles**, see [IAM roles](#iam-roles). Then a bad job file can't change data.
- **`/metrics` has no authentication and no TLS.** It shows the results of your queries. Don't expose the port to the
  internet. Use a network policy, or `LISTEN_ADDRESS=127.0.0.1` for a local scraper.
- **Prefer Workload Identity to key files.** If you need a file, only the user of the exporter should be able to read
  it.
- **Logs can contain data.** Errors from BigQuery are logged as they are, and `LOG_LEVEL=debug` logs the queries.

Images and binaries are signed or attested. See [SECURITY.md](SECURITY.md) for how to verify them and how to report a
vulnerability in private.

## Development

```sh
make build         # build the binary
make test          # unit tests with the race detector
make fuzz          # fuzz tests, 30s each
make lint          # golangci-lint
make vuln          # govulncheck
make docker-build  # build the image
make e2e           # end-to-end tests in Docker
make clean         # remove build outputs
```

See [CONTRIBUTING.md](CONTRIBUTING.md) for the full workflow.

## Contributing

Contributions are welcome. Please read [CONTRIBUTING.md](CONTRIBUTING.md) and the [Code of Conduct](CODE_OF_CONDUCT.md)
first. Report security issues in private, see [SECURITY.md](SECURITY.md).

## License

Apache License 2.0, see [LICENSE](LICENSE).
