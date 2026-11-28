package egress

import (
	"strings"
	"testing"
)

func TestRewritePlaylistProxiesWhenDecisionSaysSo(t *testing.T) {
	in := `#EXTM3U
#EXTINF:2.0,
seg0.ts
#EXTINF:2.0,
https://cdn.example/x.ts
`
	allowed := map[string]struct{}{"origin.example": {}}
	out, err := RewritePlaylist(in, "http://origin.example/live/index.m3u8", "/v1/play/ch/u/", allowed, func(abs string) bool {
		return !strings.Contains(abs, "cdn.example")
	}, func(string) string { return "signed" })
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out, "/v1/play/ch/u/") {
		t.Fatalf("expected proxy rewrite: %s", out)
	}
	if !strings.Contains(out, "https://cdn.example/x.ts") {
		t.Fatalf("expected external host left intact: %s", out)
	}
}

func TestRewritePlaylistRewriteAllPublic(t *testing.T) {
	in := `#EXTM3U
https://cdn.example/x.ts
`
	out, err := RewritePlaylist(
		in, "http://origin.example/live/index.m3u8", "/v1/play/ch/u/", nil,
		func(string) bool { return true },
		func(string) string { return "signed" },
	)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out, "/v1/play/ch/u/") {
		t.Fatalf("expected rewrite all: %s", out)
	}
}

func TestRewritePlaylistFailsClosedForForbiddenTargets(t *testing.T) {
	tests := []struct {
		name    string
		target  string
		line    string
		allowed map[string]struct{}
	}{
		{"private media", "http://10.0.0.1/private.ts", "http://10.0.0.1/private.ts", nil},
		{"loopback tag", "http://127.0.0.1/key", `#EXT-X-KEY:METHOD=AES-128,URI="http://127.0.0.1/key"`, nil},
		{"loopback hostname", "http://localhost.:1/private.ts", "http://localhost.:1/private.ts", nil},
		{"metadata media", "http://169.254.169.254/latest/meta-data", "http://169.254.169.254/latest/meta-data", nil},
		{
			"allowlisted metadata media", "http://169.254.169.254/latest/meta-data",
			"http://169.254.169.254/latest/meta-data", map[string]struct{}{"169.254.169.254": {}},
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			out, err := RewritePlaylist(
				"#EXTM3U\n"+test.line+"\n", "https://origin.example/live/index.m3u8",
				"/v1/play/ch/u/", test.allowed, func(string) bool { return true }, func(string) string { return "signed" },
			)
			if err == nil {
				t.Fatal("expected forbidden target error")
			}
			if strings.Contains(out, test.target) {
				t.Fatalf("forbidden target leaked in output: %s", out)
			}
		})
	}
}

func TestRewritePlaylistAllowsExplicitPrivateTarget(t *testing.T) {
	for _, test := range []struct {
		target string
		host   string
	}{
		{"http://10.0.0.1/private.ts", "10.0.0.1"},
		{"http://localhost./private.ts", "localhost"},
	} {
		out, err := RewritePlaylist(
			"#EXTM3U\n"+test.target+"\n", "https://origin.example/live/index.m3u8", "/v1/play/ch/u/",
			map[string]struct{}{test.host: {}}, func(string) bool { return true }, func(string) string { return "signed" },
		)
		if err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(out, "/v1/play/ch/u/") || strings.Contains(out, test.target) {
			t.Fatalf("explicit private target was not rewritten: %s", out)
		}
	}
}

func TestRewritePlaylistPassthroughKeepsForbiddenTarget(t *testing.T) {
	const target = "http://127.0.0.1/private.ts"
	out, err := RewritePlaylist(
		"#EXTM3U\n"+target+"\n", "https://origin.example/live/index.m3u8", "/v1/play/ch/u/",
		nil, func(string) bool { return false }, func(string) string { return "signed" },
	)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out, target) {
		t.Fatalf("passthrough target changed: %s", out)
	}
}

func TestUpstreamRoundTripKeepsMediaExtension(t *testing.T) {
	tests := []struct {
		absolute string
		suffix   string
	}{
		{"https://cdn.example/live/seg0.ts", ".ts"},
		{"https://cdn.example/live/seg0.m4s?token=abc", ".m4s"},
		{"https://cdn.example/live/master.M3U8", ".m3u8"},
		{"https://cdn.example/live/stream", ""},
		{"https://cdn.example/live.dir/segment", ""},
		{"https://cdn.example/live/seg0.bin", ""},
	}
	for _, test := range tests {
		encoded := EncodeUpstream(test.absolute)
		if test.suffix != "" && !strings.HasSuffix(encoded, test.suffix) {
			t.Fatalf("EncodeUpstream(%q) = %q, want suffix %q", test.absolute, encoded, test.suffix)
		}
		decoded, err := DecodeUpstream(encoded)
		if err != nil {
			t.Fatalf("DecodeUpstream(%q) error: %v", encoded, err)
		}
		if decoded != test.absolute {
			t.Fatalf("round trip = %q, want %q", decoded, test.absolute)
		}
	}
}

func TestRewritePlaylistBytesAppendsQueryOnlyToRewrittenLocalURLs(t *testing.T) {
	in := []byte("#EXTM3U\n#EXT-X-KEY:METHOD=AES-128,URI=\"key.bin\"\nseg0.ts\nhttps://passthrough.example/seg1.ts\n")
	out, err := RewritePlaylistBytes(
		in,
		"https://origin.example/live/index.m3u8",
		"/v1/play/ch/u/",
		"&token=tok1&viewer=vw1",
		nil,
		func(abs string) bool { return !strings.Contains(abs, "passthrough.example") },
		func(string) string { return "deadbeef" },
	)
	if err != nil {
		t.Fatal(err)
	}
	text := string(out)
	if strings.Count(text, "?sig=deadbeef&token=tok1&viewer=vw1") != 2 {
		t.Fatalf("rewritten local URLs missing merged query suffix:\n%s", text)
	}
	if !strings.Contains(text, "\nhttps://passthrough.example/seg1.ts\n") {
		t.Fatalf("passthrough URL was modified:\n%s", text)
	}
}
