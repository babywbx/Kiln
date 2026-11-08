//go:build !lite

package httpserver

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/babywbx/kiln/modules/config"
)

func splitServer(t *testing.T, playRequiresAuth bool) *Server {
	t.Helper()
	cfg := config.File{}
	cfg.Server.Listen = "0.0.0.0:8080"
	cfg.Server.TLSListen = "0.0.0.0:8443"
	cfg.Security.PlayRequireAuth = &playRequiresAuth
	return &Server{deps: Deps{Cfg: cfg}}
}

func TestPlaintextSurfaceAllowsPolicy(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name     string
		playAuth bool
		paths    []string
		want     bool
	}{
		{
			name:     "public playback and probes",
			playAuth: false,
			paths: []string{
				"/healthz", "/readyz", "/metrics",
				"/p/tok/playlist.m3u", "/p/tok/play/news/index.m3u8", "/p/tok/play/news/live/seg1.m4s",
				"/v1/epg.xml", "/v1/epg.xml.gz", "/v1/logo/news",
				"/v1/play/news/index.m3u8", "/v1/playlist.m3u",
			},
			want: true,
		},
		{
			name:     "credentialed surfaces blocked",
			playAuth: false,
			paths: []string{
				"/", "/admin", "/admin/channels",
				"/healthz-admin", "/v1/epg.xml/private", "/v1/playlist.m3u/private",
				"/v1/auth/login", "/v1/me", "/v1/me/credentials",
				"/v1/status", "/v1/channels",
				"/v1/admin/settings", "/v1/admin/channels",
			},
			want: false,
		},
		{
			name:     "guarded playback blocked",
			playAuth: true,
			paths:    []string{"/v1/play/news/index.m3u8", "/v1/playlist.m3u"},
			want:     false,
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			server := splitServer(t, tc.playAuth)
			for _, path := range tc.paths {
				if got := server.plaintextSurfaceAllows(path); got != tc.want {
					t.Errorf("plaintextSurfaceAllows(%q) = %v, want %v", path, got, tc.want)
				}
			}
		})
	}
}

func TestPlaintextSurfaceHandling(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name        string
		method      string
		target      string
		host        string
		publicHosts []string
		headers     map[string]string
		wantCode    int
		wantLoc     string
	}{
		{
			name:     "redirect ipv4 browser to secure port",
			method:   http.MethodGet,
			target:   "/admin/channels?filter=news",
			host:     "10.10.5.60:8080",
			wantCode: http.StatusPermanentRedirect,
			wantLoc:  "https://10.10.5.60:8443/admin/channels?filter=news",
		},
		{
			name:     "redirect ipv6 browser to secure port",
			method:   http.MethodGet,
			target:   "/admin/channels?filter=news",
			host:     "[2001:db8::1]",
			wantCode: http.StatusPermanentRedirect,
			wantLoc:  "https://[2001:db8::1]:8443/admin/channels?filter=news",
		},
		{
			name:        "refuse untrusted host redirect",
			method:      http.MethodGet,
			target:      "/admin",
			host:        "attacker.example:8080",
			publicHosts: []string{"kiln.example"},
			wantCode:    http.StatusForbidden,
		},
		{
			name:     "refuse write instead of redirecting",
			method:   http.MethodPost,
			target:   "/v1/auth/login",
			host:     "10.10.5.60:8080",
			wantCode: http.StatusForbidden,
		},
		{
			name:     "refuse credential preflight",
			method:   http.MethodOptions,
			target:   "/v1/auth/login",
			host:     "10.10.5.60:8080",
			headers:  map[string]string{"Access-Control-Request-Method": http.MethodPost},
			wantCode: http.StatusForbidden,
		},
		{
			name:     "refuse bearer header replay",
			method:   http.MethodGet,
			target:   "/v1/status",
			host:     "10.10.5.60:8080",
			headers:  map[string]string{"Authorization": "Bearer secret"},
			wantCode: http.StatusForbidden,
		},
		{
			name:     "refuse query token replay",
			method:   http.MethodGet,
			target:   "/v1/play/news/index.m3u8?token=secret",
			host:     "10.10.5.60:8080",
			wantCode: http.StatusForbidden,
		},
		{
			name:     "pass allowed request straight through",
			method:   http.MethodGet,
			target:   "/p/tok/playlist.m3u",
			host:     "10.10.5.60:8080",
			wantCode: http.StatusTeapot,
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			server := splitServer(t, false)
			server.deps.Cfg.Security.PublicHosts = tc.publicHosts
			handler := server.plaintextSurface(
				http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusTeapot) }),
				"0.0.0.0:8443",
			)
			request := httptest.NewRequest(tc.method, tc.target, nil)
			request.Host = tc.host
			for k, v := range tc.headers {
				request.Header.Set(k, v)
			}
			response := httptest.NewRecorder()
			handler.ServeHTTP(response, request)
			if response.Code != tc.wantCode || response.Header().Get("Location") != tc.wantLoc {
				t.Fatalf("status = %d (want %d), Location = %q (want %q)",
					response.Code, tc.wantCode, response.Header().Get("Location"), tc.wantLoc)
			}
		})
	}
}
