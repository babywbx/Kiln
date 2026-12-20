#!/bin/sh
set -eu

profile_list() {
  case "$1" in
    basic) printf '%s\n' compact balanced standard large ;;
    extended) printf '%s\n' compact balanced standard large fractional-cpu constrained-override performance-override ;;
    *) return 2 ;;
  esac
}

if [ "${1:-}" = "--list" ]; then
  profile_list "${2:-}"
  exit $?
fi

MODE=${1:-basic}
IMAGE=${2:-kiln:core-local}
ROOT=$(CDPATH='' cd -- "$(dirname -- "$0")/../.." && pwd)
CONFIG=${KILN_RESOURCE_SMOKE_CONFIG:-$ROOT/deploy/docker/resource-smoke.toml}
RUN_ID=$$
ACTIVE_CONTAINER=
CONTAINER_LOGS=
WORK_DIR=$(mktemp -d "${TMPDIR:-/tmp}/kiln-resource-smoke.XXXXXX")

profile_list "$MODE" >/dev/null || { echo "usage: $0 [basic|extended] [core-image]" >&2; exit 2; }
command -v docker >/dev/null 2>&1 || { echo 'docker is required' >&2; exit 2; }
test -f "$CONFIG" || { echo "resource smoke config not found: $CONFIG" >&2; exit 2; }

# shellcheck disable=SC2329
cleanup() {
  if [ -n "$ACTIVE_CONTAINER" ]; then
    docker rm -f "$ACTIVE_CONTAINER" >/dev/null 2>&1 || true
  fi
  for p in compact balanced standard large fractional-cpu constrained-override performance-override; do
    docker rm -f "kiln-resource-${p}-${RUN_ID}" >/dev/null 2>&1 || true
  done
  rm -rf "$WORK_DIR"
}
trap cleanup EXIT HUP INT TERM

wait_ready() {
  container=$1
  attempt=1
  while [ "$attempt" -le 300 ]; do
    if docker exec "$container" wget -q -O /dev/null http://127.0.0.1:8080/readyz >/dev/null 2>&1; then
      return 0
    fi
    if [ "$attempt" -eq 300 ]; then
      docker logs "$container" >&2
      return 1
    fi
    attempt=$((attempt + 1))
    sleep 0.05
  done
}

assert_log() {
  container=$1
  value=$2
  case "$CONTAINER_LOGS" in *"$value"*) return 0 ;; esac
  CONTAINER_LOGS=$(docker logs "$container" 2>&1)
  case "$CONTAINER_LOGS" in *"$value"*) return 0 ;; esac
  echo "$container: missing log value: $value" >&2
  printf '%s\n' "$CONTAINER_LOGS" >&2
  return 1
}

assert_no_log() {
  container=$1
  value=$2
  case "$CONTAINER_LOGS" in
    *"$value"*)
      echo "$container: unexpected log value: $value" >&2
      printf '%s\n' "$CONTAINER_LOGS" >&2
      return 1
      ;;
  esac
}

start_profile() {
  profile=$1
  shift
  ACTIVE_CONTAINER="kiln-resource-${profile}-${RUN_ID}"
  docker run -d --name "$ACTIVE_CONTAINER" "$@" -v "$CONFIG:/etc/kiln/kiln.toml:ro" "$IMAGE" >/dev/null
  wait_ready "$ACTIVE_CONTAINER"
  CONTAINER_LOGS=$(docker logs "$ACTIVE_CONTAINER" 2>&1)
  assert_log "$ACTIVE_CONTAINER" 'runtime_variant=core'
  assert_log "$ACTIVE_CONTAINER" 'packager_engine=native'
  assert_log "$ACTIVE_CONTAINER" 'ffmpeg_available=false'
}

finish_profile() {
  echo "resource profile passed: $1"
  docker rm -f "$ACTIVE_CONTAINER" >/dev/null
  ACTIVE_CONTAINER=
  CONTAINER_LOGS=
}

assert_all_logs() {
  for expected in "$@"; do
    assert_log "$ACTIVE_CONTAINER" "$expected"
  done
}

run_compact() {
  start_profile compact --cpus=1 --memory=192m --memory-swap=192m
  assert_all_logs \
    'resource_profile=compact' 'resource_constrained=true' 'effective_cpu_milli=1000' 'effective_memory_mb=192' \
    'memory_limit_mb=48' 'effective_go_memory_limit_mb=48' 'inflight_mb=32' 'max_segment_mb=20' \
    'gc_percent=75' 'drop_file_cache=true' 'start_segments=1' 'prefetch_segments=1' \
    'epg_refresh_concurrency=1' 'epg_max_source_mb=4'
  assert_no_log "$ACTIVE_CONTAINER" 'FFmpeg memory is outside the Go soft limit'
  finish_profile compact
}

