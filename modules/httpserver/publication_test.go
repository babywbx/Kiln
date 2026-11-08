//go:build !lite

package httpserver_test

import (
	"strings"
	"testing"

	"github.com/babywbx/kiln/modules/playback"
)

func TestRewriteLocalPlaylist(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name      string
		in        string
		prefix    string
		token     string
		gen       string
		want      []string
		forbidden []string
	}{
		{
			name: "covers tag URIs",
			in: `#EXTM3U
#EXT-X-VERSION:7
#EXT-X-MEDIA:TYPE=AUDIO,GROUP-ID="audio",NAME="audio-main",URI="audio-main.m3u8"
#EXT-X-STREAM-INF:BANDWIDTH=120000,CODECS="hvc1.1.6.L60.90,mp4a.40.2",AUDIO="audio"
video-main.m3u8
`,
			prefix: "/v1/play/demo/live/",
			token:  "t0k",
			gen:    "gen1",
			want: []string{
				`URI="/v1/play/demo/live/audio-main.m3u8?g=gen1&token=t0k"`,
				"/v1/play/demo/live/video-main.m3u8?g=gen1&token=t0k",
			},
			forbidden: []string{`URI="audio-main.m3u8"`},
		},
		{
			name: "rewrites init segment",
			in: `#EXTM3U
#EXT-X-MAP:URI="video-main-init.mp4"
#EXTINF:2.000,
video-main-000001.m4s
`,
			prefix: "/v1/play/demo/live/",
			gen:    "gen1",
			want: []string{
				`#EXT-X-MAP:URI="/v1/play/demo/live/video-main-init.mp4?g=gen1"`,
				"/v1/play/demo/live/video-main-000001.m4s?g=gen1",
			},
		},
		{
			name:      "omits query token for path tokens",
			in:        "#EXT-X-MAP:URI=\"video-main-init.mp4\"\nvideo-main-000001.m4s\n",
			prefix:    "/p/abc/play/demo/live/",
			token:     "t0k",
			gen:       "gen1",
			want:      []string{`URI="/p/abc/play/demo/live/video-main-init.mp4?g=gen1"`},
			forbidden: []string{"token="},
		},
		{
			name:      "rejects traversal and external URLs",
			in:        "../../etc/passwd\nhttps://evil.example.com/seg.m4s\n",
			prefix:    "/v1/play/demo/live/",
			gen:       "gen1",
			forbidden: []string{"/v1/play/demo/live/passwd", "/v1/play/demo/live/seg.m4s"},
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			out := string(playback.RewriteLocalPlaylist([]byte(tc.in), tc.prefix, tc.token, tc.gen))
			for _, w := range tc.want {
				if !strings.Contains(out, w) {
					t.Errorf("missing %q in:\n%s", w, out)
				}
			}
			for _, f := range tc.forbidden {
				if strings.Contains(out, f) {
					t.Errorf("unexpected %q in:\n%s", f, out)
				}
			}
		})
	}
}
