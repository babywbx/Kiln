package store_test

import (
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/babywbx/kiln/modules/config"
	"github.com/babywbx/kiln/modules/store"
)

func TestOpenRestrictsDatabasePermissions(t *testing.T) {
	t.Parallel()
	if runtime.GOOS == "windows" {
		t.Skip("Windows does not expose Unix permission bits")
	}

	for _, test := range []struct {
		name     string
		existing bool
	}{
		{name: "new database"},
		{name: "existing database", existing: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			dir := t.TempDir()
			path := filepath.Join(dir, "kiln.db")
			if test.existing {
				if err := os.WriteFile(path, nil, 0o644); err != nil {
					t.Fatal(err)
				}
				if err := os.Chmod(path, 0o644); err != nil {
					t.Fatal(err)
				}
			}

			db, err := store.Open(dir)
			if err != nil {
				t.Fatal(err)
			}
			defer db.Close()

			info, err := os.Stat(path)
			if err != nil {
				t.Fatal(err)
			}
			if got := info.Mode().Perm(); got != 0o600 {
				t.Fatalf("kiln.db permissions = %04o, want 0600", got)
			}
		})
	}
}

func TestOpenRestrictsSQLiteSidecarPermissions(t *testing.T) {
	t.Parallel()
	if runtime.GOOS == "windows" {
		t.Skip("Windows does not expose Unix permission bits")
	}

	dir := t.TempDir()
	path := filepath.Join(dir, "kiln.db")
	raw, err := sql.Open("sqlite", "file:"+path)
	if err != nil {
		t.Fatal(err)
	}
	defer raw.Close()
	if _, err := raw.Exec(`PRAGMA journal_mode=WAL`); err != nil {
		t.Fatal(err)
	}
	if _, err := raw.Exec(`CREATE TABLE setup (value INTEGER)`); err != nil {
		t.Fatal(err)
	}

	for _, suffix := range []string{"", "-wal", "-shm"} {
		if err := os.Chmod(path+suffix, 0o644); err != nil {
			t.Fatalf("prepare %s: %v", filepath.Base(path+suffix), err)
		}
	}

	db, err := store.Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()

	for _, suffix := range []string{"", "-wal", "-shm"} {
		info, err := os.Stat(path + suffix)
		if err != nil {
			t.Fatal(err)
		}
		if got := info.Mode().Perm(); got != 0o600 {
			t.Errorf("%s permissions = %04o, want 0600", filepath.Base(path+suffix), got)
		}
	}
}

func TestChannelFieldsRoundTrip(t *testing.T) {
	t.Parallel()

	db, err := store.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()

	wantSelection := config.TrackSelection{
		Video:     config.VideoSelection{Mode: "cap", Track: config.TrackSelector{Key: "trk-video", RepresentationID: "v1080-50", Height: 1080, FrameRate: "50"}},
		Audio:     config.AudioSelection{Mode: "prefer", Track: config.TrackSelector{Key: "trk-audio", RepresentationID: "a-yue", Language: "yue"}, PreferredLanguages: []string{"yue", "zh"}},
		Subtitles: config.SubtitleSelection{Mode: "off"},
	}

	cases := []struct {
		name    string
		channel config.Channel
		verify  func(t *testing.T, got config.Channel)
	}{
		{
			name: "track selection",
			channel: config.Channel{
				ID: "selection", Title: "Selection", SourceURL: "https://example.com/live.m3u8",
				Ingress: "hls", OnDemand: true, Selection: wantSelection,
			},
			verify: func(t *testing.T, got config.Channel) {
				if !reflect.DeepEqual(got.Selection, wantSelection) {
					t.Fatalf("selection = %#v, want %#v", got.Selection, wantSelection)
				}
			},
		},
		{
			name: "EPG and preferred audio languages",
			channel: config.Channel{
				ID: "news", Title: "News", Upstream: "origin", Path: "/news.m3u8", Ingress: "hls",
				EPGID: "368359", EPGName: "無綫新聞台", EPGSource: "hk-1",
				PreferredAudioLanguages: []string{"yue", "zh"},
			},
			verify: func(t *testing.T, got config.Channel) {
				if got.EPGID != "368359" || got.EPGName != "無綫新聞台" || got.EPGSource != "hk-1" {
					t.Fatalf("EPG fields = %#v", got)
				}
				if !reflect.DeepEqual(got.PreferredAudioLanguages, []string{"yue", "zh"}) {
					t.Fatalf("preferred audio languages = %v", got.PreferredAudioLanguages)
				}
			},
		},
		{
			name: "source URL and upgrade insecure redirects",
			channel: config.Channel{
				ID: "direct", Title: "Direct", SourceURL: "https://media.example/live/index.m3u8?token=abc",
				Ingress: "hls", UpgradeInsecureRedirects: true,
			},
			verify: func(t *testing.T, got config.Channel) {
				if got.SourceURL != "https://media.example/live/index.m3u8?token=abc" || !got.UpgradeInsecureRedirects {
					t.Fatalf("stored channel = %#v", got)
				}
				row, _, err := db.GetChannelRow(got.ID)
				if err != nil {
					t.Fatal(err)
				}
				got.SourceURL = "https://other.example/channel.m3u8"
				got.UpgradeInsecureRedirects = false
				if err := db.UpsertChannelIfRevision(got, row.Revision); err != nil {
					t.Fatalf("update source URL: %v", err)
				}
				updated, _, err := db.GetChannel(got.ID)
				if err != nil || updated.SourceURL != got.SourceURL || updated.UpgradeInsecureRedirects {
					t.Fatalf("updated channel = %#v, %v", updated, err)
				}
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if err := db.UpsertChannel(tc.channel); err != nil {
				t.Fatalf("upsert channel: %v", err)
			}
			got, found, err := db.GetChannel(tc.channel.ID)
			if err != nil || !found {
				t.Fatalf("found=%v err=%v", found, err)
			}
			tc.verify(t, got)
		})
	}
}

