package store

import (
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/babywbx/kiln/modules/config"
)

type ChannelRunModeFilter struct {
	ChannelIDs []string
	HasIDs     bool
	Group      string
	HasGroup   bool
}

func (db *DB) SetChannelsRunMode(onDemand, autostart bool, filter ChannelRunModeFilter) (int, []string, error) {
	var wanted map[string]struct{}
	if filter.HasIDs {
		wanted = make(map[string]struct{}, len(filter.ChannelIDs))
		for _, raw := range filter.ChannelIDs {
			if id := strings.TrimSpace(raw); id != "" {
				wanted[id] = struct{}{}
			}
		}
		if len(wanted) == 0 {
			return 0, []string{}, nil
		}
	}
	targetGroup := strings.TrimSpace(filter.Group)

	db.mu.Lock()
	defer db.mu.Unlock()
	tx, err := db.sql.Begin()
	if err != nil {
		return 0, nil, err
	}
	defer func() { _ = tx.Rollback() }()

	rows, err := tx.Query(`SELECT id, group_name, on_demand, autostart FROM channels ORDER BY sort_order ASC, id ASC`)
	if err != nil {
		return 0, nil, err
	}
	matched := 0
	changed := make([]string, 0)
	for rows.Next() {
		var id, groupName string
		var curOD, curAuto int
		if err := rows.Scan(&id, &groupName, &curOD, &curAuto); err != nil {
			_ = rows.Close()
			return 0, nil, err
		}
		if filter.HasIDs {
			if _, ok := wanted[id]; !ok {
				continue
			}
		}
		if filter.HasGroup && strings.TrimSpace(groupName) != targetGroup {
			continue
		}
		matched++
		if intBool(curOD) != onDemand || intBool(curAuto) != autostart {
			changed = append(changed, id)
		}
	}
	if err := errors.Join(rows.Err(), rows.Close()); err != nil {
		return 0, nil, err
	}

	if len(changed) > 0 {
		now := time.Now().Unix()
		if !filter.HasIDs && !filter.HasGroup {
			if _, err := tx.Exec(
				`UPDATE channels SET on_demand=?, autostart=?, revision=revision+1, updated_at=? WHERE on_demand != ? OR autostart != ?`,
				boolInt(onDemand), boolInt(autostart), now, boolInt(onDemand), boolInt(autostart),
			); err != nil {
				return 0, nil, err
			}
		} else {
			stmt, err := tx.Prepare(`UPDATE channels SET on_demand=?, autostart=?, revision=revision+1, updated_at=? WHERE id=?`)
			if err != nil {
				return 0, nil, err
			}
			for _, id := range changed {
				if _, err := stmt.Exec(boolInt(onDemand), boolInt(autostart), now, id); err != nil {
					_ = stmt.Close()
					return 0, nil, err
				}
			}
			if err := stmt.Close(); err != nil {
				return 0, nil, err
			}
		}
	}

	if err := tx.Commit(); err != nil {
		return 0, nil, err
	}
	if len(changed) > 0 {
		db.channelSnap.Store(nil)
	}
	return matched, changed, nil
}

type ConfigurationBackupPlan struct {
	PublicBaseURL          string
	HasPublicBaseURL       bool
	AccessLogRetentionDays string
	HasRetentionDays       bool
	TLSEnabled             bool
	HasTLSEnabled          bool
	DefaultKeyResolver     string
	HasDefaultKeyResolver  bool

	EgressDefault         string
	PlaylistPolicy        string
	DockerProxyHost       string
	ReplaceEgressSettings bool

	Proxies    []ProxyProfileRow
	Rules      []ProxyRuleRow
	Resolvers  []config.ResolverProfile
	EPGSources []EPGSourceRow
	Channels   []config.Channel

	ExpectedFingerprint string
}

var fingerprintSettingKeys = []string{
	"runtime_settings_revision", "public_base_url", "access_log_retention_days", "tls_enabled", "default_key_resolver",
	"egress_default", "playlist_policy", "docker_proxy_host",
}

