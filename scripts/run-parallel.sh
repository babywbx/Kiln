#!/bin/sh
set -eu

if [ $# -eq 0 ]; then
  exit 0
fi

TMP=$(mktemp -d "${TMPDIR:-/tmp}/kiln-parallel.XXXXXX")
pids=""
# shellcheck disable=SC2329
cleanup() {
  for pid in $pids; do
    kill "$pid" >/dev/null 2>&1 || true
  done
  rm -rf "$TMP"
}
trap cleanup EXIT HUP INT TERM

idx=0
for spec in "$@"; do
  idx=$((idx + 1))
  name=${spec%%::*}
  cmd=${spec#*::}
  printf '%s\n' "$name" >"$TMP/$idx.name"
  sh -ec "$cmd" >"$TMP/$idx.log" 2>&1 &
  pid=$!
  printf '%s\n' "$pid" >"$TMP/$idx.pid"
  pids="$pids $pid"
done

failed=0
i=1
while [ "$i" -le "$idx" ]; do
  read -r name <"$TMP/$i.name"
  read -r pid <"$TMP/$i.pid"
  if wait "$pid"; then
    printf 'ok   %s\n' "$name"
    if [ "${KILN_PARALLEL_VERBOSE:-0}" = 1 ] && [ -s "$TMP/$i.log" ]; then
      cat "$TMP/$i.log"
    fi
  else
    status=$?
    printf 'FAIL %s (exit %d)\n' "$name" "$status" >&2
    if [ -s "$TMP/$i.log" ]; then
      sed 's/^/  | /' "$TMP/$i.log" >&2
    fi
    failed=1
  fi
  i=$((i + 1))
done

pids=""
exit "$failed"
