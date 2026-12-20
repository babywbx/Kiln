#!/bin/sh
set -eu

ROOT=$(CDPATH='' cd -- "$(dirname -- "$0")/.." && pwd)
TMP=$(mktemp -d "${TMPDIR:-/tmp}/kiln-tiering.XXXXXX")
trap 'rm -rf "$TMP"' EXIT HUP INT TERM

(cd "$ROOT" && go test ./modules/resources ./modules/packager/cmaf ./modules/packager/mpd -list '^(Test|Fuzz)') >"$TMP/normal" &
pid_normal=$!
(cd "$ROOT" && go test -tags=extended ./modules/resources ./modules/packager/cmaf ./modules/packager/mpd -list '^(Test|Fuzz)') >"$TMP/extended" &
pid_extended=$!
(cd "$ROOT" && sh scripts/lite-packages.sh) >"$TMP/lite" &
pid_lite=$!

wait "$pid_normal"
wait "$pid_extended"
wait "$pid_lite"

if grep -Eq 'ResourceMatrix|Fractional|AllocationBudget|^Fuzz' "$TMP/normal"; then
  echo 'normal tests include an extended resource, allocation, or fuzz check' >&2
  exit 1
fi

for name in TestResolveExtendedCPUCapsRemainIndependentFromMemoryProfiles TestDecryptOwnedReservedStaysWithinAllocationBudget FuzzAvailableSegments; do
  if ! grep -q "^$name$" "$TMP/extended"; then
    echo "extended tests do not include $name" >&2
    exit 1
  fi
done

for pkg in github.com/babywbx/kiln/apps/server github.com/babywbx/kiln/modules/liteserver github.com/babywbx/kiln/modules/httpserver github.com/babywbx/kiln/modules/pull github.com/babywbx/kiln/modules/proxyegress; do
  if ! grep -qx "$pkg" "$TMP/lite"; then
    echo "lite package set is missing $pkg" >&2
    exit 1
  fi
done

echo 'test tiering checks passed'
