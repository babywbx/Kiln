#!/bin/sh
set -eu

TMP=$(mktemp -d "${TMPDIR:-/tmp}/kiln-lite-pkgs.XXXXXX")
trap 'rm -rf "$TMP"' EXIT HUP INT TERM

FMT='{{.ImportPath}}	{{.GoFiles}}	{{.TestGoFiles}}	{{.XTestGoFiles}}	{{.Imports}}	{{.TestImports}}	{{.XTestImports}}	{{.Deps}}'

go list -f "$FMT" ./... >"$TMP/default" &
pid_default=$!
go list -tags=lite -f "$FMT" ./... >"$TMP/lite" &
pid_lite=$!

wait "$pid_default"
wait "$pid_lite"

diff_pkgs=$(awk -F '\t' '
  NR == FNR { def[$1] = $0; next }
  {
    seen[$1] = 1
    if (!($1 in def) || def[$1] != $0) {
      print $1
    }
  }
  END {
    for (p in def) {
      if (!(p in seen)) {
        print p
      }
    }
  }
' "$TMP/default" "$TMP/lite" | sort)

if [ -z "$diff_pkgs" ]; then
  printf './...\n'
  exit 0
fi

printf '%s\n' "$diff_pkgs"
