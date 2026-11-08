//go:build !lite

package httpserver

import (
	"bytes"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/babywbx/kiln/modules/accesstoken"
	"github.com/babywbx/kiln/modules/observe"
)

func TestRedactRequestPath(t *testing.T) {
	t.Parallel()
	const upstream = "aHR0cHM6Ly9vcmlnaW4uZXhhbXBsZS9saXZlLnRzP3Rva2VuPXNlY3JldCZzaWc9c2lnbmF0dXJl"
	token, err := accesstoken.Generate()
	if err != nil {
		t.Fatal(err)
	}
	prefix := accesstoken.Prefix(token)
	tests := []struct {
		name      string
		raw       string
		want      string
		forbidden []string
	}{
		{
			name:      "distribution token",
			raw:       "/p/" + token + "/play/news/index.m3u8",
			want:      "/p/" + prefix + "…/play/news/index.m3u8",
			forbidden: []string{token},
		},
		{
			name: "plain admin path",
			raw:  "/v1/admin/channels/news",
			want: "/v1/admin/channels/news",
		},
		{
			name:      "direct upstream",
			raw:       "/u/" + upstream,
			want:      "/u/[redacted]",
			forbidden: []string{upstream},
		},
		{
			name:      "channel upstream",
			raw:       "/v1/play/news/u/" + upstream,
			want:      "/v1/play/news/u/[redacted]",
			forbidden: []string{upstream},
		},
		{
			name:      "distribution upstream",
			raw:       "/p/" + token + "/play/news/u/" + upstream,
			want:      "/p/" + prefix + "…/play/news/u/[redacted]",
			forbidden: []string{token, upstream},
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			got := redactRequestPath(tc.raw)
			if got != tc.want {
				t.Fatalf("redactRequestPath(%q) = %q, want %q", tc.raw, got, tc.want)
			}
			for _, secret := range tc.forbidden {
				if strings.Contains(got, secret) {
					t.Fatalf("redacted path leaked %q: %q", secret, got)
				}
			}
		})
	}
}

func TestRequestLogsRedactEncodedUpstream(t *testing.T) {
	t.Parallel()
	const upstream = "aHR0cHM6Ly9vcmlnaW4uZXhhbXBsZS9saXZlLnRzP3Rva2VuPXNlY3JldCZzaWc9c2lnbmF0dXJl"
	var output bytes.Buffer
	server := &Server{deps: Deps{
		Observe: observe.New(),
		Log:     slog.New(slog.NewTextHandler(&output, &slog.HandlerOptions{Level: slog.LevelDebug})),
	}}

	badRequest := server.withMiddleware(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		http.Error(w, "bad request", http.StatusBadRequest)
	}))
	request := httptest.NewRequest(http.MethodGet, "/v1/play/news/u/"+upstream+"?token=raw-player-secret", nil)
	badRequest.ServeHTTP(httptest.NewRecorder(), request)

	distributionToken, err := accesstoken.Generate()
	if err != nil {
		t.Fatal(err)
	}
	panicking := server.withMiddleware(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
		panic("fixture panic")
	}))
	request = httptest.NewRequest(http.MethodGet, "/p/"+distributionToken+"/play/news/u/"+upstream+"?sig=raw-signature", nil)
	panicking.ServeHTTP(httptest.NewRecorder(), request)

	logs := output.String()
	if strings.Contains(logs, upstream) || strings.Contains(logs, distributionToken) ||
		strings.Contains(logs, "raw-player-secret") || strings.Contains(logs, "raw-signature") {
		t.Fatalf("request logs leaked secret path or query: %s", logs)
	}
	if !strings.Contains(logs, "path=/v1/play/news/u/[redacted]") ||
		!strings.Contains(logs, "path=/p/"+accesstoken.Prefix(distributionToken)+"…/play/news/u/[redacted]") ||
		!strings.Contains(logs, "status=400") || !strings.Contains(logs, "status=500") {
		t.Fatalf("request logs did not retain safe diagnostics: %s", logs)
	}
}

func TestPublicURLRemovesCredentialsAndQuery(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name     string
		raw      string
		hostOnly bool
		want     string
	}{
		{
			name:     "full path strips credentials and query",
			raw:      "https://user:secret@example.com/live/index.m3u8?token=abc&quality=4k",
			hostOnly: false,
			want:     "https://example.com/live/index.m3u8",
		},
		{
			name:     "host only strips credentials",
			raw:      "socks5://user:secret@127.0.0.1:6153",
			hostOnly: true,
			want:     "socks5://127.0.0.1:6153",
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			if got := publicURL(tc.raw, tc.hostOnly); got != tc.want {
				t.Fatalf("publicURL(%q, %v) = %q, want %q", tc.raw, tc.hostOnly, got, tc.want)
			}
		})
	}
}