func (db *DB) ConfigurationFingerprint() (string, error) {
	db.mu.Lock()
	defer db.mu.Unlock()
	tx, err := db.sql.Begin()
	if err != nil {
		return "", err
	}
	defer func() { _ = tx.Rollback() }()
	return configurationFingerprintTx(tx)
}

func configurationFingerprintTx(tx *sql.Tx) (string, error) {
	h := sha256.New()
	for _, table := range []string{"channels", "proxy_profiles", "proxy_rules", "resolver_profiles", "epg_sources"} {
		rows, err := tx.Query(`SELECT id, revision, updated_at FROM ` + table + ` ORDER BY id`)
		if err != nil {
			return "", err
		}
		for rows.Next() {
			var id string
			var rev, updated int64
			if err := rows.Scan(&id, &rev, &updated); err != nil {
				_ = rows.Close()
				return "", err
			}
			_, _ = fmt.Fprintf(h, "%s\x00%s\x00%d\x00%d\n", table, id, rev, updated)
		}
		if err := errors.Join(rows.Err(), rows.Close()); err != nil {
			return "", err
		}
	}
	for _, key := range fingerprintSettingKeys {
		var rev, updated int64
		err := tx.QueryRow(`SELECT revision, updated_at FROM settings WHERE key=?`, key).Scan(&rev, &updated)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return "", err
		}
		_, _ = fmt.Fprintf(h, "settings\x00%s\x00%d\x00%d\n", key, rev, updated)
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

type rowState struct {
	sig     string
	rev     int64
	updated int64
}

func loadRowStatesTx(tx *sql.Tx, table string, columns []string) (map[string]rowState, error) {
	rows, err := tx.Query(`SELECT id, revision, updated_at, ` + strings.Join(columns, ", ") + ` FROM ` + table)
	if err != nil {
		return nil, err
	}
	out := make(map[string]rowState)
	values := make([]sql.NullString, len(columns))
	dest := make([]any, 0, len(columns)+3)
	var id string
	var st rowState
	dest = append(dest, &id, &st.rev, &st.updated)
	for i := range values {
		dest = append(dest, &values[i])
	}
	parts := make([]string, len(columns))
	for rows.Next() {
		if err := rows.Scan(dest...); err != nil {
			_ = rows.Close()
			return nil, err
		}
		for i, v := range values {
			parts[i] = v.String
		}
		st.sig = strings.Join(parts, "\x00")
		out[id] = st
	}
	if err := errors.Join(rows.Err(), rows.Close()); err != nil {
		return nil, err
	}
	return out, nil
}

func rowSignature(values ...any) string {
	parts := make([]string, len(values))
	for i, v := range values {
		parts[i] = fmt.Sprint(v)
	}
	return strings.Join(parts, "\x00")
}

func nextRowRevision(states map[string]rowState, id, sig string, now int64) (int64, int64) {
	if st, ok := states[id]; ok {
		if st.sig == sig {
			return st.rev, st.updated
		}
		return st.rev + 1, now
	}
	return 1, now
}

func upsertSettingTx(tx *sql.Tx, key, value string, now int64) (bool, error) {
	res, err := tx.Exec(`INSERT INTO settings(key, value, revision, updated_at) VALUES (?, ?, 1, ?)
		ON CONFLICT(key) DO UPDATE SET value=excluded.value, revision=settings.revision+1, updated_at=excluded.updated_at
		WHERE settings.value IS NOT excluded.value`,
		key, value, now)
	if err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	return n > 0, err
}

var channelSignatureColumns = []string{
	"title", "group_name", "logo_url", "epg_id", "epg_name", "epg_source", "upstream", "path", "source_url", "ingress",
	"disabled", "on_demand", "autostart", "idle_timeout_sec", "max_viewers", "user_agent", "headers_json",
	"restart_on_failure", "prefer_height", "packager", "preferred_audio_languages_json", "selection_json",
	"upgrade_insecure_redirects", "resolver_id",
}

func (db *DB) ApplyConfigurationBackup(plan ConfigurationBackupPlan) error {
	db.mu.Lock()
	defer db.mu.Unlock()
	tx, err := db.sql.Begin()
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()

	if plan.ExpectedFingerprint != "" {
		current, err := configurationFingerprintTx(tx)
		if err != nil {
			return err
		}
		if current != plan.ExpectedFingerprint {
			return ErrRevisionConflict
		}
	}

	now := time.Now().Unix()

	runtimeChanged := false
	for _, setting := range []struct {
		enabled bool
		key     string
		value   string
		runtime bool
	}{
		{plan.HasPublicBaseURL, "public_base_url", plan.PublicBaseURL, true},
		{plan.HasRetentionDays, "access_log_retention_days", plan.AccessLogRetentionDays, true},
		{plan.HasTLSEnabled, "tls_enabled", strconv.FormatBool(plan.TLSEnabled), true},
		{plan.HasDefaultKeyResolver, "default_key_resolver", plan.DefaultKeyResolver, false},
		{plan.ReplaceEgressSettings, "egress_default", plan.EgressDefault, false},
		{plan.ReplaceEgressSettings, "playlist_policy", plan.PlaylistPolicy, false},
		{plan.ReplaceEgressSettings, "docker_proxy_host", plan.DockerProxyHost, false},
	} {
		if !setting.enabled {
			continue
		}
		changed, err := upsertSettingTx(tx, setting.key, setting.value, now)
		if err != nil {
			return err
		}
		runtimeChanged = runtimeChanged || (changed && setting.runtime)
	}
	if runtimeChanged {
		if _, err := tx.Exec(`INSERT INTO settings(key, value, revision, updated_at) VALUES ('runtime_settings_revision', '1', 1, ?)
			ON CONFLICT(key) DO UPDATE SET revision=settings.revision+1, updated_at=excluded.updated_at`, now); err != nil {
			return err
		}
	}

	proxyStates, err := loadRowStatesTx(tx, "proxy_profiles", []string{"name", "url", "disabled"})
	if err != nil {
		return err
	}
	ruleStates, err := loadRowStatesTx(tx, "proxy_rules", []string{"priority", "kind", "pattern", "proxy_id", "disabled"})
	if err != nil {
		return err
	}
	if _, err := tx.Exec(`DELETE FROM proxy_rules`); err != nil {
		return err
	}
	if _, err := tx.Exec(`DELETE FROM proxy_profiles`); err != nil {
		return err
	}
	for _, p := range plan.Proxies {
		rev, updated := nextRowRevision(proxyStates, p.ID, rowSignature(p.Name, p.URL, boolInt(p.Disabled)), now)
		if _, err := tx.Exec(
			`INSERT INTO proxy_profiles(id, name, url, disabled, revision, updated_at) VALUES (?,?,?,?,?,?)`,
			p.ID, p.Name, p.URL, boolInt(p.Disabled), rev, updated,
		); err != nil {
			return err
		}
	}
	for _, r := range plan.Rules {
		rev, updated := nextRowRevision(ruleStates, r.ID, rowSignature(r.Priority, r.Kind, r.Pattern, r.ProxyID, boolInt(r.Disabled)), now)
		if _, err := tx.Exec(
			`INSERT INTO proxy_rules(id, priority, kind, pattern, proxy_id, disabled, revision, updated_at) VALUES (?,?,?,?,?,?,?,?)`,
			r.ID, r.Priority, r.Kind, r.Pattern, r.ProxyID, boolInt(r.Disabled), rev, updated,
		); err != nil {
			return err
		}
	}

	resStates, err := loadRowStatesTx(tx, "resolver_profiles", []string{"name", "source_url", "key_url", "proxy", "headers_json", "timeout_ms", "disabled"})
	if err != nil {
		return err
	}
	if _, err := tx.Exec(`DELETE FROM resolver_profiles`); err != nil {
		return err
	}
	for _, r := range plan.Resolvers {
		r = config.NormalizeResolverProfile(r)
		headers := encodeHeaders(r.Headers)
		rev, updated := nextRowRevision(resStates, r.ID, rowSignature(r.Name, r.SourceURL, r.KeyURL, r.Proxy, headers, r.TimeoutMS, boolInt(r.Disabled)), now)
		if _, err := tx.Exec(
			`INSERT INTO resolver_profiles(id, name, source_url, key_url, proxy, headers_json, timeout_ms, disabled, revision, updated_at) VALUES (?,?,?,?,?,?,?,?,?,?)`,
			r.ID, r.Name, r.SourceURL, r.KeyURL, r.Proxy, headers, r.TimeoutMS, boolInt(r.Disabled), rev, updated,
		); err != nil {
			return err
		}
	}

	epgStates, err := loadRowStatesTx(tx, "epg_sources", []string{"name", "url", "timezone", "proxy", "enabled", "deleted"})
	if err != nil {
		return err
	}
	if _, err := tx.Exec(`DELETE FROM epg_sources`); err != nil {
		return err
	}
	for _, src := range plan.EPGSources {
		proxy := strings.TrimSpace(src.Proxy)
		if proxy == "" {
			proxy = "direct"
		}
		rev, updated := nextRowRevision(epgStates, src.ID, rowSignature(src.Name, src.URL, src.Timezone, proxy, boolInt(src.Enabled), boolInt(src.Deleted)), now)
		if _, err := tx.Exec(
			`INSERT INTO epg_sources(id, name, url, timezone, proxy, enabled, deleted, revision, updated_at) VALUES (?,?,?,?,?,?,?,?,?)`,
			src.ID, src.Name, src.URL, src.Timezone, proxy, boolInt(src.Enabled), boolInt(src.Deleted), rev, updated,
		); err != nil {
			return err
		}
	}

	chStates, err := loadRowStatesTx(tx, "channels", channelSignatureColumns)
	if err != nil {
		return err
	}
	if _, err := tx.Exec(`DELETE FROM channels`); err != nil {
		return err
	}
	if len(plan.Channels) > 0 {
		stmt, err := tx.Prepare(`INSERT INTO channels(
			id, title, group_name, logo_url, epg_id, epg_name, epg_source, upstream, path, source_url, ingress, disabled, on_demand, autostart,
			idle_timeout_sec, max_viewers, user_agent, headers_json, restart_on_failure, prefer_height, packager,
			preferred_audio_languages_json, selection_json, upgrade_insecure_redirects, resolver_id, sort_order, revision, updated_at
		) VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)`)
		if err != nil {
			return err
		}
		for i, ch := range plan.Channels {
			values := []any{
				ch.Title, ch.Group, ch.LogoURL, ch.EPGID, ch.EPGName, ch.EPGSource, ch.Upstream, ch.Path, ch.SourceURL, ch.Ingress,
				boolInt(ch.Disabled), boolInt(ch.OnDemand), boolInt(ch.Autostart),
				ch.IdleTimeoutSec, ch.MaxViewers, ch.UserAgent, encodeHeaders(ch.Headers),
				boolInt(ch.RestartOnFailure), ch.PreferHeight, ch.Packager, encodeStrings(ch.PreferredAudioLanguages), encodeSelection(ch.Selection),
				boolInt(ch.UpgradeInsecureRedirects), ch.Resolver,
			}
			rev, updated := nextRowRevision(chStates, ch.ID, rowSignature(values...), now)
			args := make([]any, 0, len(values)+4)
			args = append(args, ch.ID)
			args = append(args, values...)
			args = append(args, i, rev, updated)
			if _, err := stmt.Exec(args...); err != nil {
				_ = stmt.Close()
				return err
			}
		}
		if err := stmt.Close(); err != nil {
			return err
		}
	}

	if err := tx.Commit(); err != nil {
		return err
	}
	db.channelSnap.Store(nil)
	db.settingSnap.Store(nil)
	return nil
}
