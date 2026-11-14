#!/bin/sh
set -eu

FF="${1:-ffmpeg}"
command -v "$FF" >/dev/null 2>&1 || { echo "FATAL: ffmpeg not found: $FF" >&2; exit 1; }

fail=0
ok()  { printf '  ok    %s\n' "$1"; }
bad() { printf '  FAIL  %s\n' "$1"; fail=1; }

need_in() {
  if printf '%s\n' "$2" | grep -Eq -e "$3"; then ok "$1"; else bad "$1"; fi
}

echo "== ffmpeg capability assertions =="
"$FF" -hide_banner -version | head -1

buildconf=$("$FF" -hide_banner -buildconf 2>/dev/null || true)
demuxers=$("$FF" -hide_banner -demuxers 2>/dev/null || true)
muxers=$("$FF" -hide_banner -muxers 2>/dev/null || true)
protocols=$("$FF" -hide_banner -protocols 2>/dev/null || true)
bsfs=$("$FF" -hide_banner -bsfs 2>/dev/null || true)
decoders=$("$FF" -hide_banner -decoders 2>/dev/null || true)
dash_help=$("$FF" -hide_banner -h demuxer=dash 2>/dev/null || true)
mov_help=$("$FF" -hide_banner -h demuxer=mov 2>/dev/null || true)

echo "-- build configuration --"
need_in "libxml2 (required for the DASH demuxer)" "$buildconf" '--enable-libxml2'
need_in "TLS backend (openssl/gnutls/mbedtls)"    "$buildconf" '--enable-(openssl|gnutls|mbedtls)'

echo "-- demuxers --"
need_in "dash demuxer (reads the MPD)"            "$demuxers" '^ *D +dash '
need_in "mov/mp4 demuxer (DASH segments + CENC)"  "$demuxers" '^ *D +mov,mp4'
need_in "hls demuxer"                             "$demuxers" '^ *D +hls '
need_in "mpegts demuxer"                          "$demuxers" '^ *D +mpegts '

echo "-- muxers --"
need_in "hls muxer (-f hls)"                      "$muxers" '^ *E +hls '
need_in "mpegts muxer (.ts segments)"             "$muxers" '^ *E +mpegts '
need_in "mp4 muxer (future fmp4 segments)"        "$muxers" '^ *E +mp4 '
need_in "mov muxer (-tag:v hvc1)"                 "$muxers" '^ *E +mov '

echo "-- protocols (must cover -protocol_whitelist) --"
for p in file http https tcp tls crypto httpproxy; do
  need_in "protocol $p" "$protocols" "^ *${p}\$"
done

echo "-- bitstream filters (MP4 AVCC/HVCC -> Annex-B for TS) --"
need_in "h264_mp4toannexb (H.264 -c copy into TS)" "$bsfs" '^h264_mp4toannexb$'
need_in "hevc_mp4toannexb (HEVC -c copy into TS)"  "$bsfs" '^hevc_mp4toannexb$'
need_in "aac_adtstoasc"                            "$bsfs" '^aac_adtstoasc$'

echo "-- decoders (stream_info probing, -map selection) --"
need_in "h264 decoder" "$decoders" '^ *V[.A-Z]* +h264 '
need_in "hevc decoder" "$decoders" '^ *V[.A-Z]* +hevc '
need_in "aac decoder"  "$decoders" '^ *A[.A-Z]* +aac '

echo "-- CENC decryption --"
need_in "dash: -cenc_decryption_key" "$dash_help" 'cenc_decryption_key'
need_in "mov: -decryption_key"       "$mov_help"  'decryption_key'

echo
if [ "$fail" -ne 0 ]; then
  echo "RESULT: FAILED - this ffmpeg cannot serve Kiln's DASH->HLS path." >&2
  exit 1
fi
echo "RESULT: PASS - all required capabilities present."
