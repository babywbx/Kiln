//go:build !lite

package httpserver_test

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/babywbx/kiln/modules/admintoken"
	"github.com/babywbx/kiln/modules/auth"
	"github.com/babywbx/kiln/modules/catalog"
	"github.com/babywbx/kiln/modules/config"
	"github.com/babywbx/kiln/modules/epg"
	"github.com/babywbx/kiln/modules/httpserver"
	"github.com/babywbx/kiln/modules/observe"
	"github.com/babywbx/kiln/modules/proxyegress"
	"github.com/babywbx/kiln/modules/pull"
	"github.com/babywbx/kiln/modules/session"
	"github.com/babywbx/kiln/modules/store"
)

func TestAdminBulkRunModeAllGroupSelectedAndLiveSessionReconcile(t *testing.T) {
	t.Parallel()

	origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/vnd.apple.mpegurl")
		_, _ = io.WriteString(w, "#EXTM3U\n#EXT-X-VERSION:3\n#EXT-X-TARGETDURATION:4\n#EXTINF:4.0,\nseg1.ts\n")
	}))
	t.Cleanup(origin.Close)

	dir := t.TempDir()
	cfg := config.File{
		Server:   config.Server{PublicBaseURL: "http://kiln.test", DataDir: dir, ReadTimeout: 5, IdleTimeout: 30},
		Auth:     config.Auth{TokenIssuer: "kiln", TokenAudience: "kiln", Users: []config.User{{Username: "admin", PasswordHash: testHashSecret(), Role: "admin"}}},
		Security: config.Security{MaxBodyBytes: 1 << 20, AllowedHosts: []string{"127.0.0.1", "localhost"}},
		Channels: []config.Channel{
			{ID: "news-1", Title: "News 1", Group: "News", SourceURL: origin.URL + "/news1.m3u8", Ingress: "hls", OnDemand: true, Autostart: false},
			{ID: "sports-1", Title: "Sports 1", Group: "Sports", SourceURL: origin.URL + "/sports1.m3u8", Ingress: "hls", OnDemand: true, Autostart: false},
			{ID: "sports-2", Title: "Sports 2", Group: "Sports", SourceURL: origin.URL + "/sports2.m3u8", Ingress: "hls", OnDemand: true, Autostart: false},
			{ID: "misc-off", Title: "Disabled Misc", Group: "", SourceURL: origin.URL + "/misc.m3u8", Ingress: "hls", Disabled: true, OnDemand: true, Autostart: false},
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
	egressRouter, err := proxyegress.NewRouter(proxyegress.Config{Default: proxyegress.Direct, PlaylistPolicy: proxyegress.PolicyRewrite})
	if err != nil {
		t.Fatal(err)
	}
	pullClient := pull.New(pull.Options{Observe: obs, Allowed: cfg.ExplicitAllowedHostSet(), Router: egressRouter})
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	sessions := session.NewNativeManager(cat, pullClient, obs, dir, cfg.FFmpeg, nil, logger, egressRouter)
	runCtx, cancelRun := context.WithCancel(context.Background())
	sessions.Start(runCtx)
	t.Cleanup(func() {
		cancelRun()
		sessions.Shutdown()
	})

	srv := httpserver.New(httpserver.Deps{
		Cfg: cfg, Auth: authSvc, Catalog: cat, Sessions: sessions, Observe: obs, Store: db, Egress: egressRouter, Log: logger, Allowed: cfg.ExplicitAllowedHostSet(),
	})
	ts := httptest.NewServer(srv.Handler())
	t.Cleanup(ts.Close)

	badMode := adminJSON(t, http.MethodPost, ts.URL+"/v1/admin/channels/run-mode", login.Token, map[string]any{"mode": "turbo"})
	if badMode.StatusCode != http.StatusBadRequest {
		t.Fatalf("bad mode = %d %s", badMode.StatusCode, badMode.Body)
	}
	emptyIDs := adminJSON(t, http.MethodPost, ts.URL+"/v1/admin/channels/run-mode", login.Token, map[string]any{"mode": "persistent", "channel_ids": []string{}})
	if emptyIDs.StatusCode != http.StatusBadRequest {
		t.Fatalf("empty channel_ids = %d %s", emptyIDs.StatusCode, emptyIDs.Body)
	}
	missingGroup := adminJSON(t, http.MethodPost, ts.URL+"/v1/admin/channels/run-mode", login.Token, map[string]any{"mode": "prewarm", "group": "NonExistent"})
	if missingGroup.StatusCode != http.StatusBadRequest {
		t.Fatalf("missing group = %d %s", missingGroup.StatusCode, missingGroup.Body)
	}

	groupSwitch := adminJSON(t, http.MethodPost, ts.URL+"/v1/admin/channels/run-mode", login.Token, map[string]any{
		"mode":  "prewarm",
		"group": "Sports",
	})
	if groupSwitch.StatusCode != http.StatusOK || !strings.Contains(string(groupSwitch.Body), `"changed":2`) {
		t.Fatalf("group switch = %d %s", groupSwitch.StatusCode, groupSwitch.Body)
	}
	sp1, _, _ := db.GetChannelRow("sports-1")
	nw1, _, _ := db.GetChannelRow("news-1")
	if !sp1.Channel.OnDemand || !sp1.Channel.Autostart || sp1.Revision != 2 {
		t.Fatalf("sports-1 after prewarm = %+v rev=%d", sp1.Channel, sp1.Revision)
	}
	if !nw1.Channel.OnDemand || nw1.Channel.Autostart || nw1.Revision != 1 {
		t.Fatalf("news-1 unexpectedly mutated = %+v rev=%d", nw1.Channel, nw1.Revision)
	}

	idempotent := adminJSON(t, http.MethodPost, ts.URL+"/v1/admin/channels/run-mode", login.Token, map[string]any{
		"mode":  "prewarm",
		"group": "Sports",
	})
	if idempotent.StatusCode != http.StatusOK || !strings.Contains(string(idempotent.Body), `"changed":0`) {
		t.Fatalf("idempotent switch = %d %s", idempotent.StatusCode, idempotent.Body)
	}

	selectedSwitch := adminJSON(t, http.MethodPost, ts.URL+"/v1/admin/channels/run-mode", login.Token, map[string]any{
		"mode":        "persistent",
		"channel_ids": []string{"news-1", "misc-off"},
	})
	if selectedSwitch.StatusCode != http.StatusOK || !strings.Contains(string(selectedSwitch.Body), `"changed":2`) {
		t.Fatalf("selected persistent switch = %d %s", selectedSwitch.StatusCode, selectedSwitch.Body)
	}

	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if sess, ok := sessions.Get("news-1"); ok && sess.State() == "running" {
			break
		}
		time.Sleep(15 * time.Millisecond)
	}
	liveNews, ok := sessions.Get("news-1")
	if !ok || liveNews.State() != "running" {
		t.Fatalf("expected news-1 persistent session to start automatically, got ok=%v", ok)
	}
	if _, offRunning := sessions.Get("misc-off"); offRunning {
		t.Fatal("disabled channel misc-off should not start a session")
	}

	allOndemand := adminJSON(t, http.MethodPost, ts.URL+"/v1/admin/channels/run-mode", login.Token, map[string]any{
		"mode": "on-demand",
	})
	if allOndemand.StatusCode != http.StatusOK || !strings.Contains(string(allOndemand.Body), `"changed":4`) {
		t.Fatalf("all on-demand switch = %d %s", allOndemand.StatusCode, allOndemand.Body)
	}
	snapCh, _, _, _ := liveNews.SourceSnapshot()
	if !snapCh.OnDemand || snapCh.Autostart {
		t.Fatalf("active session did not hot-update run mode: %+v", snapCh)
	}
}

