package packager

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/babywbx/kiln/modules/apperr"
	"github.com/babywbx/kiln/modules/config"
	"github.com/babywbx/kiln/modules/packager/cmaf"
)

const (
	multiVideoKey = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	multiVideoKID = "11111111111111111111111111111111"
	multiAudioKey = "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
	multiAudioKID = "22222222222222222222222222222222"
)

func multiKeys(t *testing.T) cmaf.KeySet {
	t.Helper()
	ks, err := cmaf.NewKeySet(map[string]string{
		multiVideoKID: multiVideoKey,
		multiAudioKID: multiAudioKey,
	})
	if err != nil {
		t.Fatalf("NewKeySet: %v", err)
	}
	return ks
}

func multiKeyPairs() []config.KeyPair {
	return []config.KeyPair{
		{KID: multiVideoKID, Key: multiVideoKey},
		{KID: multiAudioKID, Key: multiAudioKey},
	}
}

type breakSegments struct{ inner Fetcher }

func (f *breakSegments) Fetch(ctx context.Context, url string) ([]byte, string, error) {
	if strings.Contains(url, "chunk-") {
		return nil, "", errors.New("upstream is gone")
	}
	return f.inner.Fetch(ctx, url)
}

type spyPackager struct{ started bool }

func (p *spyPackager) Start(context.Context, Request) (Job, error) {
	p.started = true
	return nil, errors.New("spy ffmpeg")
}

func TestNativeServesMultiKID(t *testing.T) {
	origin := startOrigin(t, "multikid")
	job, err := StartNative(context.Background(), Options{
		ManifestURL:   origin.URL + "/stream.mpd",
		Dir:           t.TempDir(),
		Keys:          multiKeys(t),
		Fetcher:       &httpFetcher{client: origin.Client(), hits: map[string]int{}},
		StartSegments: 1,
	})
	if err != nil {
		t.Fatalf("StartNative: %v", err)
	}
	defer func() { _ = job.Stop() }()

	waitForStaticCompletion(t, job)
	if err := job.Err(); err != nil {
		t.Fatalf("job error: %v", err)
	}
	if job.plan.FallbackAllowed {
		t.Error("a multi-KID plan still allows falling back to ffmpeg")
	}
	if s := job.Stats(); s.SegmentsPublished == 0 || s.KeyMismatches != 0 {
		t.Errorf("stats = %+v, want segments published and no key mismatch", s)
	}
}

func TestAdaptivePackagerFallbackPolicy(t *testing.T) {
	t.Parallel()
	discardLog := slog.New(slog.NewTextHandler(io.Discard, nil))

	tests := []struct {
		name              string
		fixtureDir        string
		keys              []config.KeyPair
		engine            string
		withSpyFFmpeg     bool
		wantSpyStarted    bool
		wantAppErrCode    apperr.Code
		wantHTTPStatus    int
		wantMessageSubstr string
		wantMessageExact  string
	}{
		{
			name:           "multi-KID start failure does not fall back to FFmpeg",
			fixtureDir:     "multikid",
			keys:           multiKeyPairs(),
			engine:         StrategyAuto,
			withSpyFFmpeg:  true,
			wantSpyStarted: false,
		},
		{
			name:           "single-KID start failure falls back to FFmpeg",
			fixtureDir:     "h264",
			keys:           []config.KeyPair{{KID: fixtureKID, Key: fixtureKey}},
			engine:         StrategyAuto,
			withSpyFFmpeg:  true,
			wantSpyStarted: true,
		},
		{
			name:              "auto explains when FFmpeg compatibility is unavailable",
			fixtureDir:        "h264",
			keys:              []config.KeyPair{{KID: fixtureKID, Key: fixtureKey}},
			engine:            StrategyAuto,
			withSpyFFmpeg:     false,
			wantAppErrCode:    apperr.CodeUnavailable,
			wantHTTPStatus:    http.StatusServiceUnavailable,
			wantMessageSubstr: "source requires ffmpeg",
		},
		{
			name:             "forced FFmpeg explains when compatibility is unavailable",
			engine:           StrategyFFmpeg,
			withSpyFFmpeg:    false,
			wantAppErrCode:   apperr.CodeUnavailable,
			wantHTTPStatus:   http.StatusServiceUnavailable,
			wantMessageExact: "ffmpeg compatibility engine is not available",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			var native *NativeAdapter
			var sourceURL string
			if tc.fixtureDir != "" {
				origin := startOrigin(t, tc.fixtureDir)
				sourceURL = origin.URL + "/stream.mpd"
				native = NewNativeAdapter(func(Request) Fetcher {
					return &breakSegments{inner: &httpFetcher{client: origin.Client(), hits: map[string]int{}}}
				}, 8, time.Minute)
				native.StartSegments = 1
			}

			var spy *spyPackager
			var ffmpegPkg Packager
			if tc.withSpyFFmpeg {
				spy = &spyPackager{}
				ffmpegPkg = spy
			}

			pkg := NewAdaptivePackager(native, ffmpegPkg, discardLog)
			_, err := pkg.Start(context.Background(), Request{
				ChannelID: tc.name,
				SourceURL: sourceURL,
				Keys:      tc.keys,
				WorkDir:   t.TempDir(),
				Engine:    tc.engine,
			})
			if err == nil {
				t.Fatal("expected Start to fail")
			}
			if spy != nil && spy.started != tc.wantSpyStarted {
				t.Fatalf("spy ffmpeg started = %t, want %t", spy.started, tc.wantSpyStarted)
			}
			if tc.wantAppErrCode != "" {
				appErr, ok := apperr.As(err)
				if !ok {
					t.Fatalf("error = %v, want a public apperr", err)
				}
				if appErr.Code != tc.wantAppErrCode || appErr.HTTPStatus != tc.wantHTTPStatus {
					t.Fatalf("error = %#v, want code %s status %d", appErr, tc.wantAppErrCode, tc.wantHTTPStatus)
				}
				if tc.wantMessageSubstr != "" && !strings.Contains(appErr.Message, tc.wantMessageSubstr) {
					t.Fatalf("message = %q, want substring %q", appErr.Message, tc.wantMessageSubstr)
				}
				if tc.wantMessageExact != "" && appErr.Message != tc.wantMessageExact {
					t.Fatalf("message = %q, want %q", appErr.Message, tc.wantMessageExact)
				}
			}
		})
	}
}
