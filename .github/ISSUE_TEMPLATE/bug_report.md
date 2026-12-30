---
name: Bug Report
about: Create a report to help us improve bigquery-exporter
title: '[BUG] '
labels: bug
assignees: ''
---

## Bug Description

A clear and concise description of what the bug is.

## Steps to Reproduce

1. Run bigquery-exporter with the environment '...'
2. Use the job file '...'
3. Observe '...'
4. See error

## Expected Behavior

A clear and concise description of what you expected to happen.

## Actual Behavior

A clear and concise description of what actually happened.

## Environment Information

- **bigquery-exporter Version**: [output of `bigquery-exporter -version`, image tag or commit]
- **Runtime**: [e.g., Kubernetes 1.31, Docker 27, bare Linux]
- **Architecture**: [e.g., amd64, arm64]

## Configuration

The environment variables you run bigquery-exporter with. Replace private project IDs:

```text
PROJECT_ID=my-project
```

## Job File

The job file that causes the problem. Replace private project, dataset, table and column names:

```yaml
project_id: my-project
name: example
description: Example job
period: 1h
type: gauge
labels: [status]
query: |
  SELECT status, COUNT(*) AS orders FROM `my-project.my_dataset.my_table` GROUP BY status
```

## Metrics

The relevant lines of `/metrics`, if any:

```text
bigquery_exporter_collect_errors_total{job_name="example"} 1
```

## Logs

Include relevant logs (run with `LOG_LEVEL=debug` if possible). Remove credentials and private names:
debug logs contain the full SQL queries, and BigQuery errors can contain project and table names.

```text
Paste logs here
```

## Additional Context

Add any other context about the problem here.

## Checklist

- [ ] I have searched existing issues to ensure this is not a duplicate
- [ ] I have included the exporter version, the job file and logs
- [ ] I have removed credentials and private names from the job file, the configuration and the logs
