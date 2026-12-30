# Contributing to bigquery-exporter

Thank you for your interest in bigquery-exporter! This document explains how to build, test and change it.

## Table of Contents

- [Code of Conduct](#code-of-conduct)
- [Getting Started](#getting-started)
- [Development Setup](#development-setup)
- [Making Changes](#making-changes)
- [Testing](#testing)
- [Submitting Changes](#submitting-changes)
- [Releases](#releases)
- [Style Guidelines](#style-guidelines)
- [Project Structure](#project-structure)
- [Community](#community)

## Code of Conduct

This project and everyone participating in it is governed by our [Code of Conduct](CODE_OF_CONDUCT.md). By participating, you are expected to uphold this code.

## Getting Started

### Prerequisites

- Go (the version from [go.mod](go.mod))
- Docker (for the image and the end-to-end tests)
- [golangci-lint](https://golangci-lint.run/) v2
- Linux or macOS

You don't need a Google Cloud account for the tests.

### Fork and Clone

```bash
# Fork the repository on GitHub, then clone your fork
git clone https://github.com/YOUR_USERNAME/bigquery-exporter.git
cd bigquery-exporter

# Add upstream remote
git remote add upstream https://github.com/tentens-tech/bigquery-exporter.git
```

## Development Setup

### Install Dependencies

```bash
# Download Go modules
go mod download

# Optional: install the pre-commit hooks
pre-commit install
```

### Build the Project

```bash
# Build the binary
make build

# Build the Docker image
make docker-build

# Remove build outputs
make clean
```

### Run Locally

This runs real queries in your project, and your project pays for them:

```bash
gcloud auth application-default login
PROJECT_ID=my-project METRICS_PROJECT_IDS=example-project JOBS_DIR=examples/jobs \
  MAX_BYTES_BILLED=1073741824 LOG_LEVEL=debug go run .

# in another shell
curl -s localhost:8080/metrics | grep ^bq_
```

## Making Changes

### Branch Naming

Use descriptive branch names:

- `feature/add-query-labels`
- `fix/retry-delay`
- `docs/update-job-fields`
- `refactor/cleanup-snapshot`

### Commit Messages

Follow the conventional commits specification:

```text
type(scope): short description

Longer description if needed.

Fixes #123
```

Types:

- `feat`: New feature
- `fix`: Bug fix
- `docs`: Documentation changes
- `refactor`: Code refactoring
- `test`: Adding or updating tests
- `chore`: Maintenance tasks

### Adding Options

When you add an environment variable, a job field or a self metric:

1. Document it in the [README](README.md) and in the [CHANGELOG](CHANGELOG.md)
2. Cover it with a unit or e2e test
3. Keep it backwards compatible, or describe the migration in the pull request. Renaming a metric or a label
   breaks dashboards and alerts: add the new one next to the old one instead

### Adding an Example Job

- Use only `INFORMATION_SCHEMA` views and [Google public datasets](https://cloud.google.com/bigquery/public-data).
- Use placeholders such as `example-project`. Never use names or data of a real company.
- Keep it cheap: filter on the partition column and choose a long period.
- Name the IAM roles that it needs in a comment.

## Testing

### Unit Tests

```bash
make test

# Run tests for a specific package
go test -race -v ./pkg/job/...
```

Unit tests must not call BigQuery. Use a fake `job.Querier` instead.

### Fuzz Tests

The fuzz test covers the parser of the job files:

```bash
make fuzz                 # 30s
make fuzz FUZZTIME=5m     # longer
```

A failing input is saved under `testdata/fuzz/` of the package. Commit it with the fix, so it stays a regression test.

### End-to-end Tests

The e2e tests run the real image in Docker the way it runs in production (read-only root filesystem, non-root user,
no capabilities). They use a [BigQuery emulator](https://github.com/goccy/bigquery-emulator), not the real BigQuery:

```bash
make e2e
```

## Submitting Changes

### Before Submitting

1. Ensure all tests pass:

   ```bash
   make test
   make e2e
   ```

2. Run linting and the vulnerability check:

   ```bash
   make lint
   make vuln
   gofmt -l .
   go mod tidy
   ```

3. Check for uncommitted changes:

   ```bash
   git status
   ```

### Pull Request Process

1. Update documentation if needed
2. Add tests for new functionality
3. Ensure the CI pipeline passes (the required check is "CI Result")
4. Request review from maintainers
5. Address review feedback
6. Once approved, a maintainer will merge your PR

### Pull Request Checklist

- [ ] Tests pass locally
- [ ] Code follows style guidelines
- [ ] Documentation updated (if applicable)
- [ ] Behavior changes are described in the PR
- [ ] No private project names, queries or data

## Releases

Releases are made by maintainers. Pushing a `vX.Y.Z` tag runs the release workflow, which:

- runs the unit tests;
- builds linux/amd64 and linux/arm64 binaries and attaches them with `checksums.txt` to a GitHub release;
- pushes a multi-arch image to `ghcr.io/tentens-tech/bigquery-exporter` tagged `vX.Y.Z`, `vX.Y`, `vX` and `latest`
  (a prerelease gets only its full tag);
- attaches an SBOM and provenance attestations, and signs the image with cosign (keyless).

Before the tag, set the date of the version in [CHANGELOG.md](CHANGELOG.md).

```bash
git tag -s vX.Y.Z -m "vX.Y.Z"
git push origin vX.Y.Z
```

Tags with a suffix, such as `v1.1.0-rc.1`, are published as prereleases.

## Style Guidelines

### Go Code

- Follow the [Go Code Review Comments](https://go.dev/wiki/CodeReviewComments)
- Use `gofmt` for formatting
- Keep functions focused and small
- Add comments for exported functions and types
- Log with `log/slog`, like the existing code
- Don't put values from query results into errors or logs, they can be private

### Documentation

- Use clear, simple language and short sentences
- Include examples where helpful
- Keep the README up to date

### GitHub Actions

- Pin every action by full commit SHA with a version comment
- Give every workflow and job the least permissions it needs

## Project Structure

```text
bigquery-exporter/
├── main.go             # Entry point: configuration, HTTP server, shutdown
├── deployment/docker/  # Dockerfile
├── examples/           # Example jobs, docker compose and Kubernetes
├── pkg/
│   ├── config/         # Environment variables
│   ├── exporter/       # Schedule, self metrics, HTTP handler
│   └── job/            # Job files, BigQuery client, rows to metrics
└── test/e2e/           # End-to-end tests in Docker
```

## Community

### Getting Help

- Open a [GitHub Issue](https://github.com/tentens-tech/bigquery-exporter/issues)
- Check existing issues
- Review the [documentation](README.md)

### Reporting Bugs

Use the [bug report template](.github/ISSUE_TEMPLATE/bug_report.md) and include:

- Steps to reproduce
- Expected vs actual behavior
- The version (`bigquery-exporter -version` or the image tag)
- The job file and relevant logs, without private data

Report security vulnerabilities privately, see [SECURITY.md](SECURITY.md).

### Requesting Features

Use the [feature request template](.github/ISSUE_TEMPLATE/feature_request.md) and describe:

- The problem you're trying to solve
- Your proposed solution
- Alternative approaches considered

## License

By contributing to this project, you agree that your contributions will be licensed under the Apache License 2.0.

---

Thank you for contributing!