run_balanced() {
  start_profile balanced --cpus=2 --memory=384m --memory-swap=384m
  assert_all_logs \
    'resource_profile=balanced' 'resource_constrained=true' 'effective_cpu_milli=2000' 'effective_memory_mb=384' \
    'memory_limit_mb=96' 'effective_go_memory_limit_mb=96' 'inflight_mb=48' 'max_segment_mb=32' \
    'gc_percent=100' 'drop_file_cache=true' 'start_segments=2' 'prefetch_segments=2' \
    'epg_refresh_concurrency=1' 'epg_max_source_mb=4'
  finish_profile balanced
}

run_standard() {
  start_profile standard --cpus=2 --memory=768m --memory-swap=768m
  assert_all_logs \
    'resource_profile=standard' 'resource_constrained=true' 'effective_cpu_milli=2000' 'effective_memory_mb=768' \
    'memory_limit_mb=192' 'effective_go_memory_limit_mb=192' 'inflight_mb=64' 'max_segment_mb=32' \
    'gc_percent=100' 'drop_file_cache=true' 'start_segments=2' 'prefetch_segments=2' \
    'epg_refresh_concurrency=1' 'epg_max_source_mb=6'
  finish_profile standard
}

run_large() {
  start_profile large --cpus=4 --memory=1g --memory-swap=1g
  assert_all_logs \
    'resource_profile=large' 'resource_constrained=false' 'effective_cpu_milli=4000' 'effective_memory_mb=1024' \
    'memory_limit_mb=0' 'effective_go_memory_limit_mb=0' 'inflight_mb=96' 'max_segment_mb=32' \
    'drop_file_cache=false' 'start_segments=3' 'prefetch_segments=3' \
    'epg_refresh_concurrency=0' 'epg_max_source_mb=64'
  finish_profile large
}

run_fractional_cpu() {
  start_profile fractional-cpu --cpus=1.5 --memory=768m --memory-swap=768m --cgroupns=host
  assert_all_logs \
    'resource_profile=standard' 'resource_constrained=true' 'effective_cpus=2' 'effective_cpu_milli=1500' \
    'effective_memory_mb=768' 'memory_limit_mb=192' 'effective_go_memory_limit_mb=192' 'inflight_mb=64' \
    'start_segments=2' 'prefetch_segments=2' 'epg_refresh_concurrency=1' 'epg_max_source_mb=6'
  finish_profile fractional-cpu
}

run_constrained_override() {
  start_profile constrained-override --cpus=4 --memory=2g --memory-swap=2g -e KILN_RESOURCE_MODE=constrained
  assert_all_logs \
    'resource_profile=compact' 'resource_mode=constrained' 'resource_constrained=true' 'memory_limit_mb=48' \
    'inflight_mb=32' 'max_segment_mb=20' 'gc_percent=75' 'drop_file_cache=true' \
    'start_segments=1' 'prefetch_segments=1'
  finish_profile constrained-override
}

run_performance_override() {
  start_profile performance-override --cpus=1 --memory=192m --memory-swap=192m \
    -e KILN_RESOURCE_MODE=performance -e GOMEMLIMIT=128MiB
  assert_all_logs \
    'resource_profile=configured' 'resource_mode=performance' 'resource_constrained=false' \
    'effective_go_memory_limit_mb=128' 'memory_limit_mb=0' 'inflight_mb=96' 'max_segment_mb=32' \
    'drop_file_cache=false' 'start_segments=3' 'prefetch_segments=3' \
    'epg_refresh_concurrency=0' 'epg_max_source_mb=64'
  finish_profile performance-override
}

launch_profile() {
  fn=$1
  (
    trap 'if [ -n "$ACTIVE_CONTAINER" ]; then docker rm -f "$ACTIVE_CONTAINER" >/dev/null 2>&1 || true; fi' EXIT HUP INT TERM
    "$fn"
  ) >"$WORK_DIR/$fn.out" 2>&1 &
  printf '%s\n' "$!" >"$WORK_DIR/$fn.pid"
}

run_profiles() {
  for fn in "$@"; do
    launch_profile "$fn"
  done
  failed=0
  for fn in "$@"; do
    read -r pid <"$WORK_DIR/$fn.pid"
    if ! wait "$pid"; then
      failed=1
    fi
    cat "$WORK_DIR/$fn.out"
  done
  [ "$failed" = 0 ]
}

if [ "$MODE" = extended ]; then
  run_profiles run_compact run_balanced run_standard run_large run_fractional_cpu run_constrained_override run_performance_override
else
  run_profiles run_compact run_balanced run_standard run_large
fi
