//go:build !lite

package httpserver_test

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/babywbx/kiln/modules/accesstoken"
	"github.com/babywbx/kiln/modules/auth"
	"github.com/babywbx/kiln/modules/catalog"
	"github.com/babywbx/kiln/modules/config"
	"github.com/babywbx/kiln/modules/httpserver"
	"github.com/babywbx/kiln/modules/observe"
	"github.com/babywbx/kiln/modules/packager"
	"github.com/babywbx/kiln/modules/packager/hls"
	"github.com/babywbx/kiln/modules/pull"
	"github.com/babywbx/kiln/modules/session"
	"github.com/babywbx/kiln/modules/store"
)

type chaosPackager struct {
	pub *hls.Publisher
}

func (p chaosPackager) Start(_ context.Context, _ packager.Request) (packager.Job, error) {
	return chaosJob(p), nil
}

type chaosJob struct {
	pub *hls.Publisher
}

func (j chaosJob) Publication() packager.Publication { return chaosPub(j) }
func (j chaosJob) Engine() string                    { return packager.EngineNativeRewrite }
func (j chaosJob) PackMode() string                  { return "dynamic_timeline" }
func (j chaosJob) FallbackReason() string            { return "" }
func (j chaosJob) Stats() packager.Stats             { return packager.Stats{FirstPlayableMS: 42} }
func (j chaosJob) Done() <-chan struct{}             { return make(chan struct{}) }
func (j chaosJob) Err() error                        { return nil }
func (j chaosJob) IntentionalStop() bool             { return false }
func (j chaosJob) Stop() error                       { return nil }

type chaosPub struct {
	pub *hls.Publisher
}

func (p chaosPub) Master() string                      { return hls.MasterName }
func (p chaosPub) Playable() bool                      { return p.pub.Playable() }
func (p chaosPub) Playlist(name string) ([]byte, bool) { return p.pub.Playlist(name) }
func (p chaosPub) CacheUsage() (int64, int)            { return p.pub.CacheUsage() }
func (p chaosPub) Asset(name string) (packager.Asset, bool) {
	path, mod, ok := p.pub.AssetInfo(name)
	if !ok {
		return packager.Asset{}, false
	}
	return packager.Asset{Path: path, ModTime: mod, Immutable: true}, true
}
func (p chaosPub) PlaylistContext(ctx context.Context, name string, req packager.PlaylistRequest) (packager.PlaylistView, bool, error) {
	v, ok, err := p.pub.PlaylistContext(ctx, name, hls.PlaylistRequest{
		PlaylistOptions: hls.PlaylistOptions{Skip: req.Skip},
		MSN:             req.MSN,
		Part:            req.Part,
	})
	return packager.PlaylistView{Body: v.Body, Revision: v.Revision}, ok, err
}
func (p chaosPub) AssetContext(ctx context.Context, name string) (packager.Asset, bool, error) {
	path, mod, ok, err := p.pub.AssetInfoContext(ctx, name)
	if !ok || err != nil {
		return packager.Asset{}, ok, err
	}
	return packager.Asset{Path: path, ModTime: mod, Immutable: true}, true, nil
}

