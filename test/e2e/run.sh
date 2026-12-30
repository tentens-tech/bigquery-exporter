#!/usr/bin/env bash
# End-to-end tests of bigquery-exporter in docker, against the BigQuery
# emulator (https://github.com/goccy/bigquery-emulator).
#
#   test/e2e/run.sh                  # all suites
#   test/e2e/run.sh metrics outage   # selected suites
#   test/e2e/run.sh -l               # list suites
#
# Env: E2E_IMAGE      image under test (default bigquery-exporter:e2e)
#      E2E_NO_BUILD=1 reuse the images instead of building them
#      E2E_KEEP=1     keep containers and the network after the run
#      E2E_LOGDIR     where container logs are saved (default test/e2e/.logs)
#
# The suites run at the same time, because some of them wait for the second
# collection of a job and the shortest period is one minute. Their output is
# printed in order.
#
# Every exporter runs like in production (read-only root filesystem, non-root,
# no capabilities) next to a "tools" container that shares its network
# namespace and reads /metrics with curl, like a second container in the pod.
#
# Checks pass single-quoted commands to eval on purpose (SC2016), and suites
# and helpers are called indirectly (SC2317, SC2329).
# shellcheck disable=SC2016,SC2317,SC2329
set -euo pipefail

REPO=$(cd "$(dirname "$0")/../.." && pwd)
E2E=$REPO/test/e2e
IMG=${E2E_IMAGE:-bigquery-exporter:e2e}
TIMG=bigquery-exporter-e2e-tools:latest
LOGDIR=${E2E_LOGDIR:-$E2E/.logs}
SUITES=(image config metrics shutdown refresh outage)

# Pinned by digest. Dependabot does not scan this script, so it only changes
# on purpose. To update, resolve the new digest with
#   docker buildx imagetools inspect ghcr.io/goccy/bigquery-emulator:<version>
EMULATOR_IMG=ghcr.io/goccy/bigquery-emulator:0.8.1@sha256:f4e428d265a93dc5ce36c294e1c584c7c9b384117d47ab8ddbb63d8d50b7f393

# Unique prefix, so concurrent runs don't collide
RUN=bqe-e2e-$$
NET=$RUN-net
PASS=0
FAIL=0
FAILED=()
SUITE=
CUR=
LAST_RE=
PIDS=()

# ---------------------------------------------------------------- helpers

