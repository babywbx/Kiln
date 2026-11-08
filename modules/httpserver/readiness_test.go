//go:build !lite

package httpserver_test

import (
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"

	"github.com/babywbx/kiln/modules/catalog"
	"github.com/babywbx/kiln/modules/config"
	"github.com/babywbx/kiln/modules/httpserver"
	"github.com/babywbx/kiln/modules/observe"
	"github.com/babywbx/kiln/modules/session"
)

func TestReadyDASHFFmpegAvailability(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name       string
		engine     string
		wantStatus int
		wantBody   string
	}{
		{name: "native", engine: config.EngineNative, wantStatus: http.StatusOK},
		{name: "auto", engine: config.EngineAuto, wantStatus: http.StatusOK},
		{
			name:       "forced ffmpeg unavailable",
			engine:     config.EngineFFmpeg,
			wantStatus: http.StatusServiceUnavailable,
			wantBody:   "ffmpeg compatibility engine is not available",
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			handler := readyHandler(t, tc.engine)
			request := httptest.NewRequest(http.MethodGet, "/readyz", nil)
			response := httptest.NewRecorder()

			handler.ServeHTTP(response, request)

			if response.Code != tc.wantStatus {
				t.Fatalf("ready status = %d, want %d: %s", response.Code, tc.wantStatus, response.Body.String())
			}
			if tc.wantBody != "" && !strings.Contains(response.Body.String(), tc.wantBody) {
				t.Fatalf("ready body = %s, want %q", response.Body.String(), tc.wantBody)
			}
		})
	}
}

func readyHandler(t *testing.T, engine string) http.Handler {
	t.Helper()

	dir := t.TempDir()
	cfg := config.File{
		Server: config.Server{
			Listen:      "127.0.0.1:0",
			DataDir:     dir,
			ReadTimeout: 5,
			IdleTimeout: 30,
		},
		Channels: []config.Channel{{
			ID:        "dash",
			Title:     "DASH",
			SourceURL: "https://example.com/stream.mpd",
			Ingress:   "dash",
			Packager:  engine,
		}},
		FFmpeg: config.FFmpeg{
			Mode:   config.FFmpegModeNative,
			Binary: filepath.Join(dir, "missing-ffmpeg"),
		},
		Packager: config.Packager{Engine: config.EngineAuto},
	}
	cat := catalog.New(cfg, nil)
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	obs := observe.New()
	sessions := session.NewManager(cat, nil, obs, dir, cfg.FFmpeg, httpTestKeys(), log, nil)
	t.Cleanup(sessions.Shutdown)
	server := httpserver.New(httpserver.Deps{
		Cfg:      cfg,
		Catalog:  cat,
		Sessions: sessions,
		Observe:  obs,
		Log:      log,
	})
	return server.Handler()
}