func TestOpenScrubsRetiredChannelKeys(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	path := filepath.Join(dir, "kiln.db")
	raw, err := sql.Open("sqlite", "file:"+path)
	if err != nil {
		t.Fatal(err)
	}
	_, err = raw.Exec(`
CREATE TABLE schema_version (version INTEGER NOT NULL);
INSERT INTO schema_version(version) VALUES (12);
CREATE TABLE channels (
  id TEXT PRIMARY KEY,
  keys_file TEXT NOT NULL DEFAULT '',
  keys TEXT NOT NULL DEFAULT ''
);
INSERT INTO channels(id, keys_file, keys) VALUES (
  'legacy', '/old/channel.keys',
  '00112233445566778899aabbccddeeff:ffeeddccbbaa99887766554433221100'
);
`)
	if err != nil {
		t.Fatal(err)
	}
	if err := raw.Close(); err != nil {
		t.Fatal(err)
	}

	db, err := store.Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}

	raw, err = sql.Open("sqlite", "file:"+path)
	if err != nil {
		t.Fatal(err)
	}
	defer raw.Close()
	var keysFile, keys string
	if err := raw.QueryRow(`SELECT keys_file, keys FROM channels WHERE id='legacy'`).Scan(&keysFile, &keys); err != nil {
		t.Fatal(err)
	}
	if keysFile != "" || keys != "" {
		t.Fatalf("retired channel keys were not scrubbed: keys_file=%q keys=%q", keysFile, keys)
	}
}

func TestAccessTokenExpiryRoundTrip(t *testing.T) {
	t.Parallel()
	db, err := store.Open(t.TempDir())
	if err != nil {
		t.Fatalf("open database: %v", err)
	}
	defer db.Close()

	digest := sha256.Sum256([]byte("expiring-token"))
	want := store.AccessTokenRow{
		ID: "expiring", Name: "Temporary", TokenHash: hex.EncodeToString(digest[:]), Prefix: "kiln_abc",
		ScopeJSON: `{"channels":["news"]}`, Enabled: true, CreatedAt: 100, ExpiresAt: 200,
	}
	if err := db.InsertAccessToken(want); err != nil {
		t.Fatalf("insert token: %v", err)
	}

	got, ok, err := db.GetAccessTokenByHash(want.TokenHash)
	if err != nil || !ok {
		t.Fatalf("get token: found=%v err=%v", ok, err)
	}
	if got.ExpiresAt != want.ExpiresAt {
		t.Fatalf("expires_at = %d, want %d", got.ExpiresAt, want.ExpiresAt)
	}
	byDigest, ok, err := db.GetAccessTokenByDigest(digest)
	if err != nil || !ok || byDigest.ID != want.ID {
		t.Fatalf("get token by digest: got=%#v found=%v err=%v", byDigest, ok, err)
	}
}

func TestTouchAccessTokenCoalescesRecentWrites(t *testing.T) {
	t.Parallel()

	db, err := store.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()

	now := time.Now().Unix()
	recent := store.AccessTokenRow{
		ID: "recent", Name: "Recent", TokenHash: "recent-hash", Prefix: "kiln_recent",
		ScopeJSON: "{}", Enabled: true, CreatedAt: now - 100, LastUsedAt: now - 10,
	}
	stale := store.AccessTokenRow{
		ID: "stale", Name: "Stale", TokenHash: "stale-hash", Prefix: "kiln_stale",
		ScopeJSON: "{}", Enabled: true, CreatedAt: now - 200, LastUsedAt: now - 120,
	}
	if err := db.InsertAccessToken(recent); err != nil {
		t.Fatal(err)
	}
	if err := db.InsertAccessToken(stale); err != nil {
		t.Fatal(err)
	}

	if err := db.TouchAccessToken(recent.ID); err != nil {
		t.Fatal(err)
	}
	if err := db.TouchAccessToken(stale.ID); err != nil {
		t.Fatal(err)
	}

	rows, err := db.ListAccessTokens()
	if err != nil {
		t.Fatal(err)
	}
	got := make(map[string]int64, len(rows))
	for _, row := range rows {
		got[row.ID] = row.LastUsedAt
	}
	if got[recent.ID] != recent.LastUsedAt {
		t.Fatalf("recent last_used_at = %d, want unchanged %d", got[recent.ID], recent.LastUsedAt)
	}
	if got[stale.ID] < now {
		t.Fatalf("stale last_used_at = %d, want at least %d", got[stale.ID], now)
	}
}