ok()  { echo "  PASS: $*"; PASS=$((PASS + 1)); }
bad() {
  echo "  FAIL: $*"; FAIL=$((FAIL + 1)); FAILED+=("$SUITE: $*")
  # show what the exporter exposes for the metric that was checked last
  if [ -n "$LAST_RE" ] && [ -n "$CUR" ]; then
    local stem=${LAST_RE#^}; stem=${stem%%[\\{ ]*}
    echo "    last regex: $LAST_RE"
    echo "    actual:     $(metrics 2>&1 | grep -F -- "$stem" | tr '\n' '|')"
  fi
}
# check <desc> <command...>
check() {
  local desc=$1; shift
  if "$@" >/dev/null 2>&1; then ok "$desc"; else bad "$desc"; fi
}
# waitcheck <desc> <seconds> <command...>: retry the command every half second
waitcheck() {
  local desc=$1 end=$((SECONDS + $2)); shift 2
  while :; do
    if "$@" >/dev/null 2>&1; then ok "$desc"; return; fi
    [ "$SECONDS" -lt "$end" ] || break
    sleep 0.5
  done
  bad "$desc"
}

# All helpers act on the current exporter $CUR and its tools container $CUR-tools
tools()    { docker exec "$CUR-tools" "$@"; }
# page <path>: a page of the current exporter
# (requests time out, so a hanging exporter fails a check instead of blocking it)
page()     { tools curl -sf -m 5 "localhost:8080$1"; }
metrics()  { page /metrics; }
# has <regex>: the /metrics page has a line matching the extended regex
has()      { LAST_RE=$1; metrics | grep -E -- "$1"; }
# lacks <regex>: /metrics was read and has no line matching the regex
lacks()    { LAST_RE=$1; local m; m=$(metrics) || return 1; ! grep -E -- "$1" <<<"$m"; }
# page_has <path> <text>
page_has() { page "$1" | grep -F -- "$2"; }
healthy()  { [ "$(page /health)" = ok ]; }
# code <expected> <url>
code()     { [ "$(tools curl -s -m 5 -o /dev/null -w '%{http_code}' "$2")" = "$1" ]; }
logs()     { docker logs "$CUR" 2>&1; }
has_log()  { logs | grep -F -- "$1"; }
running()  { [ "$(docker inspect -f '{{.State.Running}}' "$CUR" 2>/dev/null)" = true ]; }
stopped()  { ! running; }
exit_code() { [ "$(docker inspect -f '{{.State.ExitCode}}' "$CUR")" = "$1" ]; }

# create <name> [docker run args...]: a hardened exporter. Sets $CUR.
create() {
  CUR=$RUN-$1; shift
  LAST_RE=  # a failure report shows the metric of this exporter only
  docker run -d --name "$CUR" --network "$NET" --label e2e.run="$RUN" \
    --read-only --cap-drop ALL --security-opt no-new-privileges \
    "$@" "$IMG" >/dev/null
}
# start <name> <jobs> [docker run args...]
# Starts an exporter with the files of jobs/<jobs> and the tools container that
# shares its network namespace.
start() {
  local name=$1 jobs=$2; shift 2
  create "$name" -v "$E2E/jobs/$jobs:/app/metrics:ro" \
    -e PROJECT_ID=demo-project -e BIGQUERY_EMULATOR_HOST=bigquery:9050 "$@"
  docker run -d --name "$CUR-tools" --network "container:$CUR" --label e2e.run="$RUN" \
    "$TIMG" sleep 3600 >/dev/null
}
# finish: save the logs and remove the exporter and the tools
finish() {
  docker logs "$CUR" >"$LOGDIR/$CUR.log" 2>&1 || true
  [ -n "${E2E_KEEP:-}" ] && return 0
  docker rm -f "$CUR-tools" "$CUR" >/dev/null 2>&1 || true
}
# rejects <desc> <text> [docker run args...]: the exporter exits with code 1
# and logs the text
rejects() {
  local desc=$1 text=$2; shift 2
  REJECTED=$((${REJECTED:-0} + 1))
  create "rejects-$REJECTED" "$@"
  waitcheck "$desc: exits" 15 stopped
  check "$desc: exit code 1" exit_code 1
  check "$desc: says why" has_log "$text"
  finish
}

# emulator <host>: start a BigQuery emulator with the data of seed.yaml. The
# data is in memory: a restart brings the initial data back.
emulator() {
  docker run -d --name "$RUN-$1" --network "$NET" --network-alias "$1" --label e2e.run="$RUN" \
    -v "$E2E/seed.yaml:/seed.yaml:ro" \
    "$EMULATOR_IMG" --project=demo-project --data-from-yaml=/seed.yaml >/dev/null
}
# sql <host> <statement>: run a statement in an emulator
sql() {
  docker exec "$RUN-sql" sh -c \
    'jq -n --arg q "$2" "{query: \$q, useLegacySql: false}" |
     curl -sf -m 30 -H "Content-Type: application/json" -d @- \
       "http://$1:9050/bigquery/v2/projects/demo-project/queries"' sh "$1" "$2"
}
# wait_emulator <host>: the first query of an emulator takes a few seconds, so
# run it here and not in the exporter
wait_emulator() {
  local i
  for ((i = 0; i < 60; i++)); do
    sql "$1" 'SELECT COUNT(*) FROM shop.stock' >/dev/null 2>&1 && return 0
    sleep 1
  done
  echo "the BigQuery emulator $1 doesn't answer" >&2
  docker logs "$RUN-$1" >&2 || true
  return 1
}

cleanup() {
  local rc=$? i id
  trap - EXIT INT TERM
  for i in ${PIDS[@]+"${PIDS[@]}"}; do kill "$i" 2>/dev/null || true; done
  wait 2>/dev/null || true
  for id in $(docker ps -aq --filter "label=e2e.run=$RUN" --filter "ancestor=$EMULATOR_IMG" 2>/dev/null); do
    docker logs "$id" >"$LOGDIR/$(docker inspect -f '{{slice .Name 1}}' "$id").log" 2>&1 || true
  done
  if [ -z "${E2E_KEEP:-}" ]; then
    # a suite that was interrupted may still be creating a container
    for ((i = 0; i < 5; i++)); do
      # shellcheck disable=SC2046
      docker rm -f $(docker ps -aq --filter "label=e2e.run=$RUN") >/dev/null 2>&1 || true
      docker network rm "$NET" >/dev/null 2>&1 && break
      docker network inspect "$NET" >/dev/null 2>&1 || break
      sleep 1
    done
  fi
  rm -rf "$TMP"
  exit "$rc"
}

# ---------------------------------------------------------------- suites

suite_image() {
  check "runs as 1010:1010" eval '[ "$(docker image inspect -f "{{.Config.User}}" "$IMG")" = 1010:1010 ]'
  check "exposes 8080" eval 'docker image inspect -f "{{json .Config.ExposedPorts}}" "$IMG" | grep -F 8080/tcp'
  check "OCI source label" eval 'docker image inspect -f "{{index .Config.Labels \"org.opencontainers.image.source\"}}" "$IMG" | grep -F /bigquery-exporter'
  check "OCI license label" eval '[ "$(docker image inspect -f "{{index .Config.Labels \"org.opencontainers.image.licenses\"}}" "$IMG")" = Apache-2.0 ]'
  # docker answers 127 when the program is not in the image
  check "no shell in the image" eval 'rc=0; docker run --rm --label e2e.run="$RUN" --entrypoint /bin/sh "$IMG" -c true || rc=$?; [ "$rc" = 127 ]'
  check "-version prints the version" eval 'docker run --rm --label e2e.run="$RUN" "$IMG" -version | grep -E "^(v?[0-9]|dev)"'

  start hardened metrics
  waitcheck "read-only, no capabilities, no-new-privileges: collects" 30 has '^bq_shop_orders_total 27$'
  check "the process runs as uid 1010" eval 'docker top "$CUR" -o uid,pid | grep -E "^ *1010 "'
  finish
}

suite_config() {
  local jobs=$E2E/jobs
  local env=(-e PROJECT_ID=demo-project -e BIGQUERY_EMULATOR_HOST=bigquery:9050)
  local valid=("${env[@]}" -v "$jobs/metrics:/app/metrics:ro")

  rejects "no PROJECT_ID" 'PROJECT_ID is not set' -v "$jobs/metrics:/app/metrics:ro"
  rejects "METRICS_PORT=http" 'METRICS_PORT=' "${valid[@]}" -e METRICS_PORT=http
  rejects "METRICS_PATH without a slash" 'METRICS_PATH=' "${valid[@]}" -e METRICS_PATH=metrics
  rejects "METRICS_PATH=/health" 'a path other than /health' "${valid[@]}" -e METRICS_PATH=/health
  rejects "LOG_LEVEL=loud" 'LOG_LEVEL=' "${valid[@]}" -e LOG_LEVEL=loud
  rejects "QUERY_TIMEOUT without a unit" 'QUERY_TIMEOUT=' "${valid[@]}" -e QUERY_TIMEOUT=30
  rejects "MAX_CONCURRENT_QUERIES=0" 'MAX_CONCURRENT_QUERIES=' "${valid[@]}" -e MAX_CONCURRENT_QUERIES=0
  rejects "MAX_BYTES_BILLED=-1" 'MAX_BYTES_BILLED=' "${valid[@]}" -e MAX_BYTES_BILLED=-1

  rejects "no jobs directory" 'read jobs directory: open metrics: no such file' "${env[@]}"
  rejects "JOBS_DIR that doesn't exist" '/nowhere' "${env[@]}" -e JOBS_DIR=/nowhere
  rejects "empty jobs directory" 'no jobs in metrics' "${env[@]}" -v "$jobs/empty:/app/metrics:ro"
  rejects "no job of the selected project" 'for project_id unknown-project' "${valid[@]}" -e METRICS_PROJECT_IDS=unknown-project

  rejects "job with an unknown key" 'typo.yaml: parse YAML' "${env[@]}" -v "$jobs/invalid/key:/app/metrics:ro"
  rejects "job with an unknown type" 'histogram.yaml: type' "${env[@]}" -v "$jobs/invalid/type:/app/metrics:ro"
  rejects "job with an invalid period" 'daily.yaml: period' "${env[@]}" -v "$jobs/invalid/period:/app/metrics:ro"
  rejects "job that is not YAML" 'broken.yaml: parse YAML' "${env[@]}" -v "$jobs/invalid/yaml:/app/metrics:ro"
  rejects "two jobs with one name" 'is already used in metrics/first.yaml' "${env[@]}" -v "$jobs/invalid/duplicate:/app/metrics:ro"

  start port metrics -e METRICS_PORT=9100 -e METRICS_PATH=/custom/metrics
  waitcheck "METRICS_PORT and METRICS_PATH are used" 15 \
    eval 'tools curl -sf -m 5 localhost:9100/custom/metrics | grep "^bigquery_exporter_build_info"'
  check "METRICS_PATH: /metrics is 404" code 404 localhost:9100/metrics
  check "METRICS_PATH: the landing page links to it" \
    eval 'tools curl -sf -m 5 localhost:9100/ | grep -F "href=\"/custom/metrics\""'
  check "METRICS_PORT: 8080 is closed" code 000 localhost:8080/health
  finish

  # JOBS_DIR, and the jobs of PROJECT_ID only
  start one-project empty -e JOBS_DIR=/jobs -v "$jobs/projects:/jobs:ro"
  waitcheck "JOBS_DIR: the job of PROJECT_ID runs" 30 has '^bq_demo_orders 15$'
  check "a job of another project is not loaded" lacks '^bigquery_exporter_collect_errors_total\{job_name="other"\}'
  finish

  start two-projects projects -e 'METRICS_PROJECT_IDS=demo-project, other-project'
  waitcheck "METRICS_PROJECT_IDS: two projects, the first job" 30 has '^bq_demo_orders 15$'
  waitcheck "METRICS_PROJECT_IDS: two projects, the second job" 30 has '^bq_other_orders 12$'
  finish

  start other-project projects -e METRICS_PROJECT_IDS=other-project
  waitcheck "METRICS_PROJECT_IDS: only the other project" 30 has '^bq_other_orders 12$'
  check "METRICS_PROJECT_IDS: PROJECT_ID is not added to it" lacks '^bigquery_exporter_collect_errors_total\{job_name="demo"\}'
  finish
}

suite_metrics() {
  # The emulator reports an invalid query as an internal error, which the
  # BigQuery client retries until QUERY_TIMEOUT
  start metrics metrics -e QUERY_TIMEOUT=20s
  waitcheck "/health" 15 healthy
  check "/ links to /metrics" page_has / 'href="/metrics"'
  check "unknown path is 404" code 404 localhost:8080/nope

  local job
  for job in sales totals channels returns; do
    waitcheck "job $job: collected" 30 has "^bigquery_exporter_last_success_timestamp_seconds\{job_name=\"$job\"\} [0-9.e+]+$"
  done

  check "gauge: type" has '^# TYPE bq_shop_orders gauge$'
  check "gauge: help is the description" has '^# HELP bq_shop_orders Sales by country and channel$'
  check "gauge: INT64" has '^bq_shop_orders\{channel="web",country="NL"\} 12$'
  check "gauge: FLOAT64" has '^bq_shop_revenue\{channel="web",country="NL"\} 340\.25$'
  check "gauge: NUMERIC" has '^bq_shop_tax\{channel="web",country="NL"\} 71\.45$'
  check "gauge: another row" has '^bq_shop_orders\{channel="app",country="PT"\} 7$'
  check "NULL label is <nil>" has '^bq_shop_orders\{channel="web",country="<nil>"\} 3$'
  check "NULL metric has no series" lacks '^bq_shop_revenue\{channel="app",country="SE"\}'
  check "NULL metric: the rest of the row is exported" has '^bq_shop_tax\{channel="app",country="SE"\} 1\.25$'

  check "counter: type" has '^# TYPE bq_shop_orders_total counter$'
  check "counter: without labels" has '^bq_shop_orders_total 27$'
  check "counter: rows with the same labels are summed" has '^bq_shop_channel_orders_total\{channel="web"\} 15$'

  check "empty result: no series" lacks '^bq_shop_returns'
  check "empty result: not an error" has '^bigquery_exporter_collect_errors_total\{job_name="returns"\} 0$'

  waitcheck "invalid query: the error is counted" 40 has '^bigquery_exporter_collect_errors_total\{job_name="broken"\} 1$'
  check "invalid query: no last success" lacks '^bigquery_exporter_last_success_timestamp_seconds\{job_name="broken"\}'
  check "invalid query: the error is logged" has_log 'Unrecognized name: no_such_column'
  check "invalid query: the other jobs have no errors" has '^bigquery_exporter_collect_errors_total\{job_name="sales"\} 0$'

  check "build info" has '^bigquery_exporter_build_info\{goversion="go1\.[0-9.]+",version="[^"]+"\} 1$'
  check "collection duration" has '^bigquery_exporter_last_collect_duration_seconds\{job_name="sales"\} [0-9.e+-]+$'
  check "Go runtime metrics" has '^go_goroutines '
  check "process metrics" has '^process_resident_memory_bytes '
  finish
}

suite_refresh() {
  start refresh refresh
  waitcheck "first collection" 30 has '^bq_shop_stock_items\{warehouse="north"\} 100$'
  check "first collection: second series" has '^bq_shop_stock_items\{warehouse="south"\} 50$'
  check "a period below one minute is raised" has_log 'Job period is too short, using the minimum'

  sql bigquery "UPDATE shop.stock SET items = 80 WHERE warehouse = 'north'" >/dev/null
  sql bigquery "DELETE FROM shop.stock WHERE warehouse = 'south'" >/dev/null
  sql bigquery "INSERT INTO shop.stock (warehouse, items) VALUES ('east', 5)" >/dev/null
  waitcheck "next collection: the value is updated" 90 has '^bq_shop_stock_items\{warehouse="north"\} 80$'
  check "next collection: the deleted row has no series" lacks '^bq_shop_stock_items\{warehouse="south"\}'
  check "next collection: the new row has a series" has '^bq_shop_stock_items\{warehouse="east"\} 5$'
  check "no collection errors" has '^bigquery_exporter_collect_errors_total\{job_name="stock"\} 0$'
  finish
}

suite_outage() {
  local late
  # Two exporters with an emulator each, so both waits take the same minute.
  # late: BigQuery goes away after the first collection
  emulator bigquery-late
  wait_emulator bigquery-late
  start outage-late outage -e BIGQUERY_EMULATOR_HOST=bigquery-late:9050 -e QUERY_TIMEOUT=30s
  late=$CUR
  waitcheck "BigQuery up: hourly job collected" 30 has '^bq_shop_hourly_items 150$'
  waitcheck "BigQuery up: minutely job collected" 30 has '^bq_shop_minutely_items 150$'
  docker stop -t 2 "$RUN-bigquery-late" >/dev/null

  # early: BigQuery isn't there when the exporter starts
  start outage-early outage -e BIGQUERY_EMULATOR_HOST=bigquery-early:9050 -e QUERY_TIMEOUT=30s
  waitcheck "started without BigQuery: /health answers" 15 healthy
  waitcheck "started without BigQuery: the error is counted" 45 has '^bigquery_exporter_collect_errors_total\{job_name="hourly"\} 1$'
  check "started without BigQuery: the error is logged" has_log 'Collection failed'
  check "started without BigQuery: no series" lacks '^bq_'
  check "started without BigQuery: keeps running" running
  emulator bigquery-early
  wait_emulator bigquery-early
  # the period is an hour, so only the retry can run the job now
  waitcheck "BigQuery back: the hourly job is retried after a minute" 90 has '^bq_shop_hourly_items 150$'
  check "BigQuery back: it was the first retry" has '^bigquery_exporter_collect_errors_total\{job_name="hourly"\} 1$'
  waitcheck "BigQuery back: the minutely job recovers" 30 has '^bq_shop_minutely_items 150$'
  finish

  CUR=$late
  LAST_RE=
  waitcheck "BigQuery gone: the error is counted" 120 has '^bigquery_exporter_collect_errors_total\{job_name="minutely"\} [1-9]'
  check "BigQuery gone: the last value stays" has '^bq_shop_minutely_items 150$'
  check "BigQuery gone: the last success stays" has '^bigquery_exporter_last_success_timestamp_seconds\{job_name="minutely"\} '
  check "BigQuery gone: a job that wasn't due has no error" has '^bigquery_exporter_collect_errors_total\{job_name="hourly"\} 0$'
  check "BigQuery gone: /health answers" healthy
  finish
}

suite_shutdown() {
  local sig
  for sig in TERM INT; do
    start "sig$sig" metrics
    waitcheck "SIG$sig: started" 30 healthy
    docker kill -s "$sig" "$CUR" >/dev/null
    waitcheck "SIG$sig: exits" 10 stopped
    check "SIG$sig: exit code 0" exit_code 0
    check "SIG$sig: logged" has_log 'Shutting down'
    finish
  done

  # A server in the tools container accepts the query and never answers
  start inflight metrics -e BIGQUERY_EMULATOR_HOST=127.0.0.1:9999
  docker exec -d "$CUR-tools" nc -lk -p 9999 -e sleep 3600
  waitcheck "running query: sent" 30 eval 'tools netstat -tn | grep -E "127.0.0.1:9999 +ESTABLISHED"'
  docker kill -s TERM "$CUR" >/dev/null
  waitcheck "running query: SIGTERM stops the exporter" 10 stopped
  check "running query: exit code 0" exit_code 0
  finish
}

# ---------------------------------------------------------------- main

if [ "${1:-}" = -l ]; then printf '%s\n' "${SUITES[@]}"; exit 0; fi
SELECTED=("$@")
[ ${#SELECTED[@]} -eq 0 ] && SELECTED=("${SUITES[@]}")
for s in "${SELECTED[@]}"; do
  case " ${SUITES[*]} " in *" $s "*) ;; *) echo "unknown suite: $s (see -l)" >&2; exit 2 ;; esac
done
docker info >/dev/null 2>&1 || { echo "docker is not available" >&2; exit 2; }

mkdir -p "$LOGDIR"
TMP=$(mktemp -d)
trap cleanup EXIT
trap 'exit 130' INT
trap 'exit 143' TERM

if [ -z "${E2E_NO_BUILD:-}" ]; then
  # the native platform: a base image of another one in the cache must not be used
  platform=linux/$(docker version -f "{{.Server.Arch}}")
  echo "== build $IMG"
  docker build -q --platform "$platform" -f "$REPO/deployment/docker/Dockerfile" -t "$IMG" "$REPO" >/dev/null
  echo "== build $TIMG"
  docker build -q --platform "$platform" -f "$E2E/tools.Dockerfile" -t "$TIMG" "$E2E" >/dev/null
fi
docker pull -q "$EMULATOR_IMG" >/dev/null
docker network create --label e2e.run="$RUN" "$NET" >/dev/null

echo "== start the BigQuery emulator"
docker run -d --name "$RUN-sql" --network "$NET" --label e2e.run="$RUN" "$TIMG" sleep 3600 >/dev/null
emulator bigquery
wait_emulator bigquery

# Every suite runs in a subshell and leaves its output and its counters in $TMP
echo "== run: ${SELECTED[*]}"
for SUITE in "${SELECTED[@]}"; do
  (
    began=$SECONDS
    "suite_$SUITE"
    {
      echo "$PASS $FAIL $((SECONDS - began))"
      [ "$FAIL" -eq 0 ] || printf '%s\n' "${FAILED[@]}"
    } >"$TMP/$SUITE.result"
  ) >"$TMP/$SUITE.out" 2>&1 &
  PIDS+=($!)
done

for i in "${!SELECTED[@]}"; do
  s=${SELECTED[$i]}
  rc=0
  wait "${PIDS[$i]}" || rc=$?
  took=
  [ ! -s "$TMP/$s.result" ] || took=" ($(head -n 1 "$TMP/$s.result" | cut -d " " -f 3)s)"
  echo "== $s$took"
  cat "$TMP/$s.out"
  if [ "$rc" -ne 0 ] || [ ! -s "$TMP/$s.result" ]; then
    echo "  FAIL: the suite stopped with exit code $rc"
    FAIL=$((FAIL + 1)); FAILED+=("$s: the suite stopped with exit code $rc")
    continue
  fi
  {
    read -r p f _
    PASS=$((PASS + p)); FAIL=$((FAIL + f))
    while IFS= read -r line; do FAILED+=("$line"); done
  } <"$TMP/$s.result"
done
PIDS=()

echo
echo "passed: $PASS, failed: $FAIL (${SECONDS}s)"
if [ "$FAIL" -gt 0 ]; then
  printf '  FAILED: %s\n' "${FAILED[@]}"
  echo "container logs: $LOGDIR"
  exit 1
fi