func TestChaosThousandConcurrentViewersLargeSegmentAndZeroDisruptionHotUpdate(t *testing.T) {
	dir := t.TempDir()
	pubDir := filepath.Join(dir, "pub")
	pub, err := hls.New(hls.Config{
		Dir:          pubDir,
		PlaylistSize: 8,
		Grace:        30 * time.Second,
		LLHLS:        true,
		PartTarget:   500 * time.Millisecond,
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := pub.AddTrack(hls.Track{
		Name:      "video-main",
		Kind:      hls.KindVideo,
		Codec:     "avc1.64001f",
		Bandwidth: 6000000,
		Width:     1920,
		Height:    1080,
		FrameRate: 50,
	}); err != nil {
		t.Fatal(err)
	}
	if err := pub.PublishInit("video-main", []byte("ftypisommoovinit")); err != nil {
		t.Fatal(err)
	}
	largePayload := bytes.Repeat([]byte("KILNCMAF"), 160<<10)
	for seq := uint64(1); seq <= 8; seq++ {
		for part := uint64(0); part < 2; part++ {
			if err := pub.PublishPart(hls.PartPublication{
				Track:       "video-main",
				MSN:         seq - 1,
				Part:        part,
				Duration:    0.5,
				Independent: part == 0,
			}, []byte("cmafpart")); err != nil {
				t.Fatal(err)
			}
		}
		if err := pub.PublishSegment(hls.Publication{
			Track:    "video-main",
			Seq:      seq,
			Duration: 2.0,
			At:       time.Unix(1700000000+int64(seq*2), 0).UTC(),
		}, largePayload); err != nil {
			t.Fatal(err)
		}
	}

	playAuth := true
	cfg := config.File{
		Server: config.Server{
			PublicBaseURL: "http://kiln.test",
			DataDir:       dir,
			ResourceMode:  "performance",
			ReadTimeout:   5,
			IdleTimeout:   30,
		},
		Auth: config.Auth{TokenIssuer: "kiln", TokenAudience: "kiln", Users: []config.User{{
			Username: "admin", PasswordHash: testHashSecret(), Role: "admin",
		}}},
		Security: config.Security{
			PlayRequireAuth:  &playAuth,
			MaxPlaylistBytes: 1 << 20,
			MaxBodyBytes:     1 << 20,
		},
		Channels: []config.Channel{{
			ID:               "hd-live",
			Title:            "HD Live",
			Group:            "General",
			SourceURL:        "https://origin.example.com/live.mpd",
			Ingress:          "dash",
			OnDemand:         true,
			IdleTimeoutSec:   60,
			RestartOnFailure: true,
		}},
		Packager: config.Packager{
			Engine:         config.EngineAuto,
			AllowClearDASH: true,
			PlaylistSize:   8,
			GraceSec:       30,
			LLHLS:          true,
			PartTargetMS:   500,
		},
	}

	db, err := store.Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	if err := db.SeedFromConfig(cfg); err != nil {
		t.Fatal(err)
	}
	rawToken, row, err := accesstoken.NewRow("Chaos Fanout", "", []string{"hd-live"})
	if err != nil {
		t.Fatal(err)
	}
	if err := db.InsertAccessToken(row); err != nil {
		t.Fatal(err)
	}

	authSvc, err := auth.New(cfg.Auth, time.Hour, auth.Options{DataDir: dir})
	if err != nil {
		t.Fatal(err)
	}
	login, err := authSvc.Login("admin", "secret")
	if err != nil {
		t.Fatal(err)
	}

	obs := observe.New()
	cat := catalog.New(cfg, db)
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	sessions := session.NewManager(cat, nil, obs, dir, config.FFmpeg{}, nil, log, nil)
	sessions.SetPackager(chaosPackager{pub: pub})
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	sessions.Start(ctx)

	active, err := sessions.Acquire("hd-live")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { sessions.StopChannel("hd-live") })
	_, initialGen := active.PublicationSnapshot()

	srv := httpserver.New(httpserver.Deps{
		Cfg:      cfg,
		Auth:     authSvc,
		Catalog:  cat,
		Sessions: sessions,
		Observe:  obs,
		Store:    db,
		Log:      log,
	})
	handler := srv.Handler()

	runtime.GC()
	baseGoroutines := runtime.NumGoroutine()

	const viewers = 1024
	masterPath := "/p/" + rawToken + "/play/hd-live/index.m3u8"
	deltaPath := "/p/" + rawToken + "/play/hd-live/live/video-main.m3u8?g=" + initialGen + "&_HLS_skip=YES"
	segPath := "/p/" + rawToken + "/play/hd-live/live/video-main-000008.m4s?g=" + initialGen

	var failures atomic.Int64
	var totalBytes atomic.Int64
	startGate := make(chan struct{})
	var wg sync.WaitGroup

	for idx := range viewers {
		wg.Add(1)
		go func(viewerIdx int) {
			defer wg.Done()
			<-startGate

			for _, path := range [3]string{masterPath, deltaPath, segPath} {
				req := httptest.NewRequest(http.MethodGet, path, nil)
				req.Header.Set("X-Request-ID", "chaos-"+strconv.Itoa(viewerIdx))
				rec := newBenchmarkResponseWriter()
				handler.ServeHTTP(rec, req)
				if rec.status != http.StatusOK || rec.written == 0 {
					failures.Add(1)
					return
				}
				totalBytes.Add(rec.written)
			}
		}(idx)
	}

	wg.Add(1)
	go func() {
		defer wg.Done()
		<-startGate
		for rev := int64(1); rev <= 3; rev++ {
			reqBody, _ := json.Marshal(map[string]any{
				"id":               "hd-live",
				"title":            "HD Live Updated " + strconv.FormatInt(rev, 10),
				"group":            "Premium",
				"ingress":          "dash",
				"source_url":       "https://origin.example.com/live.mpd",
				"on_demand":        true,
				"idle_timeout_sec": 120,
			})
			req := httptest.NewRequest(http.MethodPut, "/v1/admin/channels/hd-live", bytes.NewReader(reqBody))
			req.Header.Set("Authorization", "Bearer "+login.Token)
			req.Header.Set("Content-Type", "application/json")
			req.Header.Set("If-Match", strconv.FormatInt(rev, 10))
			rec := httptest.NewRecorder()
			handler.ServeHTTP(rec, req)
			if rec.Code != http.StatusOK {
				failures.Add(1)
				return
			}
		}
	}()

	close(startGate)
	wg.Wait()

	if bad := failures.Load(); bad != 0 {
		t.Fatalf("expected 0 failures across %d concurrent viewers + hot metadata updates, got %d", viewers, bad)
	}
	if totalBytes.Load() < int64(viewers)*int64(len(largePayload)) {
		t.Fatalf("unexpected total bytes delivered: %d", totalBytes.Load())
	}
	_, afterGen := active.PublicationSnapshot()
	if afterGen != initialGen {
		t.Fatalf("metadata-only channel update disrupted active DASH generation: before=%s after=%s", initialGen, afterGen)
	}

	sessions.StopChannel("hd-live")
	cancel()
	_ = os.RemoveAll(pubDir)
	time.Sleep(30 * time.Millisecond)
	runtime.GC()
	afterGoroutines := runtime.NumGoroutine()
	if afterGoroutines > baseGoroutines+24 {
		t.Fatalf("potential goroutine leak after 1024-viewer storm: before=%d after=%d", baseGoroutines, afterGoroutines)
	}
}

func TestChaosTwoHundredWay403AuthExpirySingleflightStorm(t *testing.T) {
	var currentTicket atomic.Pointer[string]
	ticket1 := "ticket-v1"
	ticket2 := "ticket-v2"
	currentTicket.Store(&ticket1)

	var resolverCalls atomic.Int32
	var activeTicketIssued atomic.Int32

	var originURL string
	origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/resolve/source":
			n := resolverCalls.Add(1)
			issued := ticket1
			if n >= 2 || activeTicketIssued.Load() > 0 {
				issued = ticket2
			}
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"source_url": originURL + "/hls/live.m3u8",
				"headers":    map[string]string{"X-Stream-Ticket": issued},
				"ttl_sec":    300,
			})
		case "/hls/live.m3u8":
			want := *currentTicket.Load()
			if r.Header.Get("X-Stream-Ticket") != want {
				http.Error(w, "expired ticket", http.StatusForbidden)
				return
			}
			w.Header().Set("Content-Type", "application/vnd.apple.mpegurl")
			_, _ = io.WriteString(w, "#EXTM3U\n#EXT-X-VERSION:3\n#EXT-X-TARGETDURATION:2\n#EXTINF:2.0,\nseg1.ts\n")
		default:
			http.NotFound(w, r)
		}
	}))
	originURL = origin.URL
	t.Cleanup(origin.Close)

	dir := t.TempDir()
	playAuth := false
	cfg := config.File{
		Server: config.Server{PublicBaseURL: "http://kiln.test", DataDir: dir, ReadTimeout: 5, IdleTimeout: 30},
		Auth: config.Auth{TokenIssuer: "kiln", TokenAudience: "kiln", Users: []config.User{{
			Username: "admin", PasswordHash: testHashSecret(), Role: "admin",
		}}},
		Security: config.Security{
			PlayRequireAuth:  &playAuth,
			AllowedHosts:     []string{"127.0.0.1"},
			MaxPlaylistBytes: 1 << 20,
			MaxBodyBytes:     1 << 20,
		},
		Resolvers: []config.ResolverProfile{{
			ID:        "storm-res",
			SourceURL: origin.URL + "/resolve/source",
			Proxy:     "direct",
			TimeoutMS: 5000,
		}},
		Channels: []config.Channel{{
			ID:        "hls-storm",
			Title:     "HLS Storm",
			Ingress:   "hls",
			SourceURL: origin.URL + "/placeholder/live.m3u8",
			Resolver:  "storm-res",
			OnDemand:  true,
		}},
	}

	db, err := store.Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	if err := db.SeedFromConfig(cfg); err != nil {
		t.Fatal(err)
	}

	obs := observe.New()
	cat := catalog.New(cfg, db)
	puller := pull.New(pull.Options{
		Observe:      obs,
		Allowed:      cfg.ExplicitAllowedHostSet(),
		MaxPlaylist:  cfg.Security.MaxPlaylistBytes,
		StallTimeout: 5 * time.Second,
	})
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	sessions := session.NewManager(cat, puller, obs, dir, config.FFmpeg{}, nil, log, nil)
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	sessions.Start(ctx)

	authSvc, err := auth.New(cfg.Auth, time.Hour, auth.Options{DataDir: dir})
	if err != nil {
		t.Fatal(err)
	}
	srv := httpserver.New(httpserver.Deps{
		Cfg:      cfg,
		Auth:     authSvc,
		Catalog:  cat,
		Sessions: sessions,
		Observe:  obs,
		Store:    db,
		Log:      log,
		Allowed:  cfg.AllowedHostSet(),
	})
	handler := srv.Handler()

	warmReq := httptest.NewRequest(http.MethodGet, "/v1/play/hls-storm/index.m3u8", nil)
	warmRec := httptest.NewRecorder()
	handler.ServeHTTP(warmRec, warmReq)
	if warmRec.Code != http.StatusOK {
		t.Fatalf("warmup failed: %d %s", warmRec.Code, warmRec.Body.String())
	}
	if resolverCalls.Load() != 1 {
		t.Fatalf("expected 1 initial resolver call, got %d", resolverCalls.Load())
	}

	time.Sleep(2100 * time.Millisecond)
	activeTicketIssued.Store(1)
	currentTicket.Store(&ticket2)

	const stormConcurrency = 200
	const upstreamConcurrency = 32
	startGate := make(chan struct{})
	slots := make(chan struct{}, upstreamConcurrency)
	var wg sync.WaitGroup
	var badResponses atomic.Int32
	var lastBad atomic.Value
	lastBad.Store("")

	for range stormConcurrency {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-startGate
			slots <- struct{}{}
			defer func() { <-slots }()
			req := httptest.NewRequest(http.MethodGet, "/v1/play/hls-storm/index.m3u8", nil)
			rec := httptest.NewRecorder()
			handler.ServeHTTP(rec, req)
			if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "/v1/play/hls-storm/u/") {
				badResponses.Add(1)
				lastBad.Store(strconv.Itoa(rec.Code) + " " + rec.Body.String())
			}
		}()
	}
	close(startGate)
	wg.Wait()

	if bad := badResponses.Load(); bad != 0 {
		t.Fatalf("expected all %d viewers to recover transparently from 403, got %d failures, last: %v", stormConcurrency, bad, lastBad.Load())
	}
	if totalRes := resolverCalls.Load(); totalRes != 2 {
		t.Fatalf("expected singleflight + cooldown to coalesce 200-way 403 storm into exactly 1 refresh (total=2), got %d", totalRes)
	}
}