func TestChannelEgressBindingIsAtomicAndKeepsAdvancedRules(t *testing.T) {
	t.Parallel()
	db, err := store.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if err := db.SeedFromConfig(config.File{Egress: config.Egress{Default: "direct", PlaylistPolicy: "rewrite"}}); err != nil {
		t.Fatal(err)
	}
	if err := db.UpsertProxyProfile(store.ProxyProfileRow{ID: "existing", Name: "Existing", URL: "http://127.0.0.1:8080"}); err != nil {
		t.Fatal(err)
	}
	if err := db.UpsertProxyRule(store.ProxyRuleRow{ID: "advanced", Priority: 50, Kind: "channel_id", Pattern: "demo", ProxyID: "direct"}); err != nil {
		t.Fatal(err)
	}
	channel := config.Channel{ID: "demo", Title: "Demo", SourceURL: "https://example.com/live.m3u8", Ingress: "hls", OnDemand: true}
	if err := db.UpsertChannelWithEgress(channel, 0, store.ChannelEgressBinding{Mode: "profile", ProfileID: "existing"}); err != nil {
		t.Fatal(err)
	}
	rules, err := db.ListProxyRules()
	if err != nil {
		t.Fatal(err)
	}
	if !hasRule(rules, store.ManagedChannelRuleID("demo"), "existing") || !hasRule(rules, "advanced", "direct") {
		t.Fatalf("rules = %#v", rules)
	}
	row, found, err := db.GetChannelRow("demo")
	if err != nil || !found {
		t.Fatalf("channel found=%v err=%v", found, err)
	}
	channel.Title = "Should roll back"
	duplicate := store.ProxyProfileRow{ID: "existing", URL: "http://127.0.0.1:9999"}
	if err := db.UpsertChannelWithEgress(channel, row.Revision, store.ChannelEgressBinding{Mode: "profile", NewProfile: &duplicate}); err == nil {
		t.Fatal("duplicate quick profile unexpectedly succeeded")
	}
	rolledBack, _, err := db.GetChannelRow("demo")
	if err != nil || rolledBack.Channel.Title != "Demo" {
		t.Fatalf("partial channel update = %#v, err=%v", rolledBack, err)
	}
	if err := db.UpsertChannelWithEgress(rolledBack.Channel, rolledBack.Revision, store.ChannelEgressBinding{Mode: "auto"}); err != nil {
		t.Fatal(err)
	}
	rules, _ = db.ListProxyRules()
	if hasRule(rules, store.ManagedChannelRuleID("demo"), "existing") || !hasRule(rules, "advanced", "direct") {
		t.Fatalf("automatic mode changed advanced rules: %#v", rules)
	}
}

func hasRule(rules []store.ProxyRuleRow, id, proxyID string) bool {
	for _, rule := range rules {
		if rule.ID == id && rule.ProxyID == proxyID {
			return true
		}
	}
	return false
}

func TestAdminAPITokenLifecycleAndAudit(t *testing.T) {
	t.Parallel()
	db, err := store.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	row := store.AdminAPITokenRow{
		ID: "admin-token", Name: "Automation", TokenHash: "hash", Prefix: "kiln_v1_12345678",
		ScopeJSON: `["read","refresh"]`, Enabled: true, CreatedAt: 100, Revision: 1,
	}
	if err := db.InsertAdminAPIToken(row); err != nil {
		t.Fatal(err)
	}
	got, found, err := db.GetAdminAPITokenByHash("hash")
	if err != nil || !found || got.TokenHash != "hash" {
		t.Fatalf("token = %#v, found=%v err=%v", got, found, err)
	}
	if err := db.InsertAdminAPITokenLog(store.AdminAPITokenLogRow{
		TokenID: row.ID, TokenPrefix: row.Prefix, Method: "GET", Path: "/v1/admin/channels",
		Scope: "read", Decision: "allow", Status: 200,
	}); err != nil {
		t.Fatal(err)
	}
	logs, err := db.ListAdminAPITokenLogs(10)
	if err != nil || len(logs) != 1 || logs[0].Decision != "allow" {
		t.Fatalf("logs = %#v, err=%v", logs, err)
	}
	rotatedDigest := sha256.Sum256([]byte("rotated-admin-token"))
	rotatedHash := hex.EncodeToString(rotatedDigest[:])
	if err := db.RotateAdminAPIToken(row.ID, rotatedHash, "kiln_v1_new", 1); err != nil {
		t.Fatal(err)
	}
	if _, found, _ := db.GetAdminAPITokenByHash("hash"); found {
		t.Fatal("old token hash survived rotation")
	}
	rotated, found, _ := db.GetAdminAPITokenByDigest(rotatedDigest)
	if !found || rotated.Revision != 2 {
		t.Fatalf("rotated = %#v", rotated)
	}
	if err := db.TouchAdminAPIToken(row.ID); err != nil {
		t.Fatal(err)
	}
	touched, found, _ := db.GetAdminAPITokenByID(row.ID)
	if !found || touched.LastUsedAt == 0 {
		t.Fatalf("touched admin token = %#v", touched)
	}
}

