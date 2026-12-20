#!/bin/sh
set -eu

CORE_IMAGE="${1:-kiln:core}"
FULL_IMAGE="${2:-kiln:full}"
ROOT=$(CDPATH='' cd -- "$(dirname -- "$0")/../.." && pwd)

inspect_image() {
  docker image inspect "$1" --format 'USER={{.Config.User}}
SIZE={{.Size}}
HEALTHCHECK={{json .Config.Healthcheck.Test}}
{{range $k, $v := .Config.Labels}}LABEL:{{$k}}={{$v}}
{{end}}'
}

meta_value() {
  awk -v prefix="$2=" 'index($0, prefix) == 1 { print substr($0, length(prefix) + 1); found = 1; exit } END { if (!found) print "" }' <<EOF
$1
EOF
}

CORE_META="$(inspect_image "$CORE_IMAGE")"
FULL_META="$(inspect_image "$FULL_IMAGE")"

meta_for() {
  if [ "$1" = "$CORE_IMAGE" ]; then
    printf '%s\n' "$CORE_META"
  else
    printf '%s\n' "$FULL_META"
  fi
}

label() {
  meta_value "$(meta_for "$1")" "LABEL:$2"
}

check_health() (
  image=$1
  meta=$2
  probe=$(meta_value "$meta" HEALTHCHECK)
  if [ "$probe" != '["CMD","/usr/local/bin/kiln","-healthcheck","local"]' ]; then
    echo "FATAL: $image must run the built-in local probe directly" >&2
    exit 1
  fi
  tmp=$(mktemp -d)
  trap '
    if [ -s "$tmp/cid" ]; then
      docker rm -fv "$(cat "$tmp/cid")" >/dev/null 2>&1 || true
    fi
    rm -f "$tmp/cid"
    rmdir "$tmp"
  ' EXIT
  trap 'exit 1' HUP INT TERM
  id=$(docker run --rm -d --cidfile "$tmp/cid" --init=false --network none --read-only --pids-limit 64 \
    --health-interval=200ms --health-start-period=200ms \
    --tmpfs /var/lib/kiln/data:uid=999,gid=999,mode=0700 \
    -v "$ROOT/deploy/docker/resource-smoke.toml:/etc/kiln/kiln.toml:ro" "$image")
  attempt=1
  while [ "$attempt" -le 300 ]; do
    checks=$(docker inspect -f '{{range .State.Health.Log}}{{.ExitCode}} {{end}}' "$id")
    case " $checks" in
      *" 0 0 0 ") break ;;
    esac
    if [ "$attempt" = 300 ]; then
      echo "FATAL: $image did not pass three consecutive health checks" >&2
      exit 1
    fi
    attempt=$((attempt + 1))
    sleep 0.05
  done
  test "$(docker exec "$id" cat /proc/1/comm)" = kiln
  states=$(docker exec "$id" ps -o stat)
  if printf '%s\n' "$states" | grep -q '^Z'; then
    echo "FATAL: $image left zombies after health checks without init" >&2
    exit 1
  fi
)

expect_label() {
  image="$1"
  key="$2"
  want="$3"
  got="$(label "$image" "$key")"
  if [ "$got" != "$want" ]; then
    echo "FATAL: $image label $key=$got, want $want" >&2
    exit 1
  fi
}

expect_nonempty_label() {
  image="$1"
  key="$2"
  got="$(label "$image" "$key")"
  case "$got" in
    ''|'<no value>'|unknown)
      echo "FATAL: $image label $key is not populated" >&2
      exit 1
      ;;
  esac
}

expect_common_labels() {
  image="$1"
  title="$2"
  description="$3"
  expect_label "$image" org.opencontainers.image.title "$title"
  expect_label "$image" org.opencontainers.image.description "$description"
  expect_label "$image" org.opencontainers.image.url https://github.com/babywbx/Kiln
  expect_label "$image" org.opencontainers.image.documentation https://github.com/babywbx/Kiln#docker
  expect_label "$image" org.opencontainers.image.source https://github.com/babywbx/Kiln
  expect_label "$image" org.opencontainers.image.authors Babywbx
  expect_label "$image" org.opencontainers.image.vendor Babywbx
  expect_label "$image" org.opencontainers.image.licenses AGPL-3.0-only
  expect_nonempty_label "$image" org.opencontainers.image.version
  expect_nonempty_label "$image" org.opencontainers.image.revision
  expect_nonempty_label "$image" org.opencontainers.image.created
  expect_label "$image" dev.orbstack.icon \
    https://raw.githubusercontent.com/babywbx/Kiln/main/apps/docs/public/icon.webp
}

