package playback

import (
	"bytes"
	"testing"

	"github.com/babywbx/kiln/modules/egress"
)

func BenchmarkRewrittenPlaylistCacheHit(b *testing.B) {
	body := []byte("#EXTM3U\n#EXT-X-VERSION:7\n#EXT-X-TARGETDURATION:2\n#EXT-X-MEDIA-SEQUENCE:1024\n#EXT-X-MAP:URI=\"video-init.mp4\"\n#EXTINF:2.000,\nvideo-001024.m4s\n#EXTINF:2.000,\nvideo-001025.m4s\n#EXTINF:2.000,\nvideo-001026.m4s\n#EXTINF:2.000,\nvideo-001027.m4s\n#EXTINF:2.000,\nvideo-001028.m4s\n#EXTINF:2.000,\nvideo-001029.m4s\n#EXTINF:2.000,\nvideo-001030.m4s\n#EXTINF:2.000,\nvideo-001031.m4s\n")
	prefix := "/p/v1benchmarktoken/play/ch-1/live/"
	gen := "a1b2c3d4e5f6"

	b.Run("UncachedRewrite", func(b *testing.B) {
		b.ReportAllocs()
		for b.Loop() {
			out := rewriteLocalPlaylistWithQuery(body, prefix, "", gen, "")
			if len(out) == 0 {
				b.Fatal("empty")
			}
		}
	})

	b.Run("CachedPerRevision", func(b *testing.B) {
		var cache rewrittenPlaylistCache
		b.ReportAllocs()
		for b.Loop() {
			key := playlistCacheKey{
				channelID:  "ch-1",
				pathToken:  "v1benchmarktoken",
				generation: gen,
				bodyLen:    len(body),
				digest:     quickBytesDigest(body),
			}
			out, ok := cache.get(key, body)
			if !ok {
				out = rewriteLocalPlaylistWithQuery(body, prefix, "", gen, "")
				cache.put(key, body, out)
			}
			if len(out) == 0 {
				b.Fatal("empty")
			}
		}
	})
}

func BenchmarkHLSUpstreamRewriteAppendVsAlloc(b *testing.B) {
	var buf bytes.Buffer
	buf.WriteString("#EXTM3U\n#EXT-X-VERSION:3\n#EXT-X-TARGETDURATION:4\n")
	for range 32 {
		buf.WriteString("#EXTINF:4.0,\nhttps://cdn.example.com/live/ch1/seg-10001.ts\n")
	}
	playlist := buf.Bytes()
	h := New(Deps{})

	b.Run("LegacyStringSign", func(b *testing.B) {
		b.ReportAllocs()
		for b.Loop() {
			out, err := egress.RewritePlaylistBytes(playlist, "https://cdn.example.com/live/ch1/index.m3u8", "/v1/play/ch1/u/", "&token=abc", nil, nil, h.signUpstream("ch1"))
			if err != nil || len(out) == 0 {
				b.Fatal(err)
			}
		}
	})

	b.Run("AppendHexSign", func(b *testing.B) {
		b.ReportAllocs()
		for b.Loop() {
			out, err := egress.RewritePlaylistBytesAppend(playlist, "https://cdn.example.com/live/ch1/index.m3u8", "/v1/play/ch1/u/", "&token=abc", nil, nil, h.appendUpstreamSignature("ch1"))
			if err != nil || len(out) == 0 {
				b.Fatal(err)
			}
		}
	})
}