func TestAuthOverridesPreserveConfigAuthorization(t *testing.T) {
	t.Parallel()
	db, err := store.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	configured := []config.User{{Username: "admin", PasswordHash: "old-hash", Role: "admin", ChannelIDs: []string{"one"}}}
	users, err := db.ApplyAuthOverrides(configured)
	if err != nil {
		t.Fatal(err)
	}
	if len(users) != 1 || users[0].Revision != 1 || users[0].ConfigName != "admin" {
		t.Fatalf("initial users = %+v", users)
	}
	updated := users[0]
	updated.Username = "kiln-admin"
	updated.PasswordHash = "new-hash"
	if err := db.ReplaceAuthUser("admin", updated, 1); err != nil {
		t.Fatal(err)
	}

	reconfigured := []config.User{
		{Username: "admin", PasswordHash: "config-hash", Role: "viewer", ChannelIDs: []string{"two"}},
		{Username: "operator", PasswordHash: "operator-hash", Role: "viewer"},
	}
	users, err = db.ApplyAuthOverrides(reconfigured)
	if err != nil {
		t.Fatal(err)
	}
	if len(users) != 2 {
		t.Fatalf("users = %+v", users)
	}
	if users[0].Username != "kiln-admin" || users[0].PasswordHash != "new-hash" || users[0].Role != "viewer" ||
		len(users[0].ChannelIDs) != 1 || users[0].ChannelIDs[0] != "two" || users[0].Revision != 2 {
		t.Fatalf("overridden user = %+v", users[0])
	}
	if users[1].Username != "operator" || users[1].Revision != 1 {
		t.Fatalf("new config user = %+v", users[1])
	}
}

func TestChannelRevisionRejectsStaleUpdate(t *testing.T) {
	t.Parallel()
	db, err := store.Open(t.TempDir())
	if err != nil {
		t.Fatalf("open database: %v", err)
	}
	defer db.Close()

	channel := config.Channel{ID: "news", Title: "News", Upstream: "origin", Path: "/news.m3u8", Ingress: "hls"}
	if err := db.UpsertChannel(channel); err != nil {
		t.Fatalf("create channel: %v", err)
	}
	created, ok, err := db.GetChannelRow(channel.ID)
	if err != nil || !ok {
		t.Fatalf("get created channel: found=%v err=%v", ok, err)
	}
	if created.Revision != 1 || created.UpdatedAt == 0 {
		t.Fatalf("created metadata = revision %d, updated_at %d", created.Revision, created.UpdatedAt)
	}

	channel.Title = "Updated"
	if err := db.UpsertChannelIfRevision(channel, created.Revision); err != nil {
		t.Fatalf("update current revision: %v", err)
	}
	updated, _, err := db.GetChannelRow(channel.ID)
	if err != nil {
		t.Fatalf("get updated channel: %v", err)
	}
	if updated.Revision != 2 || updated.Channel.Title != "Updated" {
		t.Fatalf("updated row = %#v", updated)
	}

	channel.Title = "Stale"
	if err := db.UpsertChannelIfRevision(channel, created.Revision); !errors.Is(err, store.ErrRevisionConflict) {
		t.Fatalf("stale update error = %v, want ErrRevisionConflict", err)
	}
	unchanged, _, err := db.GetChannelRow(channel.ID)
	if err != nil || unchanged.Channel.Title != "Updated" || unchanged.Revision != 2 {
		t.Fatalf("row after stale update = %#v, %v", unchanged, err)
	}
	if err := db.DeleteChannelIfRevision(channel.ID, created.Revision); !errors.Is(err, store.ErrRevisionConflict) {
		t.Fatalf("stale delete error = %v, want ErrRevisionConflict", err)
	}
	if err := db.DeleteChannelIfRevision(channel.ID, unchanged.Revision); err != nil {
		t.Fatalf("delete current revision: %v", err)
	}
	if _, ok, err := db.GetChannelRow(channel.ID); err != nil || ok {
		t.Fatalf("channel after delete: found=%v err=%v", ok, err)
	}
}

