#!/bin/sh
set -eu

REMOTE_ONLY=0
if [ "${1:-}" = "--remote-only" ]; then
  REMOTE_ONLY=1
  shift
fi

FF="${1:-ffmpeg}"
FIXTURES="${2:-testdata/cenc}"
ORIGIN_URL="${ORIGIN_URL:-}"

command -v "$FF" >/dev/null 2>&1 || { echo "FATAL: ffmpeg not found: $FF" >&2; exit 1; }
[ -d "$FIXTURES" ] || { echo "FATAL: fixtures not found: $FIXTURES" >&2; exit 1; }
if [ "$REMOTE_ONLY" = 1 ] && [ -z "$ORIGIN_URL" ]; then
  echo "FATAL: --remote-only requires ORIGIN_URL" >&2
  exit 2
fi

KEY=$(cat "$FIXTURES/key.txt")
WORK=$(mktemp -d)
trap 'rm -rf "$WORK"' EXIT

fail=0
ok()  { printf '  ok    %s\n' "$1"; }
bad() { printf '  FAIL  %s\n' "$1"; fail=1; }

transcode() {
  out="$1"; input="$2"; mode="$3"; key="$4"
  mkdir -p "$out"
  set -- -hide_banner -loglevel error -y \
    -protocol_whitelist file,http,https,tcp,tls,crypto,httpproxy \
    -fflags +genpts+discardcorrupt
  [ "$mode" = remote ] && set -- "$@" -reconnect 1 -reconnect_streamed 1 -reconnect_delay_max 5
  [ -n "$key" ] && set -- "$@" -cenc_decryption_key "$key"
  set -- "$@" -i "$input" \
    -map 0:v:0 -map "0:a:0?" \
    -c copy -tag:v hvc1 -avoid_negative_ts make_zero \
    -f hls -hls_time 2 -hls_list_size 8 \
    -hls_flags delete_segments+append_list+omit_endlist \
    -hls_segment_filename "$out/seg_%05d.ts" "$out/index.m3u8"
  "$FF" "$@" >"$out/ffmpeg.log" 2>&1
}

decode_errors() {
  "$FF" -hide_banner -v error -i "$1" -f null - 2>&1 | grep -c . || true
}

check() {
  label="$1"; codec="$2"; input="$3"; mode="$4"
  out="$WORK/$codec-$mode"

  if ! transcode "$out" "$input" "$mode" "$KEY"; then
    bad "$label: ffmpeg exited non-zero"
    sed -n '1,3p' "$out/ffmpeg.log" | sed 's/^/        /'
    return
  fi
  segs=$(find "$out" -name 'seg_*.ts' -size +0c | wc -l | tr -d ' ')
  if [ "$segs" -lt 1 ]; then bad "$label: no non-empty .ts segments"; return; fi
  [ -s "$out/index.m3u8" ] || { bad "$label: index.m3u8 missing or empty"; return; }

  errs=$(decode_errors "$out/seg_00000.ts")
  if [ "$errs" -ne 0 ]; then
    bad "$label: decrypted segment does not decode cleanly ($errs error lines)"
    return
  fi
  ok "$label: $segs segments, clean decode"
}

check_negative() {
  codec="$1"; input="$2"
  out="$WORK/$codec-nokey"
  transcode "$out" "$input" local "" || true
  if [ ! -s "$out/seg_00000.ts" ]; then
    ok "negative $codec: ffmpeg produced nothing without a key"
    return
  fi
  errs=$(decode_errors "$out/seg_00000.ts")
  if [ "$errs" -eq 0 ]; then
    bad "negative $codec: segment decoded cleanly WITHOUT the key - fixture is not encrypted, this suite proves nothing"
  else
    ok "negative $codec: garbage without the key ($errs error lines)"
  fi
}

# The native packager refuses to hand a multi-KID stream to ffmpeg instead of
# falling back. That refusal is only justified while this holds: ffmpeg takes a
# single -cenc_decryption_key, garbles the track whose KID does not match, and
# still exits 0. If this check ever passes cleanly, the hard-fail is over-strict.
check_multikid() {
  d="$FIXTURES/multikid"
  [ -d "$d" ] || { bad "multikid: fixture missing"; return; }
  vkey=$(head -1 "$d/keys.txt" | cut -d: -f2)
  out="$WORK/multikid"
  mkdir -p "$out"
  "$FF" -hide_banner -v error -nostdin -y \
    -protocol_whitelist file,http,https,tcp,tls,crypto \
    -cenc_decryption_key "$vkey" -i "$(cd "$d" && pwd)/stream.mpd" \
    -map 0:a:0 -f null - >"$out/log" 2>&1 || true
  errs=$(grep -c . "$out/log" || true)
  if [ "$errs" -eq 0 ]; then
    bad "multikid: ffmpeg decoded the other KID's track cleanly with one key"
  else
    ok "multikid: ffmpeg garbles the track it has no key for ($errs error lines)"
  fi
}