func TestAdminBackupExportAndRestoreMergeReplaceSecretsAndRBAC(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	cfg := config.File{
		Server:   config.Server{PublicBaseURL: "http://initial.kiln.test", DataDir: dir, ReadTimeout: 5, IdleTimeout: 30},
		Auth:     config.Auth{TokenIssuer: "kiln", TokenAudience: "kiln", Users: []config.User{{Username: "admin", PasswordHash: testHashSecret(), Role: "admin"}}},
		Security: config.Security{MaxBodyBytes: 1 << 20},
		Proxies: []config.ProxyProfile{{
			ID:   "proxy-edge",
			Name: "Edge Proxy",
			URL:  "socks5h://proxyuser:proxypass-secret@127.0.0.1:1080",
		}},
		Egress: config.Egress{
			Default:        "direct",
			PlaylistPolicy: "rewrite",
			Rules: []config.EgressRule{{
				ID:       "rule-edge",
				Priority: 50,
				Kind:     "host_suffix",
				Pattern:  "media.example.com",
				Proxy:    "proxy-edge",
			}},
		},
		Resolvers: []config.ResolverProfile{{
			ID:        "drm-main",
			Name:      "Main DRM",
			SourceURL: "https://resolver.example.com/v1/source",
			KeyURL:    "https://resolver.example.com/v1/key",
			Proxy:     "proxy-edge",
			Headers: map[string]string{
				"Authorization": "Bearer resolver-secret-token-999",
				"X-Tier":        "edge",
			},
			TimeoutMS: 4500,
		}},
		Packager: config.Packager{KeyResolver: "drm-main"},
		Channels: []config.Channel{
			{
				ID:        "ch-dash",
				Title:     "Cinema DASH",
				Group:     "Movies",
				SourceURL: "https://media.example.com/cinema/live.mpd",
				Ingress:   "dash",
				Resolver:  "drm-main",
				OnDemand:  false,
				Autostart: true,
				Headers: map[string]string{
					"Cookie":   "sid=channel-secret-cookie-777",
					"X-Device": "stb-4k",
				},
			},
			{
				ID:        "ch-hls",
				Title:     "News HLS",
				Group:     "News",
				SourceURL: "https://media.example.com/news/index.m3u8",
				Ingress:   "hls",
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
	if err := db.UpsertEPGSource(store.EPGSourceRow{
		ID: "custom-epg", Name: "Custom Guide", URL: "https://guide.example.com/epg.xml.gz", Timezone: "UTC", Proxy: "proxy-edge", Enabled: true,
	}); err != nil {
		t.Fatal(err)
	}
	if err := db.HideEPGSourceIfRevision("global-1", 0); err != nil {
		t.Fatal(err)
	}
	snap, err := db.GetRuntimeSettingsSnapshot()
	if err != nil {
		t.Fatal(err)
	}
	if err := db.ReplaceRuntimeSettings("https://live.kiln.example", "45", false, snap.Revision); err != nil {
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

	writeOnlyPlain, writeOnlyRow, err := admintoken.NewRow("writer", "no delete", "admin", []string{"read", "write"}, 0)
	if err != nil {
		t.Fatal(err)
	}
	if err := db.InsertAdminAPIToken(writeOnlyRow); err != nil {
		t.Fatal(err)
	}
	fullPlain, fullRow, err := admintoken.NewRow("manager", "with delete", "admin", []string{"read", "write", "delete"}, 0)
	if err != nil {
		t.Fatal(err)
	}
	if err := db.InsertAdminAPIToken(fullRow); err != nil {
		t.Fatal(err)
	}

	obs := observe.New()
	cat := catalog.New(cfg, db)
	egressCfg, err := proxyegress.ConfigFromStore(db, cfg)
	if err != nil {
		t.Fatal(err)
	}
	egressRouter, err := proxyegress.NewRouter(egressCfg)
	if err != nil {
		t.Fatal(err)
	}
	pullClient := pull.New(pull.Options{Observe: obs, Allowed: cfg.ExplicitAllowedHostSet(), Router: egressRouter})
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	sessions := session.NewNativeManager(cat, pullClient, obs, dir, cfg.FFmpeg, nil, logger, egressRouter)
	t.Cleanup(sessions.Shutdown)
	epgSvc := epg.NewService(epg.ServiceConfig{}, &epg.Fetcher{}, nil)

	srv := httpserver.New(httpserver.Deps{
		Cfg: cfg, Auth: authSvc, Catalog: cat, Sessions: sessions, Observe: obs, Store: db, EPG: epgSvc, Egress: egressRouter, Log: logger,
	})
	ts := httptest.NewServer(srv.Handler())
	t.Cleanup(ts.Close)

	exportReq, _ := http.NewRequest(http.MethodGet, ts.URL+"/v1/admin/backup", nil)
	exportReq.Header.Set("Authorization", "Bearer "+writeOnlyPlain)
	exportRes, err := http.DefaultClient.Do(exportReq)
	if err != nil {
		t.Fatal(err)
	}
	backupBytes, _ := io.ReadAll(exportRes.Body)
	_ = exportRes.Body.Close()
	if exportRes.StatusCode != http.StatusOK {
		t.Fatalf("export backup = %d %s", exportRes.StatusCode, backupBytes)
	}
	rawBackup := string(backupBytes)
	for _, secret := range []string{"proxypass-secret", "resolver-secret-token-999", "channel-secret-cookie-777"} {
		if strings.Contains(rawBackup, secret) {
			t.Fatalf("exported backup leaked secret %q: %s", secret, rawBackup)
		}
	}

	var bundle map[string]any
	if err := json.Unmarshal(backupBytes, &bundle); err != nil {
		t.Fatalf("unmarshal backup: %v", err)
	}
	if got, _ := bundle["redacted_secrets"].(float64); int(got) != 3 {
		t.Fatalf("expected redacted_secrets=3, got %v", bundle["redacted_secrets"])
	}

	driftCh := adminJSON(t, http.MethodPost, ts.URL+"/v1/admin/channels", login.Token, map[string]any{
		"id": "ch-drift", "title": "Drift", "ingress": "hls", "source_url": "https://media.example.com/drift.m3u8",
	})
	if driftCh.StatusCode != http.StatusOK {
		t.Fatalf("create drift channel = %d %s", driftCh.StatusCode, driftCh.Body)
	}
	driftRes := adminJSON(t, http.MethodPost, ts.URL+"/v1/admin/resolvers", login.Token, map[string]any{
		"id": "res-drift", "name": "Drift Resolver", "source_url": "https://resolver.example.com/drift",
	})
	if driftRes.StatusCode != http.StatusCreated {
		t.Fatalf("create drift resolver = %d %s", driftRes.StatusCode, driftRes.Body)
	}
	curSettings, _ := db.GetRuntimeSettingsSnapshot()
	_ = db.ReplaceRuntimeSettings("https://drifted.example", "7", false, curSettings.Revision)

	deniedReplace := adminJSON(t, http.MethodPost, ts.URL+"/v1/admin/backup/restore", writeOnlyPlain, map[string]any{
		"bundle": bundle, "mode": "replace", "apply": false,
	})
	if deniedReplace.StatusCode != http.StatusForbidden {
		t.Fatalf("write-only token replace should be 403, got %d %s", deniedReplace.StatusCode, deniedReplace.Body)
	}
	allowedMergePreview := adminJSON(t, http.MethodPost, ts.URL+"/v1/admin/backup/restore", writeOnlyPlain, map[string]any{
		"bundle": bundle, "mode": "merge", "apply": false,
	})
	if allowedMergePreview.StatusCode != http.StatusOK {
		t.Fatalf("write-only token merge preview = %d %s", allowedMergePreview.StatusCode, allowedMergePreview.Body)
	}

	previewReplace := adminJSON(t, http.MethodPost, ts.URL+"/v1/admin/backup/restore", fullPlain, map[string]any{
		"bundle": bundle, "mode": "replace", "apply": false,
	})
	if previewReplace.StatusCode != http.StatusOK ||
		!strings.Contains(string(previewReplace.Body), `"preserved_secrets":3`) ||
		!strings.Contains(string(previewReplace.Body), `"missing_secrets":0`) {
		t.Fatalf("replace preview = %d %s", previewReplace.StatusCode, previewReplace.Body)
	}
	if _, exists, _ := db.GetChannel("ch-drift"); !exists {
		t.Fatal("dry-run preview should not delete ch-drift")
	}

	applyReplace := adminJSON(t, http.MethodPost, ts.URL+"/v1/admin/backup/restore", fullPlain, map[string]any{
		"bundle": bundle, "mode": "replace", "apply": true,
	})
	if applyReplace.StatusCode != http.StatusOK || !strings.Contains(string(applyReplace.Body), `"applied":true`) {
		t.Fatalf("replace apply = %d %s", applyReplace.StatusCode, applyReplace.Body)
	}

	if _, exists, _ := db.GetChannel("ch-drift"); exists {
		t.Fatal("replace restore did not remove ch-drift")
	}
	if _, exists, _ := db.GetResolverProfileRow("res-drift"); exists {
		t.Fatal("replace restore did not remove res-drift")
	}
	if gotBase := cat.PublicBase(); gotBase != "https://live.kiln.example" {
		t.Fatalf("restored public_base_url = %q", gotBase)
	}
	proxies, err := db.ListProxyProfiles()
	if err != nil || len(proxies) != 1 || !strings.Contains(proxies[0].URL, "proxyuser:proxypass-secret@") {
		t.Fatalf("proxy credentials not preserved: %+v err=%v", proxies, err)
	}
	resRow, found, err := db.GetResolverProfileRow("drm-main")
	if err != nil || !found || resRow.Profile.Headers["Authorization"] != "Bearer resolver-secret-token-999" {
		t.Fatalf("resolver secret header not preserved: %+v found=%v err=%v", resRow, found, err)
	}
	chRow, found, err := db.GetChannelRow("ch-dash")
	if err != nil || !found || chRow.Channel.Headers["Cookie"] != "sid=channel-secret-cookie-777" {
		t.Fatalf("channel secret header not preserved: %+v found=%v err=%v", chRow, found, err)
	}
	if len(epgSvc.Sources()) != 1 || epgSvc.Sources()[0].ID != "custom-epg" {
		t.Fatalf("live EPG service did not reload restored sources: %+v", epgSvc.Sources())
	}

	freshDir := t.TempDir()
	freshCfg := config.File{
		Server:   config.Server{PublicBaseURL: "http://fresh.test", DataDir: freshDir, ReadTimeout: 5, IdleTimeout: 30},
		Auth:     cfg.Auth,
		Security: cfg.Security,
	}
	freshDB, err := store.Open(freshDir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = freshDB.Close() })
	if err := freshDB.SeedFromConfig(freshCfg); err != nil {
		t.Fatal(err)
	}
	freshAuth, err := auth.New(freshCfg.Auth, time.Hour, auth.Options{DataDir: freshDir})
	if err != nil {
		t.Fatal(err)
	}
	freshLogin, err := freshAuth.Login("admin", "secret")
	if err != nil {
		t.Fatal(err)
	}
	freshCat := catalog.New(freshCfg, freshDB)
	freshRouter, _ := proxyegress.NewRouter(proxyegress.Config{Default: proxyegress.Direct, PlaylistPolicy: proxyegress.PolicyRewrite})
	freshObs := observe.New()
	freshPull := pull.New(pull.Options{Observe: freshObs, Router: freshRouter})
	freshSess := session.NewNativeManager(freshCat, freshPull, freshObs, freshDir, freshCfg.FFmpeg, nil, logger, freshRouter)
	t.Cleanup(freshSess.Shutdown)
	freshSrv := httpserver.New(httpserver.Deps{
		Cfg: freshCfg, Auth: freshAuth, Catalog: freshCat, Sessions: freshSess, Observe: freshObs, Store: freshDB, Egress: freshRouter, Log: logger,
	})
	freshTS := httptest.NewServer(freshSrv.Handler())
	t.Cleanup(freshTS.Close)

	crossRestore := adminJSON(t, http.MethodPost, freshTS.URL+"/v1/admin/backup/restore", freshLogin.Token, map[string]any{
		"bundle": bundle, "mode": "replace", "apply": true,
	})
	if crossRestore.StatusCode != http.StatusOK ||
		!strings.Contains(string(crossRestore.Body), `"preserved_secrets":0`) ||
		!strings.Contains(string(crossRestore.Body), `"missing_secrets":3`) {
		t.Fatalf("cross-instance restore = %d %s", crossRestore.StatusCode, crossRestore.Body)
	}

	var brokenBundle map[string]any
	_ = json.Unmarshal(backupBytes, &brokenBundle)
	brokenBundle["resolvers"] = []any{}
	badRestore := adminJSON(t, http.MethodPost, freshTS.URL+"/v1/admin/backup/restore", freshLogin.Token, map[string]any{
		"bundle": brokenBundle, "mode": "replace", "apply": true,
	})
	if badRestore.StatusCode != http.StatusBadRequest {
		t.Fatalf("broken cross-ref bundle should fail with 400, got %d %s", badRestore.StatusCode, badRestore.Body)
	}
	stillChannels, _ := freshDB.ListChannels(true)
	if len(stillChannels) != 2 {
		t.Fatalf("failed restore corrupted existing channels: %d", len(stillChannels))
	}
}

func TestAdminConcurrentRunModeAndBackupStress(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	channels := make([]config.Channel, 0, 32)
	groups := []string{"News", "Sports", "Cinema", ""}
	for i := range 32 {
		channels = append(channels, config.Channel{
			ID:        fmt.Sprintf("ch-%02d", i),
			Title:     fmt.Sprintf("Channel %02d", i),
			Group:     groups[i%len(groups)],
			SourceURL: fmt.Sprintf("https://stream.example.com/live/%02d/index.m3u8", i),
			Ingress:   "hls",
			OnDemand:  true,
		})
	}
	cfg := config.File{
		Server:   config.Server{PublicBaseURL: "http://kiln.stress", DataDir: dir, ReadTimeout: 5, IdleTimeout: 30},
		Auth:     config.Auth{TokenIssuer: "kiln", TokenAudience: "kiln", Users: []config.User{{Username: "admin", PasswordHash: testHashSecret(), Role: "admin"}}},
		Security: config.Security{MaxBodyBytes: 1 << 20},
		Channels: channels,
	}
	db, err := store.Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	if err := db.SeedFromConfig(cfg); err != nil {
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
	router, _ := proxyegress.NewRouter(proxyegress.Config{Default: proxyegress.Direct, PlaylistPolicy: proxyegress.PolicyRewrite})
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	pullClient := pull.New(pull.Options{Observe: obs, Router: router})
	sessions := session.NewNativeManager(cat, pullClient, obs, dir, cfg.FFmpeg, nil, logger, router)
	t.Cleanup(sessions.Shutdown)
	srv := httpserver.New(httpserver.Deps{
		Cfg: cfg, Auth: authSvc, Catalog: cat, Sessions: sessions, Observe: obs, Store: db, Egress: router, Log: logger,
	})
	ts := httptest.NewServer(srv.Handler())
	t.Cleanup(ts.Close)

	initialExportReq, _ := http.NewRequest(http.MethodGet, ts.URL+"/v1/admin/backup", nil)
	initialExportReq.Header.Set("Authorization", "Bearer "+login.Token)
	initialRes, err := http.DefaultClient.Do(initialExportReq)
	if err != nil {
		t.Fatal(err)
	}
	rawInitial, _ := io.ReadAll(initialRes.Body)
	_ = initialRes.Body.Close()
	var baseBundle map[string]any
	if err := json.Unmarshal(rawInitial, &baseBundle); err != nil {
		t.Fatal(err)
	}

	modes := []string{"ondemand", "prewarm", "persistent"}
	var wg sync.WaitGroup
	errCh := make(chan error, 64)

	for worker := range 8 {
		wg.Add(1)
		go func(wID int) {
			defer wg.Done()
			for iter := range 12 {
				switch (wID + iter) % 4 {
				case 0:
					res, rErr := adminJSONE(http.MethodPost, ts.URL+"/v1/admin/channels/run-mode", login.Token, map[string]any{
						"mode":  modes[(wID+iter)%len(modes)],
						"group": groups[(wID+iter)%len(groups)],
					})
					if rErr != nil {
						errCh <- rErr
						return
					}
					if res.StatusCode != http.StatusOK {
						errCh <- fmt.Errorf("run-mode status %d: %s", res.StatusCode, res.Body)
						return
					}
				case 1:
					req, _ := http.NewRequest(http.MethodGet, ts.URL+"/v1/admin/backup", nil)
					req.Header.Set("Authorization", "Bearer "+login.Token)
					resp, rErr := http.DefaultClient.Do(req)
					if rErr != nil {
						errCh <- rErr
						return
					}
					_, _ = io.Copy(io.Discard, resp.Body)
					_ = resp.Body.Close()
					if resp.StatusCode != http.StatusOK {
						errCh <- fmt.Errorf("backup export status %d", resp.StatusCode)
						return
					}
				case 2:
					restoreMode := "merge"
					if iter%3 == 0 {
						restoreMode = "replace"
					}
					res, rErr := adminJSONE(http.MethodPost, ts.URL+"/v1/admin/backup/restore", login.Token, map[string]any{
						"bundle": baseBundle,
						"mode":   restoreMode,
						"apply":  iter%2 == 0,
					})
					if rErr != nil {
						errCh <- rErr
						return
					}
					if res.StatusCode != http.StatusOK && res.StatusCode != http.StatusConflict {
						errCh <- fmt.Errorf("backup restore status %d: %s", res.StatusCode, res.Body)
						return
					}
				default:
					res, rErr := adminJSONE(http.MethodGet, ts.URL+"/v1/admin/channels", login.Token, nil)
					if rErr != nil {
						errCh <- rErr
						return
					}
					if res.StatusCode != http.StatusOK {
						errCh <- fmt.Errorf("list channels status %d", res.StatusCode)
						return
					}
				}
			}
		}(worker)
	}
	wg.Wait()
	close(errCh)
	for e := range errCh {
		t.Fatal(e)
	}

	finalChannels, err := db.ListChannels(true)
	if err != nil || len(finalChannels) != 32 {
		t.Fatalf("final channels count = %d err=%v", len(finalChannels), err)
	}

	var created sync.Map
	var restoreWG sync.WaitGroup
	restoreErrs := make(chan error, 64)
	for worker := range 4 {
		restoreWG.Add(2)
		go func(wID int) {
			defer restoreWG.Done()
			for iter := range 6 {
				id := fmt.Sprintf("late-%d-%d", wID, iter)
				res, rErr := adminJSONE(http.MethodPost, ts.URL+"/v1/admin/channels", login.Token, map[string]any{
					"id": id, "title": id, "ingress": "hls", "on_demand": true,
					"source_url": "https://stream.example.com/late/" + id + "/index.m3u8",
				})
				if rErr != nil {
					restoreErrs <- rErr
					return
				}
				if res.StatusCode == http.StatusOK {
					created.Store(id, struct{}{})
				}
			}
		}(worker)
		go func() {
			defer restoreWG.Done()
			for range 6 {
				res, rErr := adminJSONE(http.MethodPost, ts.URL+"/v1/admin/backup/restore", login.Token, map[string]any{
					"bundle": baseBundle, "mode": "merge", "apply": true,
				})
				if rErr != nil {
					restoreErrs <- rErr
					return
				}
				if res.StatusCode != http.StatusOK && res.StatusCode != http.StatusConflict {
					restoreErrs <- fmt.Errorf("merge restore status %d: %s", res.StatusCode, res.Body)
					return
				}
			}
		}()
	}
	restoreWG.Wait()
	close(restoreErrs)
	for e := range restoreErrs {
		t.Fatal(e)
	}
	created.Range(func(key, _ any) bool {
		if id, _ := key.(string); !channelExists(db, id) {
			t.Errorf("channel %v created during a merge restore was lost", key)
		}
		return true
	})
}

func adminJSONE(method, rawURL, token string, body any) (responseBody, error) {
	var reader io.Reader
	if body != nil {
		encoded, err := json.Marshal(body)
		if err != nil {
			return responseBody{}, err
		}
		reader = strings.NewReader(string(encoded))
	}
	req, err := http.NewRequest(method, rawURL, reader)
	if err != nil {
		return responseBody{}, err
	}
	req.Header.Set("Authorization", "Bearer "+token)
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return responseBody{}, err
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(resp.Body)
	if err != nil {
		return responseBody{}, err
	}
	return responseBody{StatusCode: resp.StatusCode, Body: data}, nil
}

func channelExists(db *store.DB, id string) bool {
	_, ok, err := db.GetChannel(id)
	return err == nil && ok
}