func TestSetAllChannelsDisabledReturnsChangedIDs(t *testing.T) {
	t.Parallel()
	db, err := store.Open(t.TempDir())
	if err != nil {
		t.Fatalf("open database: %v", err)
	}
	defer db.Close()
	for _, channel := range []config.Channel{
		{ID: "one", Upstream: "origin", Path: "/one", Ingress: "hls"},
		{ID: "two", Upstream: "origin", Path: "/two", Ingress: "hls", Disabled: true},
	} {
		if err := db.UpsertChannel(channel); err != nil {
			t.Fatalf("upsert %s: %v", channel.ID, err)
		}
	}
	changed, err := db.SetAllChannelsDisabled(true)
	if err != nil {
		t.Fatal(err)
	}
	if len(changed) != 1 || changed[0] != "one" {
		t.Fatalf("disabled changed IDs = %v", changed)
	}
	rows, err := db.ListChannelRows(true)
	if err != nil || !rows[0].Channel.Disabled || !rows[1].Channel.Disabled || rows[0].Revision != 2 || rows[1].Revision != 1 {
		t.Fatalf("rows after disable = %#v, %v", rows, err)
	}
	changed, err = db.SetAllChannelsDisabled(false)
	if err != nil || len(changed) != 2 {
		t.Fatalf("enable changed IDs = %v, %v", changed, err)
	}
}

func TestEPGSourceRevisionRoundTrip(t *testing.T) {
	t.Parallel()
	db, err := store.Open(t.TempDir())
	if err != nil {
		t.Fatalf("open database: %v", err)
	}
	defer db.Close()

	want := store.EPGSourceRow{
		ID: "custom", Name: "Custom", URL: "https://epg.example/guide.xml.gz",
		Timezone: "Asia/Shanghai", Proxy: "auto", Enabled: true,
	}
	if err := db.UpsertEPGSource(want); err != nil {
		t.Fatalf("upsert EPG source: %v", err)
	}
	rows, err := db.ListEPGSources()
	if err != nil || len(rows) != 1 {
		t.Fatalf("list EPG sources = %#v, %v", rows, err)
	}
	if rows[0].URL != want.URL || rows[0].Revision != 1 {
		t.Fatalf("EPG source = %#v, want %#v", rows[0], want)
	}
	want.Enabled = false
	if err := db.UpsertEPGSourceIfRevision(want, rows[0].Revision); err != nil {
		t.Fatalf("update EPG source: %v", err)
	}
	if err := db.UpsertEPGSourceIfRevision(want, rows[0].Revision); !errors.Is(err, store.ErrRevisionConflict) {
		t.Fatalf("stale EPG source update error = %v", err)
	}
}