# cbcs is pattern encryption, and the native path now carries it. A cbcs source
# that falls back for some unrelated reason still lands on ffmpeg, so this asserts
# the premise that makes that fallback safe: ffmpeg decrypts cbcs to exactly the
# plaintext. If this ever fails, a cbcs source must stop being allowed to fall back.
check_cbcs() {
  d="$FIXTURES/cbcs"
  c="$FIXTURES/cbcs-clear"
  [ -d "$d" ] && [ -d "$c" ] || { bad "cbcs: fixture missing"; return; }
  out="$WORK/cbcs"
  mkdir -p "$out"

  cat "$c/init-stream0.m4s" "$c"/chunk-stream0-*.m4s > "$out/clear.mp4"
  (
    "$FF" -hide_banner -v error -nostdin -i "$out/clear.mp4" -map 0:v -f framecrc - \
      2>"$out/clear.log" | grep '^0,' > "$out/clear.crc" || true
  ) &
  pid_clear=$!
  (
    "$FF" -hide_banner -v error -nostdin \
      -protocol_whitelist file,http,https,tcp,tls,crypto \
      -cenc_decryption_key "$KEY" -i "$(cd "$d" && pwd)/stream.mpd" -map 0:v -f framecrc - \
      2>"$out/enc.log" | grep '^0,' > "$out/enc.crc" || true
  ) &
  pid_enc=$!
  (
    "$FF" -hide_banner -v error -nostdin \
      -protocol_whitelist file,http,https,tcp,tls,crypto \
      -i "$(cd "$d" && pwd)/stream.mpd" -map 0:v -f framecrc - \
      2>"$out/nokey.log" | grep '^0,' > "$out/nokey.crc" || true
  ) &
  pid_nokey=$!
  wait "$pid_clear" "$pid_enc" "$pid_nokey"

  if [ ! -s "$out/clear.crc" ]; then
    bad "cbcs: the plaintext reference does not decode"
    return
  fi
  if [ ! -s "$out/enc.crc" ]; then
    bad "cbcs: ffmpeg produced no frames from the cbcs source"
    sed -n '1,3p' "$out/enc.log" | sed 's/^/        /'
    return
  fi
  if ! cmp -s "$out/enc.crc" "$out/clear.crc"; then
    bad "cbcs: ffmpeg decrypted the cbcs source to something other than the plaintext"
    return
  fi
  if cmp -s "$out/nokey.crc" "$out/clear.crc"; then
    bad "cbcs: the fixture decodes to the plaintext WITHOUT a key - it is not encrypted"
    return
  fi
  ok "cbcs: ffmpeg decrypts it to exactly the plaintext, and needs the key to do it"
}

run_task() {
  task_id="$1"
  shift
  (
    fail=0
    "$@"
    exit "$fail"
  ) >"$WORK/task-${task_id}.out" 2>&1 &
  printf '%s\n' "$!" >"$WORK/task-${task_id}.pid"
}

collect_task() {
  task_id="$1"
  read -r pid <"$WORK/task-${task_id}.pid"
  if ! wait "$pid"; then
    fail=1
  fi
  cat "$WORK/task-${task_id}.out"
}

echo "== DASH + CENC -> HLS/TS smoke =="
"$FF" -hide_banner -version | head -1

if [ "$REMOTE_ONLY" = 0 ]; then
  run_task local-h264 check "h264 local" h264 "$(cd "$FIXTURES/h264" && pwd)/stream.mpd" local
  run_task local-hevc check "hevc local" hevc "$(cd "$FIXTURES/hevc" && pwd)/stream.mpd" local
  run_task neg-h264 check_negative h264 "$(cd "$FIXTURES/h264" && pwd)/stream.mpd"
  run_task neg-hevc check_negative hevc "$(cd "$FIXTURES/hevc" && pwd)/stream.mpd"
  run_task multikid check_multikid
  run_task cbcs check_cbcs
fi
if [ -n "$ORIGIN_URL" ]; then
  run_task remote-h264 check "h264 remote" h264 "$ORIGIN_URL/h264/stream.mpd" remote
  run_task remote-hevc check "hevc remote" hevc "$ORIGIN_URL/hevc/stream.mpd" remote
fi

if [ "$REMOTE_ONLY" = 0 ]; then
  echo "-- local MPD (file protocol) --"
  collect_task local-h264
  collect_task local-hevc

  echo "-- encryption is real (must fail without the key) --"
  collect_task neg-h264
  collect_task neg-hevc

  echo "-- multi-KID is out of ffmpeg's reach --"
  collect_task multikid

  echo "-- cbcs is within it --"
  collect_task cbcs
fi

if [ -n "$ORIGIN_URL" ]; then
  echo "-- remote MPD over HTTP ($ORIGIN_URL) --"
  collect_task remote-h264
  collect_task remote-hevc
else
  echo "-- remote MPD over HTTP: skipped (set ORIGIN_URL to enable) --"
fi

echo
if [ "$fail" -ne 0 ]; then
  echo "RESULT: FAILED" >&2
  exit 1
fi
echo "RESULT: PASS"
