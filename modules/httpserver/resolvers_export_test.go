//go:build !lite

package httpserver_test

import (
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"regexp"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/babywbx/kiln/modules/auth"
	"github.com/babywbx/kiln/modules/catalog"
	"github.com/babywbx/kiln/modules/config"
	"github.com/babywbx/kiln/modules/httpserver"
	"github.com/babywbx/kiln/modules/observe"
	"github.com/babywbx/kiln/modules/pull"
	"github.com/babywbx/kiln/modules/session"
	"github.com/babywbx/kiln/modules/store"
)

func TestAdminResolversTwoStageProbeAndSelectiveExport(t *testing.T) {
	t.Parallel()

	const (
		expectedAuthHeader = "Bearer super-secret-resolver-token"
		dynamicKID         = "11223344556677889900aabbccddeeff"
		dynamicKey         = "ffeeddccbbaa00998877665544332211"
	)

	var sourceHits atomic.Int32
	var keyHits atomic.Int32
	var mediaHits atomic.Int32

	var originURL string
	origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/resolve/source":
			if r.Header.Get("Authorization") != expectedAuthHeader {
				http.Error(w, "bad resolver auth", http.StatusUnauthorized)
				return
			}
			sourceHits.Add(1)
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"source_url": originURL + "/signed/live.mpd",
				"headers":    map[string]string{"X-Edge-Ticket": "ticket-ok"},
				"ttl_sec":    60,
				"context":    map[string]string{"asset": "news-hd"},
			})
		case "/resolve/key":
			if r.Header.Get("Authorization") != expectedAuthHeader {
				http.Error(w, "bad resolver auth", http.StatusUnauthorized)
				return
			}
			var body struct {
				KIDs    []string          `json:"kids"`
				Context map[string]string `json:"context"`
			}
			_ = json.NewDecoder(r.Body).Decode(&body)
			if len(body.KIDs) == 0 {
				http.Error(w, "missing kids", http.StatusBadRequest)
				return
			}
			keyHits.Add(1)
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"keys":    []string{dynamicKID + ":" + dynamicKey},
				"ttl_sec": 120,
			})
		case "/signed/live.mpd":
			if r.Header.Get("X-Edge-Ticket") != "ticket-ok" {
				http.Error(w, "missing edge ticket", http.StatusForbidden)
				return
			}
			mediaHits.Add(1)
			w.Header().Set("Content-Type", "application/dash+xml")
			_, _ = io.WriteString(w, `<?xml version="1.0" encoding="UTF-8"?>
<MPD xmlns="urn:mpeg:dash:schema:mpd:2011" xmlns:cenc="urn:mpeg:cenc:2013" type="dynamic" minimumUpdatePeriod="PT2S" availabilityStartTime="1970-01-01T00:00:00Z" timeShiftBufferDepth="PT30S">
  <Period id="p0" start="PT0S">
    <AdaptationSet mimeType="video/mp4" codecs="avc1.64001f" width="1280" height="720" frameRate="25">
      <ContentProtection schemeIdUri="urn:mpeg:dash:mp4protection:2011" value="cenc" cenc:default_KID="11223344-5566-7788-9900-aabbccddeeff"/>
      <SegmentTemplate timescale="1000" duration="2000" initialization="init-$RepresentationID$.m4s" media="seg-$RepresentationID$-$Number$.m4s" startNumber="1"/>
      <Representation id="v720" bandwidth="2500000"/>
    </AdaptationSet>
  </Period>
</MPD>`)
		case "/hls/news.m3u8":
			w.Header().Set("Content-Type", "application/vnd.apple.mpegurl")
			_, _ = io.WriteString(w, "#EXTM3U\n#EXT-X-VERSION:3\n#EXT-X-TARGETDURATION:4\n#EXTINF:4.0,\nseg0.ts\n")
		case "/hls/sports.m3u8":
			w.Header().Set("Content-Type", "application/vnd.apple.mpegurl")
			_, _ = io.WriteString(w, "#EXTM3U\n#EXT-X-VERSION:3\n#EXT-X-TARGETDURATION:4\n#EXTINF:4.0,\nsports0.ts\n")
		default:
			http.NotFound(w, r)
		}
	}))
	originURL = origin.URL
	t.Cleanup(origin.Close)

	dir := t.TempDir()
	playAuth := true
	cfg := config.File{
		Server: config.Server{PublicBaseURL: "http://kiln.test", DataDir: dir, ReadTimeout: 5, IdleTimeout: 30},
		Auth: config.Auth{TokenIssuer: "kiln", TokenAudience: "kiln", Users: []config.User{{
			Username: "admin", PasswordHash: testHashSecret(), Role: "admin",
		}}},
		Security: config.Security{
			MaxBodyBytes:     1 << 20,
			MaxPlaylistBytes: 1 << 20,
			AllowedHosts:     []string{"127.0.0.1"},
			PlayRequireAuth:  &playAuth,
		},
		Packager: config.Packager{
			Engine:          config.EngineAuto,
			MaxSegmentBytes: 4 << 20,
		},
		Channels: []config.Channel{
			{
				ID:        "ch-news",
				Title:     "News Channel",
				Group:     "News",
				Ingress:   "hls",
				SourceURL: origin.URL + "/hls/news.m3u8",
				OnDemand:  true,
			},
			{
				ID:        "ch-sports",
				Title:     "Sports Channel",
				Group:     "Sports",
				Ingress:   "hls",
				SourceURL: origin.URL + "/hls/sports.m3u8",
				OnDemand:  true,
			},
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

	obs := observe.New()
	authSvc, err := auth.New(cfg.Auth, time.Hour, auth.Options{DataDir: dir})
	if err != nil {
		t.Fatal(err)
	}
	login, err := authSvc.Login("admin", "secret")
	if err != nil {
		t.Fatal(err)
	}

	cat := catalog.New(cfg, db)
	puller := pull.New(pull.Options{
		Observe:      obs,
		Allowed:      cfg.ExplicitAllowedHostSet(),
		MaxPlaylist:  cfg.Security.MaxPlaylistBytes,
		StallTimeout: 5 * time.Second,
	})
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	sessions := session.NewManager(cat, puller, obs, dir, cfg.FFmpeg, nil, log, nil)
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	sessions.Start(ctx)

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
	ts := httptest.NewServer(srv.Handler())
	t.Cleanup(ts.Close)

	created := adminJSON(t, http.MethodPost, ts.URL+"/v1/admin/resolvers", login.Token, map[string]any{
		"id":         "edge-dyn",
		"name":       "Edge Dynamic",
		"source_url": origin.URL + "/resolve/source",
		"key_url":    origin.URL + "/resolve/key",
		"proxy":      "direct",
		"timeout_ms": 4000,
		"headers": map[string]string{
			"Authorization": expectedAuthHeader,
			"X-Client":      "kiln-node",
		},
	})
	if created.StatusCode != http.StatusCreated {
		t.Fatalf("create resolver %d %s", created.StatusCode, created.Body)
	}
	if strings.Contains(string(created.Body), "super-secret-resolver-token") {
		t.Fatalf("resolver secret header leaked in create response: %s", created.Body)
	}

	listed := adminJSON(t, http.MethodGet, ts.URL+"/v1/admin/resolvers", login.Token, nil)
	if listed.StatusCode != http.StatusOK {
		t.Fatalf("list resolvers %d %s", listed.StatusCode, listed.Body)
	}
	var listResp struct {
		Resolvers []struct {
			ID       string            `json:"id"`
			Revision int64             `json:"revision"`
			Headers  map[string]string `json:"headers"`
		} `json:"resolvers"`
		DefaultKeyResolver string `json:"default_key_resolver"`
	}
	if err := json.Unmarshal(listed.Body, &listResp); err != nil || len(listResp.Resolvers) != 1 {
		t.Fatalf("unexpected resolver list: %v %s", err, listed.Body)
	}
	if listResp.Resolvers[0].Headers["Authorization"] != "" || listResp.Resolvers[0].Headers["X-Client"] != "kiln-node" {
		t.Fatalf("unexpected masked headers: %#v", listResp.Resolvers[0].Headers)
	}
	rev1 := listResp.Resolvers[0].Revision

	updated := adminJSONHeaders(t, http.MethodPut, ts.URL+"/v1/admin/resolvers/edge-dyn", login.Token, map[string]any{
		"name":       "Edge Dynamic v2",
		"source_url": origin.URL + "/resolve/source",
		"key_url":    origin.URL + "/resolve/key",
		"proxy":      "direct",
		"timeout_ms": 5000,
		"headers": map[string]string{
			"Authorization": "",
			"X-Client":      "kiln-node-v2",
		},
	}, map[string]string{"If-Match": strconv.FormatInt(rev1, 10)})
	if updated.StatusCode != http.StatusOK {
		t.Fatalf("update resolver %d %s", updated.StatusCode, updated.Body)
	}

	tested := adminJSON(t, http.MethodPost, ts.URL+"/v1/admin/resolvers/test", login.Token, map[string]any{
		"profile": map[string]any{
			"id":         "edge-dyn",
			"source_url": origin.URL + "/resolve/source",
			"key_url":    origin.URL + "/resolve/key",
			"proxy":      "direct",
		},
		"test_source_url": origin.URL + "/placeholder/live.mpd",
		"test_kids":       []string{dynamicKID},
	})
	if tested.StatusCode != http.StatusOK || !strings.Contains(string(tested.Body), `"keys_resolved":1`) {
		t.Fatalf("test resolver failed (backfilled Authorization should work): %d %s", tested.StatusCode, tested.Body)
	}

	var capturedAuth atomic.Value
	capturedAuth.Store("")
	foreign := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		capturedAuth.Store(r.Header.Get("Authorization"))
		_, _ = w.Write([]byte(`{"ttl_sec":60}`))
	}))
	t.Cleanup(foreign.Close)
	foreignTest := adminJSON(t, http.MethodPost, ts.URL+"/v1/admin/resolvers/test", login.Token, map[string]any{
		"profile": map[string]any{
			"id":         "edge-dyn",
			"source_url": foreign.URL + "/collect",
			"proxy":      "direct",
		},
		"test_source_url": origin.URL + "/placeholder/live.mpd",
	})
	if foreignTest.StatusCode != http.StatusOK {
		t.Fatalf("foreign resolver test %d %s", foreignTest.StatusCode, foreignTest.Body)
	}
	if got, _ := capturedAuth.Load().(string); got != "" {
		t.Fatalf("stored resolver secret was sent to a new endpoint host: %q", got)
	}

	moved := adminJSONHeaders(t, http.MethodPut, ts.URL+"/v1/admin/resolvers/edge-dyn", login.Token, map[string]any{
		"source_url": foreign.URL + "/collect",
		"key_url":    origin.URL + "/resolve/key",
		"proxy":      "direct",
		"headers":    map[string]string{"Authorization": ""},
	}, map[string]string{"If-Match": strconv.FormatInt(rev1+1, 10)})
	if moved.StatusCode != http.StatusBadRequest {
		t.Fatalf("moving the endpoint host must require re-entering secrets, got %d %s", moved.StatusCode, moved.Body)
	}

	probed := adminJSON(t, http.MethodPost, ts.URL+"/v1/admin/source-probes", login.Token, map[string]any{
		"id":         "ch-dash-dyn",
		"title":      "Dynamic DASH",
		"ingress":    "dash",
		"source_url": origin.URL + "/placeholder/live.mpd",
		"resolver":   "edge-dyn",
	})
	if probed.StatusCode != http.StatusOK {
		t.Fatalf("2-stage source probe failed: %d %s", probed.StatusCode, probed.Body)
	}
	var probeResp struct {
		OK         bool `json:"ok"`
		Inspection struct {
			Encrypted      bool     `json:"encrypted"`
			KeyStatus      string   `json:"key_status"`
			MissingKeyKIDs []string `json:"missing_key_kids"`
		} `json:"inspection"`
	}
	if err := json.Unmarshal(probed.Body, &probeResp); err != nil {
		t.Fatal(err)
	}
	if !probeResp.OK || !probeResp.Inspection.Encrypted || probeResp.Inspection.KeyStatus != "matched" || len(probeResp.Inspection.MissingKeyKIDs) != 0 {
		t.Fatalf("expected 2-stage probe to match dynamic KID, got %+v (%s)", probeResp, probed.Body)
	}
	if sourceHits.Load() < 2 || keyHits.Load() < 2 || mediaHits.Load() < 1 {
		t.Fatalf("expected resolver stages and signed MPD hit, got source=%d key=%d media=%d", sourceHits.Load(), keyHits.Load(), mediaHits.Load())
	}

	createDash := adminJSON(t, http.MethodPost, ts.URL+"/v1/admin/channels", login.Token, map[string]any{
		"id":         "ch-dash-dyn",
		"title":      "Dynamic DASH",
		"group":      "Movies",
		"ingress":    "dash",
		"source_url": origin.URL + "/placeholder/live.mpd",
		"resolver":   "edge-dyn",
		"on_demand":  true,
	})
	if createDash.StatusCode != http.StatusOK {
		t.Fatalf("create dash channel with resolver without keys_file: %d %s", createDash.StatusCode, createDash.Body)
	}

	delInUse := adminJSONHeaders(t, http.MethodDelete, ts.URL+"/v1/admin/resolvers/edge-dyn", login.Token, nil, map[string]string{
		"If-Match": strconv.FormatInt(rev1+1, 10),
	})
	if delInUse.StatusCode != http.StatusBadRequest {
		t.Fatalf("deleting referenced resolver must return 400, got %d %s", delInUse.StatusCode, delInUse.Body)
	}

	setDef := adminJSON(t, http.MethodPut, ts.URL+"/v1/admin/resolvers/default", login.Token, map[string]any{
		"resolver_id": "edge-dyn",
	})
	if setDef.StatusCode != http.StatusOK {
		t.Fatalf("set default key resolver: %d %s", setDef.StatusCode, setDef.Body)
	}

	delDash := adminJSONHeaders(t, http.MethodDelete, ts.URL+"/v1/admin/channels/ch-dash-dyn", login.Token, nil, map[string]string{
		"If-Match": "1",
	})
	if delDash.StatusCode != http.StatusOK {
		t.Fatalf("delete dash channel: %d %s", delDash.StatusCode, delDash.Body)
	}
	clearDef := adminJSON(t, http.MethodPut, ts.URL+"/v1/admin/resolvers/default", login.Token, map[string]any{
		"resolver_id": "",
	})
	if clearDef.StatusCode != http.StatusOK {
		t.Fatalf("clear default key resolver: %d %s", clearDef.StatusCode, clearDef.Body)
	}
	delFree := adminJSONHeaders(t, http.MethodDelete, ts.URL+"/v1/admin/resolvers/edge-dyn", login.Token, nil, map[string]string{
		"If-Match": strconv.FormatInt(rev1+1, 10),
	})
	if delFree.StatusCode != http.StatusOK {
		t.Fatalf("delete unreferenced resolver: %d %s", delFree.StatusCode, delFree.Body)
	}

	emptyExport := adminJSON(t, http.MethodPost, ts.URL+"/v1/admin/exports/m3u", login.Token, map[string]any{
		"group": "NonExistent",
	})
	if emptyExport.StatusCode != http.StatusBadRequest {
		t.Fatalf("empty group export should return 400, got %d %s", emptyExport.StatusCode, emptyExport.Body)
	}

	scopedExport := adminJSON(t, http.MethodPost, ts.URL+"/v1/admin/exports/m3u", login.Token, map[string]any{
		"group": "News",
	})
	if scopedExport.StatusCode != http.StatusCreated {
		t.Fatalf("group export failed: %d %s", scopedExport.StatusCode, scopedExport.Body)
	}
	m3uText := string(scopedExport.Body)
	if !strings.Contains(m3uText, "/play/ch-news/index.m3u8") || strings.Contains(m3uText, "ch-sports") {
		t.Fatalf("expected only ch-news in group export, got:\n%s", m3uText)
	}

	tokenRe := regexp.MustCompile(`/p/([^/]+)/play/ch-news/index\.m3u8`)
	m := tokenRe.FindStringSubmatch(m3uText)
	if len(m) != 2 {
		t.Fatalf("failed to extract path token from exported M3U:\n%s", m3uText)
	}
	exportedToken := m[1]

	allowedResp, err := http.Get(ts.URL + "/p/" + exportedToken + "/play/ch-news/index.m3u8")
	if err != nil {
		t.Fatal(err)
	}
	_ = allowedResp.Body.Close()
	if allowedResp.StatusCode != http.StatusOK {
		t.Fatalf("exported channel should be playable with scoped token, got %d", allowedResp.StatusCode)
	}

	deniedResp, err := http.Get(ts.URL + "/p/" + exportedToken + "/play/ch-sports/index.m3u8")
	if err != nil {
		t.Fatal(err)
	}
	_ = deniedResp.Body.Close()
	if deniedResp.StatusCode != http.StatusForbidden {
		t.Fatalf("unexported channel must be denied (403) with scoped token, got %d", deniedResp.StatusCode)
	}

	importPreview := adminJSON(t, http.MethodPost, ts.URL+"/v1/admin/import/m3u", login.Token, map[string]any{
		"content": "#EXTM3U\n#EXTINF:-1 tvg-id=\"ch-news\" group-title=\"News Updated\",News Channel HD\n" + origin.URL + "/hls/news.m3u8\n",
		"apply":   false,
	})
	if importPreview.StatusCode != http.StatusOK || !strings.Contains(string(importPreview.Body), `"updated":1`) {
		t.Fatalf("import preview failed: %d %s", importPreview.StatusCode, importPreview.Body)
	}
	chDetail := adminJSON(t, http.MethodGet, ts.URL+"/v1/admin/channels/ch-news", login.Token, nil)
	var detailResp struct {
		Revision int64 `json:"revision"`
	}
	if err := json.Unmarshal(chDetail.Body, &detailResp); err != nil {
		t.Fatal(err)
	}
	importApply := adminJSON(t, http.MethodPost, ts.URL+"/v1/admin/import/m3u", login.Token, map[string]any{
		"content":   "#EXTM3U\n#EXTINF:-1 tvg-id=\"ch-news\" group-title=\"News Updated\",News Channel HD\n" + origin.URL + "/hls/news.m3u8\n",
		"apply":     true,
		"revisions": map[string]int64{"ch-news": detailResp.Revision},
	})
	if importApply.StatusCode != http.StatusOK || !strings.Contains(string(importApply.Body), `"updated":1`) {
		t.Fatalf("import apply failed: %d %s", importApply.StatusCode, importApply.Body)
	}
}
