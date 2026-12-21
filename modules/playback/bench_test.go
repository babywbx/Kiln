package playback

import (
	"bytes"
	"os"
	"path/filepath"
	"sync"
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
		key := playlistCacheKey{
			channelID:  "ch-1",
			pathToken:  "v1benchmarktoken",
			generation: gen,
			bodyLen:    len(body),
			digest:     quickBytesDigest(body),
		}
		rewritten := rewriteLocalPlaylistWithQuery(body, prefix, "", gen, "")
		cache.put(key, body, rewritten)
		b.ReportAllocs()
		b.ResetTimer()
		b.RunParallel(func(pb *testing.PB) {
			for pb.Next() {
				out, ok := cache.get(key, body)
				if !ok || len(out) == 0 {
					b.Fatal("miss")
				}
			}
		})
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

func TestHotAssetCacheSingleflight1MBSegment(t *testing.T) {
	dir := t.TempDir()
	segPath := filepath.Join(dir, "video-000001.m4s")
	payload := bytes.Repeat([]byte("CMAFDATA"), 192<<10)
	if err := os.WriteFile(segPath, payload, 0o600); err != nil {
		t.Fatal(err)
	}
	st, err := os.Stat(segPath)
	if err != nil {
		t.Fatal(err)
	}

	var cache hotAssetCache
	cache.init(false)

	var wg sync.WaitGroup
	start := make(chan struct{})
	for range 128 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			entry, ok := cache.getOrLoad(segPath, st.ModTime())
			if !ok || entry == nil || len(entry.data) != len(payload) {
				t.Errorf("expected 1.5 MiB segment to be coalesced and cached, ok=%v", ok)
			}
		}()
	}
	close(start)
	wg.Wait()
}
