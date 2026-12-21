//go:build !lite

package httpserver_test

import (
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/babywbx/kiln/modules/auth"
	"github.com/babywbx/kiln/modules/catalog"
	"github.com/babywbx/kiln/modules/config"
	"github.com/babywbx/kiln/modules/httpserver"
	"github.com/babywbx/kiln/modules/observe"
	"github.com/babywbx/kiln/modules/proxyegress"
	"github.com/babywbx/kiln/modules/pull"
	"github.com/babywbx/kiln/modules/session"
	"github.com/babywbx/kiln/modules/store"
)

func newGraphTestServer(t *testing.T) (*httptest.Server, string, *store.DB) {
	ts, token, db, _ := newGraphTestServerWithHandler(t)
	return ts, token, db
}

func newGraphTestServerWithHandler(t *testing.T) (*httptest.Server, string, *store.DB, http.Handler) {
	t.Helper()
	dir := t.TempDir()
	cfg := config.File{
		Server:    config.Server{PublicBaseURL: "http://kiln.test", DataDir: dir, ReadTimeout: 5, IdleTimeout: 30},
		Auth:      config.Auth{TokenIssuer: "kiln", TokenAudience: "kiln", Users: []config.User{{Username: "admin", PasswordHash: testHashSecret(), Role: "admin"}}},
		Security:  config.Security{MaxBodyBytes: 64 << 10},
		Upstreams: []config.Upstream{{ID: "media", BaseURL: "https://media.example.com"}},
		Proxies:   []config.ProxyProfile{{ID: "proxy-edge", Name: "Edge Proxy", URL: "http://127.0.0.1:3128"}},
		Egress:    config.Egress{Default: "direct", PlaylistPolicy: "rewrite"},
		Resolvers: []config.ResolverProfile{
			{ID: "res-key", KeyURL: "https://resolver.example.com/key", Proxy: "proxy-edge", Headers: map[string]string{"Authorization": "Bearer key-secret"}},
			{ID: "res-src", SourceURL: "https://resolver.example.com/source"},
		},
		Packager: config.Packager{KeyResolver: "res-key"},
		Channels: []config.Channel{
			{ID: "ch-dash", Title: "Movie Channel", Ingress: "dash", SourceURL: "https://media.example.com/movie.mpd", OnDemand: true},
			{ID: "ch-hls", Title: "News Channel", Ingress: "hls", SourceURL: "https://media.example.com/news.m3u8", Resolver: "res-src", OnDemand: true,
				Headers: map[string]string{"Cookie": "sid=channel-secret"}},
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
	router, err := proxyegress.NewRouter(proxyegress.Config{Default: proxyegress.Direct, PlaylistPolicy: proxyegress.PolicyRewrite})
	if err != nil {
		t.Fatal(err)
	}
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	sessions := session.NewManager(cat, pull.New(pull.Options{Observe: obs, Router: router}), obs, dir, cfg.FFmpeg, nil, logger, router)
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	sessions.Start(ctx)
	t.Cleanup(sessions.Shutdown)
	srv := httpserver.New(httpserver.Deps{Cfg: cfg, Auth: authSvc, Catalog: cat, Sessions: sessions, Observe: obs, Store: db, Egress: router, Log: logger})
	handler := srv.Handler()
	ts := httptest.NewServer(handler)
	t.Cleanup(ts.Close)
	return ts, login.Token, db, handler
}

func resolverRevision(t *testing.T, db *store.DB, id string) string {
	t.Helper()
	row, ok, err := db.GetResolverProfileRow(id)
	if err != nil || !ok {
		t.Fatalf("resolver %s missing: %v", id, err)
	}
	return strconv.FormatInt(row.Revision, 10)
}

func TestAdminConfigGraphGuardsKeepBackupsRestorable(t *testing.T) {
	t.Parallel()
	ts, token, db, handler := newGraphTestServerWithHandler(t)

	disableSrc := adminJSONHeaders(t, http.MethodPut, ts.URL+"/v1/admin/resolvers/res-src", token, map[string]any{
		"source_url": "https://resolver.example.com/source", "disabled": true,
	}, map[string]string{"If-Match": resolverRevision(t, db, "res-src")})
	if disableSrc.StatusCode != http.StatusBadRequest || !strings.Contains(string(disableSrc.Body), "is disabled") {
		t.Fatalf("disabling a resolver used by an enabled channel: %d %s", disableSrc.StatusCode, disableSrc.Body)
	}

	dropKeyURL := adminJSONHeaders(t, http.MethodPut, ts.URL+"/v1/admin/resolvers/res-key", token, map[string]any{
		"source_url": "https://resolver.example.com/source-only", "proxy": "proxy-edge",
	}, map[string]string{"If-Match": resolverRevision(t, db, "res-key")})
	if dropKeyURL.StatusCode != http.StatusBadRequest {
		t.Fatalf("removing key_url from the default key resolver: %d %s", dropKeyURL.StatusCode, dropKeyURL.Body)
	}

	clearDefault := adminJSON(t, http.MethodPut, ts.URL+"/v1/admin/resolvers/default", token, map[string]any{"resolver_id": ""})
	if clearDefault.StatusCode != http.StatusBadRequest || !strings.Contains(string(clearDefault.Body), "ch-dash") {
		t.Fatalf("clearing the default key resolver used by a DASH channel: %d %s", clearDefault.StatusCode, clearDefault.Body)
	}

	egress := adminJSON(t, http.MethodGet, ts.URL+"/v1/admin/egress", token, nil)
	var egressResp struct {
		Revision int64 `json:"revision"`
	}
	_ = json.Unmarshal(egress.Body, &egressResp)
	delProxy := adminJSONHeaders(t, http.MethodDelete, ts.URL+"/v1/admin/egress/proxies/proxy-edge", token, nil,
		map[string]string{"If-Match": strconv.FormatInt(egressResp.Revision, 10)})
	if delProxy.StatusCode != http.StatusBadRequest || !strings.Contains(string(delProxy.Body), "unknown proxy") {
		t.Fatalf("deleting a proxy used by a resolver: %d %s", delProxy.StatusCode, delProxy.Body)
	}

	reserved := adminJSON(t, http.MethodPost, ts.URL+"/v1/admin/resolvers", token, map[string]any{
		"id": "default", "key_url": "https://resolver.example.com/key",
	})
	if reserved.StatusCode != http.StatusBadRequest {
		t.Fatalf("reserved resolver id accepted: %d %s", reserved.StatusCode, reserved.Body)
	}

	emptyExport := adminJSON(t, http.MethodPost, ts.URL+"/v1/admin/exports/m3u", token, map[string]any{"channel_ids": []string{}})
	if emptyExport.StatusCode != http.StatusBadRequest {
		t.Fatalf("empty channel_ids export: %d %s", emptyExport.StatusCode, emptyExport.Body)
	}

	exportReq, _ := http.NewRequest(http.MethodGet, ts.URL+"/v1/admin/backup", nil)
	exportReq.Header.Set("Authorization", "Bearer "+token)
	exportRes, err := http.DefaultClient.Do(exportReq)
	if err != nil {
		t.Fatal(err)
	}
	rawBackup, _ := io.ReadAll(exportRes.Body)
	_ = exportRes.Body.Close()
	var bundle map[string]any
	if err := json.Unmarshal(rawBackup, &bundle); err != nil {
		t.Fatal(err)
	}

	revBefore := resolverRevision(t, db, "res-src")
	roundTrip := adminJSON(t, http.MethodPost, ts.URL+"/v1/admin/backup/restore", token, map[string]any{
		"bundle": bundle, "mode": "merge", "apply": true,
	})
	if roundTrip.StatusCode != http.StatusOK {
		t.Fatalf("restoring a fresh export failed: %d %s", roundTrip.StatusCode, roundTrip.Body)
	}
	if revAfter := resolverRevision(t, db, "res-src"); revAfter != revBefore {
		t.Fatalf("merge restore bumped an unchanged resolver revision: %s -> %s", revBefore, revAfter)
	}
	stored, _, _ := db.GetChannel("ch-hls")
	if stored.Headers["Cookie"] != "sid=channel-secret" {
		t.Fatalf("same-host restore lost the channel secret: %v", stored.Headers)
	}

	channels, _ := bundle["channels"].([]any)
	for _, raw := range channels {
		ch, _ := raw.(map[string]any)
		if ch["id"] == "ch-hls" {
			ch["source_url"] = "https://other-host.example.net/news.m3u8"
		}
	}
	moved := adminJSON(t, http.MethodPost, ts.URL+"/v1/admin/backup/restore", token, map[string]any{
		"bundle": bundle, "mode": "merge", "apply": true,
	})
	if moved.StatusCode != http.StatusOK {
		t.Fatalf("restore with a moved source failed: %d %s", moved.StatusCode, moved.Body)
	}
	stored, _, _ = db.GetChannel("ch-hls")
	if strings.Contains(stored.Headers["Cookie"], "channel-secret") {
		t.Fatal("channel secret was carried over to a different source host")
	}

	oversized := `{"mode":"merge","bundle":{"kiln":"configuration-backup","version":1,"channels":[],"pad":"` + strings.Repeat("a", 33<<20) + `"}}`
	req := httptest.NewRequest(http.MethodPost, "/v1/admin/backup/restore", strings.NewReader(oversized))
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)
	if rec.Code != http.StatusRequestEntityTooLarge {
		t.Fatalf("oversized restore status = %d, want 413", rec.Code)
	}
}

func channelRevision(t *testing.T, ts *httptest.Server, token, id string) string {
	t.Helper()
	res := adminJSON(t, http.MethodGet, ts.URL+"/v1/admin/channels/"+id, token, nil)
	var body struct {
		Revision int64 `json:"revision"`
	}
	if err := json.Unmarshal(res.Body, &body); err != nil || body.Revision == 0 {
		t.Fatalf("channel %s revision: %v %s", id, err, res.Body)
	}
	return strconv.FormatInt(body.Revision, 10)
}

func TestAdminChannelUpdateKeepsSecretsOnlyForTheSameHost(t *testing.T) {
	t.Parallel()
	ts, token, db := newGraphTestServer(t)
	base := map[string]any{"title": "News Channel", "ingress": "hls", "resolver": "res-src", "on_demand": true}

	moved := map[string]any{"source_url": "https://other-host.example.net/news.m3u8", "headers": map[string]string{"Cookie": ""}}
	for k, v := range base {
		moved[k] = v
	}
	res := adminJSONHeaders(t, http.MethodPut, ts.URL+"/v1/admin/channels/ch-hls", token, moved,
		map[string]string{"If-Match": channelRevision(t, ts, token, "ch-hls")})
	if res.StatusCode != http.StatusBadRequest {
		t.Fatalf("moving the source host with a blank secret: %d %s", res.StatusCode, res.Body)
	}

	kept := map[string]any{"source_url": "https://media.example.com/news.m3u8", "headers": map[string]string{"Cookie": "", "X-Tier": "a"}}
	for k, v := range base {
		kept[k] = v
	}
	res = adminJSONHeaders(t, http.MethodPut, ts.URL+"/v1/admin/channels/ch-hls", token, kept,
		map[string]string{"If-Match": channelRevision(t, ts, token, "ch-hls")})
	if res.StatusCode != http.StatusOK {
		t.Fatalf("same-host update: %d %s", res.StatusCode, res.Body)
	}
	if stored, _, _ := db.GetChannel("ch-hls"); stored.Headers["Cookie"] != "sid=channel-secret" {
		t.Fatalf("blank secret was not kept for the same host: %v", stored.Headers)
	}

	viaUpstream := map[string]any{"upstream": "media", "path": "/news.m3u8", "headers": map[string]string{"Cookie": "", "X-Tier": "a"}}
	for k, v := range base {
		viaUpstream[k] = v
	}
	res = adminJSONHeaders(t, http.MethodPut, ts.URL+"/v1/admin/channels/ch-hls", token, viaUpstream,
		map[string]string{"If-Match": channelRevision(t, ts, token, "ch-hls")})
	if res.StatusCode != http.StatusOK {
		t.Fatalf("switching to an upstream on the same host: %d %s", res.StatusCode, res.Body)
	}
	if stored, _, _ := db.GetChannel("ch-hls"); stored.Headers["Cookie"] != "sid=channel-secret" {
		t.Fatalf("secret was dropped although the effective host did not change: %v", stored.Headers)
	}

	dropped := map[string]any{"source_url": "https://media.example.com/news.m3u8", "headers": map[string]string{"X-Tier": "a"}}
	for k, v := range base {
		dropped[k] = v
	}
	res = adminJSONHeaders(t, http.MethodPut, ts.URL+"/v1/admin/channels/ch-hls", token, dropped,
		map[string]string{"If-Match": channelRevision(t, ts, token, "ch-hls")})
	if res.StatusCode != http.StatusOK {
		t.Fatalf("removing a secret header: %d %s", res.StatusCode, res.Body)
	}
	if stored, _, _ := db.GetChannel("ch-hls"); stored.Headers["Cookie"] != "" {
		t.Fatalf("removed secret header came back: %v", stored.Headers)
	}
}
