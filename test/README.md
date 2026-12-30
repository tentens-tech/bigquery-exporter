# Tests

```sh
make test                         # unit tests: race detector, writes coverage.out
make fuzz                         # fuzz the job file parser, 30s
make lint                         # golangci-lint
make e2e                          # end-to-end tests in docker (about two minutes)
make e2e SUITES="metrics outage"  # selected e2e suites
test/e2e/run.sh -l                # list the e2e suites
```

## Unit tests

`go test -race ./...` (what `make test` runs). They live next to the code and need only Go.

## End-to-end tests

[`e2e/run.sh`](e2e/run.sh) tests the real docker image the way it is deployed, against the
[BigQuery emulator](https://github.com/goccy/bigquery-emulator). It needs docker, bash and network access to pull
images. It doesn't need a Google Cloud project or credentials, and never calls BigQuery.

What it does:

1. Builds the image from [`deployment/docker/Dockerfile`](../deployment/docker/Dockerfile) (`bigquery-exporter:e2e`)
   and a tools image ([`e2e/tools.Dockerfile`](e2e/tools.Dockerfile): `curl` and `jq`).
2. Starts the emulator with the tables of [`e2e/seed.yaml`](e2e/seed.yaml). Its image is pinned by digest in `run.sh`
   (`EMULATOR_IMG`; Dependabot does not update it).
3. Runs the suites at the same time: the shortest period of a job is one minute, and two suites have to wait for it.
   The output is printed suite by suite, so `refresh` and `outage` show up last.
4. For every case starts the exporter like in production (read-only root filesystem, non-root, `--cap-drop ALL`,
   `no-new-privileges`) with the job files of a directory in [`e2e/jobs`](e2e/jobs). A *tools* container shares its
   network namespace and reads `/metrics` with `curl`, like a second container in the same pod.
5. Asserts on the `/metrics` page, the logs and the exit code.
6. Removes its containers and network on exit, also on failure or Ctrl-C. The images stay.

### Suites

| Suite | What it checks |
| --- | --- |
| `image` | non-root uid, exposed port, OCI labels, no shell, `-version`, collects with a read-only filesystem and no capabilities |
| `config` | exit code 1 and a message that names the problem for: no `PROJECT_ID`, invalid variables, a missing or empty jobs directory, no job of the selected projects, invalid job files; `METRICS_PORT`, `METRICS_PATH`, `JOBS_DIR`, `METRICS_PROJECT_IDS` |
| `metrics` | `/health`, `/`; gauge and counter, labels, INT64, FLOAT64 and NUMERIC, NULL metric and NULL label, an empty result, a query that fails next to jobs that work, self-metrics |
| `shutdown` | SIGTERM and SIGINT exit with code 0, also while a query is running |
| `refresh` | the second collection updates values, removes the series of deleted rows and adds new ones; a period below one minute is raised |
| `outage` | an exporter started without BigQuery answers `/health` and retries a job after one minute; when BigQuery goes away later, the last values stay and the errors are counted |

### Environment

| Variable | Meaning |
| --- | --- |
| `E2E_IMAGE` | image under test, default `bigquery-exporter:e2e` (built from the working tree unless `E2E_NO_BUILD` is set) |
| `E2E_NO_BUILD=1` | skip building, use the existing `E2E_IMAGE` and tools images |
| `E2E_KEEP=1` | keep containers and the network for debugging |
| `E2E_LOGDIR` | where the exporter and emulator logs are saved, default `test/e2e/.logs` |

A failed check prints the last regular expression that was looked for and the lines the exporter exposes for that
metric. To remove what `E2E_KEEP=1` left behind:

```sh
docker rm -f $(docker ps -aq --filter label=e2e.run)
docker network prune --filter label=e2e.run
```

### Adding a case

Add checks to a suite, or a `suite_<name>` function to `run.sh` and the name to `SUITES`. Put job files into a
directory in `e2e/jobs` and tables into `e2e/seed.yaml`. Use invented names and data only.

| Helper | Use |
| --- | --- |
| `start <name> <jobs> [docker run args]` | start an exporter with the files of `e2e/jobs/<jobs>` |
| `finish` | save its log and remove it |
| `rejects <desc> <text> [docker run args]` | the exporter exits with code 1 and logs the text |
| `check <desc> <command>` | the command succeeds |
| `waitcheck <desc> <seconds> <command>` | the command succeeds within the time |
| `has <regex>`, `lacks <regex>` | a line of `/metrics` matches, no line matches |
| `has_log <text>` | the exporter logged the text |
| `emulator <host>`, `wait_emulator <host>` | start another emulator, for a suite that stops it |
| `sql <host> <statement>` | run a statement in an emulator (`bigquery` is the shared one) |

The suites share the `bigquery` emulator, so a suite that changes a table needs its own table. A suite that waits for
a second collection takes over a minute: put such checks into `refresh` or `outage` if they fit there.

### Limits of the emulator

- It reports an invalid query as `jobInternalError`. The BigQuery client retries that until `QUERY_TIMEOUT`, so the
  `metrics` suite sets a short one. BigQuery reports `invalidQuery`, which fails at once.
- Authentication, permissions, `MAX_BYTES_BILLED` and the cost of a query can't be tested with it.