expect_common_labels "$CORE_IMAGE" "Kiln Core" \
  "High-performance native media server."
expect_common_labels "$FULL_IMAGE" "Kiln Full" \
  "High-performance native media server with FFmpeg."

expect_label "$CORE_IMAGE" io.kiln.variant core
expect_label "$CORE_IMAGE" io.kiln.features admin,database,epg,observability,playback
expect_label "$CORE_IMAGE" io.kiln.media.engines native
expect_label "$CORE_IMAGE" io.kiln.packager.default native
expect_label "$CORE_IMAGE" io.kiln.available.admin true
expect_label "$CORE_IMAGE" io.kiln.available.database true
expect_label "$CORE_IMAGE" io.kiln.available.epg true
expect_label "$CORE_IMAGE" io.kiln.available.ffmpeg false
expect_label "$CORE_IMAGE" io.kiln.available.telemetry true
expect_label "$FULL_IMAGE" io.kiln.variant full
expect_label "$FULL_IMAGE" io.kiln.features admin,database,epg,observability,playback
expect_label "$FULL_IMAGE" io.kiln.media.engines native,ffmpeg
expect_label "$FULL_IMAGE" io.kiln.packager.default auto
expect_label "$FULL_IMAGE" io.kiln.available.admin true
expect_label "$FULL_IMAGE" io.kiln.available.database true
expect_label "$FULL_IMAGE" io.kiln.available.epg true
expect_label "$FULL_IMAGE" io.kiln.available.ffmpeg true
expect_label "$FULL_IMAGE" io.kiln.available.telemetry true

core_base="$(label "$CORE_IMAGE" org.opencontainers.image.base.name)"
full_base="$(label "$FULL_IMAGE" org.opencontainers.image.base.name)"
case "$core_base" in
  alpine:3.25.1@sha256:*) ;;
  *)
    echo "FATAL: unexpected core base image $core_base" >&2
    exit 1
    ;;
esac
if [ "$core_base" != "$full_base" ]; then
  echo "FATAL: core and full use different base images" >&2
  exit 1
fi

for image in "$CORE_IMAGE" "$FULL_IMAGE"; do
  meta="$(meta_for "$image")"
  user="$(meta_value "$meta" USER)"
  if [ "$user" != "kiln" ]; then
    echo "FATAL: $image runs as $user, want kiln" >&2
    exit 1
  fi
done

check_health "$CORE_IMAGE" "$CORE_META" &
pid_health_core=$!
check_health "$FULL_IMAGE" "$FULL_META" &
pid_health_full=$!

docker run --rm --entrypoint /bin/sh "$CORE_IMAGE" -ec '
  test "$KILN_DEFAULT_PACKAGER_ENGINE" = native
  test "$KILN_RUNTIME_VARIANT" = core
  test ! -e /usr/local/bin/ffmpeg
  test "$(id -u)" = 999
  grep -qx "variant=core" /usr/local/share/kiln/build-verified
  grep -qx "ffmpeg=absent" /usr/local/share/kiln/build-verified
  grep -qx "packager_default=native" /usr/local/share/kiln/build-verified
' &
pid_shell_core=$!

docker run --rm --entrypoint /bin/sh "$FULL_IMAGE" -ec '
  test "$KILN_DEFAULT_PACKAGER_ENGINE" = auto
  test "$KILN_RUNTIME_VARIANT" = full
  test -x /usr/local/bin/ffmpeg
  test "$(id -u)" = 999
  grep -qx "variant=full" /usr/local/share/kiln/build-verified
  grep -q "^ffmpeg=ffmpeg version " /usr/local/share/kiln/build-verified
  grep -qx "packager_default=auto" /usr/local/share/kiln/build-verified
' &
pid_shell_full=$!

failed=0
for pid in "$pid_health_core" "$pid_health_full" "$pid_shell_core" "$pid_shell_full"; do
  if ! wait "$pid"; then
    failed=1
  fi
done
[ "$failed" = 0 ] || exit 1

core_size="$(meta_value "$CORE_META" SIZE)"
full_size="$(meta_value "$FULL_META" SIZE)"
if [ "$core_size" -ge "$full_size" ]; then
  echo "FATAL: core image is not smaller than full ($core_size >= $full_size)" >&2
  exit 1
fi

printf 'core=%s bytes\nfull=%s bytes\n' "$core_size" "$full_size"
echo "RESULT: PASS - core/full image contracts hold."
