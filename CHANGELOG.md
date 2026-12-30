# Changelog

All notable changes to this project are documented in this file.
The format follows [Keep a Changelog](https://keepachangelog.com/en/1.1.0/),
and the project uses [Semantic Versioning](https://semver.org/).

## [1.0.0] - Unreleased

First release.

### Added

- Jobs in YAML files: a BigQuery query, a period, label columns and a metric type (`gauge` or `counter`). Every column
  that is not a label becomes a metric named `bq_<prefix><column>`.
- Strict checks at the start: an unknown field, an invalid value or a job name that is used twice stops the exporter
  with a message that names the file.
- A schedule for each job with a minimum period of one minute. `MAX_CONCURRENT_QUERIES` limits the queries that run at
  the same time.
- Scrapes return the last good result and never run a query. A failed run keeps the last good result.
- Early retries of failed queries after 1, 2, 4 minutes and so on, up to the period of the job. A result that can't be
  exported is not retried early.
- Cost and time limits for each query: `MAX_BYTES_BILLED` and `QUERY_TIMEOUT`.
- `METRICS_PROJECT_IDS` selects jobs by their `project_id`, so several exporters can share one directory. `PROJECT_ID`
  runs the queries and pays for them.
- Self metrics `bigquery_exporter_collect_errors_total`, `bigquery_exporter_last_success_timestamp_seconds`,
  `bigquery_exporter_last_collect_duration_seconds` and `bigquery_exporter_build_info`.
- `/metrics` and `/health` endpoints and a landing page on `/`.
- JSON logs with the level in `LOG_LEVEL`.
- Container image `ghcr.io/tentens-tech/bigquery-exporter` for linux/amd64 and linux/arm64. It is based on
  `distroless/static`, runs as UID:GID `1010:1010` and works with a read-only root filesystem. It is signed with
  cosign and has an SBOM and a provenance attestation.
- Release binaries for linux/amd64 and linux/arm64.
- Example jobs, a docker compose file and a Kubernetes manifest with GKE Workload Identity.

[1.0.0]: https://github.com/tentens-tech/bigquery-exporter/releases/tag/v1.0.0