func TestEPGSourceCanPersistADeletionBeforeItHasAnOverride(t *testing.T) {
	t.Parallel()
	directory := t.TempDir()
	db, err := store.Open(directory)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })

	if err := db.HideEPGSourceIfRevision("hk-1", 0); err != nil {
		t.Fatalf("hide pristine preset: %v", err)
	}
	rows, err := db.ListEPGSources()
	if err != nil || len(rows) != 1 {
		t.Fatalf("hidden rows = %#v, %v", rows, err)
	}
	if !rows[0].Deleted || rows[0].Enabled || rows[0].Revision != 1 {
		t.Fatalf("hidden preset = %+v", rows[0])
	}
	if err := db.HideEPGSourceIfRevision("hk-1", 0); !errors.Is(err, store.ErrRevisionConflict) {
		t.Fatalf("concurrent pristine delete error = %v", err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	db, err = store.Open(directory)
	if err != nil {
		t.Fatal(err)
	}
	rows, err = db.ListEPGSources()
	if err != nil || len(rows) != 1 || !rows[0].Deleted {
		t.Fatalf("hidden preset after restart = %#v, %v", rows, err)
	}
}

func TestAccessLogsCanBeDeletedByAgeAndCleared(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	db, err := store.Open(dir)
	if err != nil {
		t.Fatalf("open database: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })

	for _, createdAt := range []int64{100, 200, 300} {
		if err := db.InsertAccessLog(store.AccessLogRow{Path: "/redacted", CreatedAt: createdAt}); err != nil {
			t.Fatalf("insert log at %d: %v", createdAt, err)
		}
	}
	deleted, err := db.DeleteAccessLogsBefore(250)
	if err != nil || deleted != 2 {
		t.Fatalf("delete old logs = %d, %v; want 2", deleted, err)
	}
	logs, err := db.ListAccessLogs(10, "")
	if err != nil || len(logs) != 1 || logs[0].CreatedAt != 300 {
		t.Fatalf("logs after age cleanup = %#v, %v", logs, err)
	}
	deleted, err = db.ClearAccessLogs()
	if err != nil || deleted != 1 {
		t.Fatalf("clear logs = %d, %v; want 1", deleted, err)
	}
	logs, err = db.ListAccessLogs(10, "")
	if err != nil || len(logs) != 0 {
		t.Fatalf("logs after clear = %#v, %v", logs, err)
	}

	if err := db.InsertAccessLog(store.AccessLogRow{Path: "/persisted-on-close", CreatedAt: 400}); err != nil {
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	db, err = store.Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	logs, err = db.ListAccessLogs(10, "")
	if err != nil || len(logs) != 1 || logs[0].Path != "/persisted-on-close" {
		t.Fatalf("logs after close flush = %#v, %v", logs, err)
	}
}

func TestEditableResourcesRejectStaleRevisions(t *testing.T) {
	t.Parallel()
	db, err := store.Open(t.TempDir())
	if err != nil {
		t.Fatalf("open database: %v", err)
	}
	defer db.Close()

	profile := store.ProxyProfileRow{ID: "proxy", Name: "First", URL: "http://127.0.0.1:8080"}
	if err := db.UpsertProxyProfile(profile); err != nil {
		t.Fatalf("create profile: %v", err)
	}
	profiles, err := db.ListProxyProfiles()
	if err != nil || len(profiles) != 1 {
		t.Fatalf("list profiles = %#v, %v", profiles, err)
	}
	profile.Name = "Second"
	if err := db.UpsertProxyProfileIfRevision(profile, profiles[0].Revision); err != nil {
		t.Fatalf("update current profile: %v", err)
	}
	profile.Name = "Stale"
	if err := db.UpsertProxyProfileIfRevision(profile, profiles[0].Revision); !errors.Is(err, store.ErrRevisionConflict) {
		t.Fatalf("stale profile update error = %v", err)
	}

	rule := store.ProxyRuleRow{ID: "rule", Priority: 10, Kind: "host_suffix", Pattern: "example.com", ProxyID: "proxy"}
	if err := db.UpsertProxyRule(rule); err != nil {
		t.Fatalf("create rule: %v", err)
	}
	rules, err := db.ListProxyRules()
	if err != nil || len(rules) != 1 {
		t.Fatalf("list rules = %#v, %v", rules, err)
	}
	rule.Pattern = "new.example.com"
	if err := db.UpsertProxyRuleIfRevision(rule, rules[0].Revision); err != nil {
		t.Fatalf("update current rule: %v", err)
	}
	rule.Pattern = "stale.example.com"
	if err := db.UpsertProxyRuleIfRevision(rule, rules[0].Revision); !errors.Is(err, store.ErrRevisionConflict) {
		t.Fatalf("stale rule update error = %v", err)
	}

	if err := db.SetSetting("public_base_url", "https://first.example"); err != nil {
		t.Fatalf("create setting: %v", err)
	}
	setting, ok, err := db.GetSettingRow("public_base_url")
	if err != nil || !ok || setting.Revision != 1 || setting.UpdatedAt == 0 {
		t.Fatalf("created setting = %#v, found=%v err=%v", setting, ok, err)
	}
	if err := db.SetSettingIfRevision("public_base_url", "https://second.example", setting.Revision); err != nil {
		t.Fatalf("update current setting: %v", err)
	}
	if err := db.SetSettingIfRevision("public_base_url", "https://stale.example", setting.Revision); !errors.Is(err, store.ErrRevisionConflict) {
		t.Fatalf("stale setting update error = %v", err)
	}

	token := store.AccessTokenRow{ID: "token", Name: "Token", TokenHash: "hash", Prefix: "kiln_123", ScopeJSON: "{}", Enabled: true, CreatedAt: 100}
	if err := db.InsertAccessToken(token); err != nil {
		t.Fatalf("create token: %v", err)
	}
	createdToken, ok, err := db.GetAccessTokenByHash(token.TokenHash)
	if err != nil || !ok || createdToken.Revision != 1 {
		t.Fatalf("created token = %#v, found=%v err=%v", createdToken, ok, err)
	}
	if err := db.RevokeAccessTokenIfRevision(token.ID, createdToken.Revision); err != nil {
		t.Fatalf("revoke current token: %v", err)
	}
	revokedToken, ok, err := db.GetAccessTokenByHash(token.TokenHash)
	if err != nil || !ok || revokedToken.Enabled || revokedToken.RevokedAt == 0 || revokedToken.Revision != 2 {
		t.Fatalf("revoked token = %#v, found=%v err=%v", revokedToken, ok, err)
	}
	if err := db.RevokeAccessTokenIfRevision(token.ID, createdToken.Revision); !errors.Is(err, store.ErrRevisionConflict) {
		t.Fatalf("stale token revoke error = %v", err)
	}
}

func TestConfigurationReplacementsAreAtomicAndRevisionChecked(t *testing.T) {
	t.Parallel()
	db, err := store.Open(t.TempDir())
	if err != nil {
		t.Fatalf("open database: %v", err)
	}
	defer db.Close()
	if err := db.SeedFromConfig(config.File{Egress: config.Egress{Default: "direct", PlaylistPolicy: "rewrite"}}); err != nil {
		t.Fatalf("seed egress: %v", err)
	}

	egressRevision, ok, err := db.GetSettingRow("egress_default")
	if err != nil || !ok {
		t.Fatalf("get egress revision: found=%v err=%v", ok, err)
	}
	duplicateProfiles := []store.ProxyProfileRow{
		{ID: "same", URL: "http://127.0.0.1:8080"},
		{ID: "same", URL: "http://127.0.0.1:8081"},
	}
	if err := db.ReplaceEgressConfiguration("same", "rewrite", "host.docker.internal", duplicateProfiles, nil, egressRevision.Revision); err == nil {
		t.Fatal("duplicate profile replacement unexpectedly succeeded")
	}
	defaultValue, _, err := db.GetSetting("egress_default")
	if err != nil || defaultValue != "direct" {
		t.Fatalf("failed replacement partially changed default: %q, %v", defaultValue, err)
	}
	profiles, err := db.ListProxyProfiles()
	if err != nil || len(profiles) != 0 {
		t.Fatalf("failed replacement partially changed profiles: %#v, %v", profiles, err)
	}

	profiles = []store.ProxyProfileRow{{ID: "proxy", URL: "http://127.0.0.1:8080"}}
	if err := db.ReplaceEgressConfiguration("proxy", "auto", "host.docker.internal", profiles, nil, egressRevision.Revision); err != nil {
		t.Fatalf("replace egress: %v", err)
	}
	if err := db.ReplaceEgressConfiguration("direct", "rewrite", "host.docker.internal", nil, nil, egressRevision.Revision); !errors.Is(err, store.ErrRevisionConflict) {
		t.Fatalf("stale egress replacement error = %v", err)
	}

	runtimeRevision, ok, err := db.GetSettingRow("runtime_settings_revision")
	if err != nil || !ok {
		t.Fatalf("get runtime revision: found=%v err=%v", ok, err)
	}
	if err := db.ReplaceRuntimeSettings("https://kiln.example", "30", true, runtimeRevision.Revision); err != nil {
		t.Fatalf("replace runtime settings: %v", err)
	}
	if err := db.ReplaceRuntimeSettings("https://stale.example", "10", false, runtimeRevision.Revision); !errors.Is(err, store.ErrRevisionConflict) {
		t.Fatalf("stale runtime replacement error = %v", err)
	}
	publicBase, _, err := db.GetSetting("public_base_url")
	if err != nil || publicBase != "https://kiln.example" {
		t.Fatalf("stale runtime replacement changed public base: %q, %v", publicBase, err)
	}
	tlsEnabled, _, err := db.GetSetting("tls_enabled")
	if err != nil || tlsEnabled != "true" {
		t.Fatalf("stored tls setting = %q, %v", tlsEnabled, err)
	}
}

func TestSeedAppliesConfigFileChangesOnEveryStart(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	db, err := store.Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()

	first := config.File{
		Egress:  config.Egress{Default: "direct", PlaylistPolicy: "rewrite"},
		Proxies: []config.ProxyProfile{{ID: "hk", Name: "HK", URL: "http://proxy:1080"}},
	}
	if err := db.SeedFromConfig(first); err != nil {
		t.Fatal(err)
	}

	second := config.File{
		Egress: config.Egress{
			Default:        "hk",
			PlaylistPolicy: "rewrite",
			Rules:          []config.EgressRule{{ID: "lan", Priority: 5, Kind: "host_exact", Pattern: "pixman", Proxy: "direct"}},
		},
		Proxies: []config.ProxyProfile{{ID: "hk", Name: "HK Egress", URL: "http://proxy:1080"}},
	}
	if err := db.SeedFromConfig(second); err != nil {
		t.Fatal(err)
	}

	value, _, err := db.GetSetting("egress_default")
	if err != nil {
		t.Fatal(err)
	}
	if value != "hk" {
		t.Fatalf("egress_default = %q, want hk; editing the config file must not be silently ignored", value)
	}
	profiles, err := db.ListProxyProfiles()
	if err != nil || len(profiles) != 1 {
		t.Fatalf("profiles = %#v, err = %v", profiles, err)
	}
	if profiles[0].Name != "HK Egress" {
		t.Fatalf("proxy name = %q, want HK Egress", profiles[0].Name)
	}
	rules, err := db.ListProxyRules()
	if err != nil || len(rules) != 1 || rules[0].ID != "lan" {
		t.Fatalf("rules = %#v, err = %v", rules, err)
	}
}

func TestSeedLeavesConsoleOnlySettingsAlone(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	db, err := store.Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()

	declared := config.File{Egress: config.Egress{Default: "direct", PlaylistPolicy: "rewrite"}}
	if err := db.SeedFromConfig(declared); err != nil {
		t.Fatal(err)
	}
	if err := db.UpsertProxyProfile(store.ProxyProfileRow{ID: "console", Name: "Console", URL: "http://added:1080"}); err != nil {
		t.Fatal(err)
	}
	row, _, err := db.GetSettingRow("docker_proxy_host")
	if err != nil {
		t.Fatal(err)
	}
	if err := db.SeedFromConfig(declared); err != nil {
		t.Fatal(err)
	}

	profiles, err := db.ListProxyProfiles()
	if err != nil || len(profiles) != 1 || profiles[0].ID != "console" {
		t.Fatalf("a proxy the console created must survive a restart: %#v, %v", profiles, err)
	}
	after, _, err := db.GetSettingRow("docker_proxy_host")
	if err != nil {
		t.Fatal(err)
	}
	if after.Revision != row.Revision {
		t.Fatalf("undeclared setting revision moved %d -> %d; a no-op start must not invalidate open consoles", row.Revision, after.Revision)
	}
}

func TestSeedKeepsProxyCredentialsTheConfigFileOmits(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	db, err := store.Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()

	declared := config.File{
		Egress:  config.Egress{Default: "direct", PlaylistPolicy: "rewrite"},
		Proxies: []config.ProxyProfile{{ID: "hk", Name: "HK", URL: "http://proxy:1080"}},
	}
	if err := db.SeedFromConfig(declared); err != nil {
		t.Fatal(err)
	}
	if err := db.UpsertProxyProfile(store.ProxyProfileRow{ID: "hk", Name: "HK", URL: "http://user:pass@proxy:1080"}); err != nil {
		t.Fatal(err)
	}
	if err := db.SeedFromConfig(declared); err != nil {
		t.Fatal(err)
	}

	profiles, err := db.ListProxyProfiles()
	if err != nil || len(profiles) != 1 {
		t.Fatalf("profiles = %#v, err = %v", profiles, err)
	}
	if !strings.Contains(profiles[0].URL, "user:pass@") {
		t.Fatalf("proxy url = %q; a restart must not silently drop credentials the config file never carried", profiles[0].URL)
	}
}

func TestSeedRewritesProxyCredentialsTheConfigFileDeclares(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	db, err := store.Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()

	if err := db.SeedFromConfig(config.File{
		Egress:  config.Egress{Default: "direct", PlaylistPolicy: "rewrite"},
		Proxies: []config.ProxyProfile{{ID: "hk", Name: "HK", URL: "http://old:secret@proxy:1080"}},
	}); err != nil {
		t.Fatal(err)
	}
	if err := db.SeedFromConfig(config.File{
		Egress:  config.Egress{Default: "direct", PlaylistPolicy: "rewrite"},
		Proxies: []config.ProxyProfile{{ID: "hk", Name: "HK", URL: "http://new:rotated@proxy:1080"}},
	}); err != nil {
		t.Fatal(err)
	}

	profiles, err := db.ListProxyProfiles()
	if err != nil || len(profiles) != 1 {
		t.Fatalf("profiles = %#v, err = %v", profiles, err)
	}
	if !strings.Contains(profiles[0].URL, "new:rotated@") {
		t.Fatalf("proxy url = %q; rotating a credential in the config file must take effect", profiles[0].URL)
	}
}

func TestOpenWithLowMemoryAndBoundedUnauthAuditQueue(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	db, err := store.OpenWithOptions(dir, store.OpenOptions{LowMemory: true})
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()

	for idx := range 4000 {
		if err := db.InsertAccessLog(store.AccessLogRow{
			TokenPrefix: "probe",
			Path:        "/p/<redacted>/playlist.m3u",
			Status:      401,
			CreatedAt:   int64(1700000000 + idx),
		}); err != nil {
			t.Fatal(err)
		}
	}
	if err := db.InsertAccessLog(store.AccessLogRow{
		TokenID:     "tok-valid",
		TokenPrefix: "kiln_ok",
		Path:        "/p/<redacted>/playlist.m3u",
		Status:      200,
		CreatedAt:   1700005000,
	}); err != nil {
		t.Fatal(err)
	}

	validLogs, err := db.ListAccessLogs(10, "tok-valid")
	if err != nil {
		t.Fatal(err)
	}
	if len(validLogs) != 1 || validLogs[0].TokenID != "tok-valid" {
		t.Fatalf("validLogs = %#v, want authenticated log preserved during 401 flood", validLogs)
	}
}
