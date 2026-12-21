package store

import (
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/babywbx/kiln/modules/config"
	_ "modernc.org/sqlite"
)

type DB struct {
	sql             *sql.DB
	mu              sync.Mutex
	channelSnap     atomic.Pointer[channelSnapshot]
	settingSnap     atomic.Pointer[settingSnapshot]
	accessTokenSnap atomic.Pointer[accessTokenSnapshot]
	adminTokenSnap  atomic.Pointer[adminTokenSnapshot]

	logMu          sync.Mutex
	accessLogQueue []AccessLogRow
	accessLogSpare []AccessLogRow
	adminLogQueue  []AdminAPITokenLogRow
	adminLogSpare  []AdminAPITokenLogRow
	logSignal      chan struct{}
	logBatchReady  chan struct{}
	logStop        chan struct{}
	logDone        chan struct{}
	logStarted     bool
	logClosed      bool
}

var (
	ErrRevisionConflict = errors.New("store revision conflict")
	ErrUsernameConflict = errors.New("store username conflict")
)

const currentSchemaVersion = 15

const accessTokenTouchInterval = time.Minute

type OpenOptions struct {
	LowMemory bool
}

func Open(dataDir string) (*DB, error) {
	return OpenWithOptions(dataDir, OpenOptions{})
}

func OpenWithOptions(dataDir string, opts OpenOptions) (*DB, error) {
	if err := os.MkdirAll(dataDir, 0o750); err != nil {
		return nil, err
	}
	path := filepath.Join(dataDir, "kiln.db")
	file, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, err
	}
	if err := file.Chmod(0o600); err != nil {
		_ = file.Close()
		return nil, err
	}
	if err := file.Close(); err != nil {
		return nil, err
	}
	if err := restrictSQLiteSidecarPermissions(path); err != nil {
		return nil, err
	}
	pragmas := "?_pragma=busy_timeout(5000)&_pragma=journal_mode(WAL)&_pragma=foreign_keys(ON)&_pragma=synchronous(NORMAL)&_pragma=temp_store(MEMORY)&_pragma=cache_size(-4000)&_pragma=wal_autocheckpoint(1000)"
	if opts.LowMemory {
		pragmas = "?_pragma=busy_timeout(5000)&_pragma=journal_mode(WAL)&_pragma=foreign_keys(ON)&_pragma=synchronous(NORMAL)&_pragma=temp_store(FILE)&_pragma=cache_size(-512)&_pragma=wal_autocheckpoint(256)"
	}
	dsn := "file:" + path + pragmas
	sqlDB, err := sql.Open("sqlite", dsn)
	if err != nil {
		return nil, err
	}
	sqlDB.SetMaxOpenConns(1)
	db := &DB{sql: sqlDB}
	if err := db.migrate(); err != nil {
		_ = sqlDB.Close()
		return nil, err
	}
	if err := restrictSQLiteSidecarPermissions(path); err != nil {
		_ = sqlDB.Close()
		return nil, err
	}
	return db, nil
}

func restrictSQLiteSidecarPermissions(path string) error {
	for _, suffix := range []string{"-wal", "-shm"} {
		if err := os.Chmod(path+suffix, 0o600); err != nil && !os.IsNotExist(err) {
			return err
		}
	}
	return nil
}

func (db *DB) Close() error {
	if db == nil || db.sql == nil {
		return nil
	}
	db.logMu.Lock()
	started := db.logStarted
	stop := db.logStop
	done := db.logDone
	wasClosed := db.logClosed
	db.logClosed = true
	db.logMu.Unlock()

	if started && !wasClosed {
		close(stop)
		<-done
	}

	db.mu.Lock()
	defer db.mu.Unlock()
	flushErr := db.flushLogsLocked()
	db.channelSnap.Store(nil)
	db.settingSnap.Store(nil)
	db.accessTokenSnap.Store(nil)
	db.adminTokenSnap.Store(nil)
	return errors.Join(flushErr, db.sql.Close())
}

func (db *DB) migrate() error {
	tx, err := db.sql.Begin()
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	if _, err := tx.Exec(`CREATE TABLE IF NOT EXISTS schema_version (version INTEGER NOT NULL)`); err != nil {
		return err
	}
	var version int
	if err := tx.QueryRow(`SELECT COALESCE(MAX(version), 0) FROM schema_version`).Scan(&version); err != nil {
		return err
	}
	if version > currentSchemaVersion {
		return fmt.Errorf("database schema version %d is newer than supported version %d", version, currentSchemaVersion)
	}
	if version == 0 {
		if _, err := tx.Exec(schemaCurrent); err != nil {
			return fmt.Errorf("initialize database schema version %d: %w", currentSchemaVersion, err)
		}
		if _, err := tx.Exec(`INSERT INTO schema_version(version) VALUES (?)`, currentSchemaVersion); err != nil {
			return err
		}
		return tx.Commit()
	}
	for version < currentSchemaVersion {
		next := version + 1
		if err := applyMigration(tx, next); err != nil {
			return fmt.Errorf("migrate database to version %d: %w", next, err)
		}
		if _, err := tx.Exec(`DELETE FROM schema_version`); err != nil {
			return err
		}
		if _, err := tx.Exec(`INSERT INTO schema_version(version) VALUES (?)`, next); err != nil {
			return err
		}
		version = next
	}
	return tx.Commit()
}

func applyMigration(tx *sql.Tx, version int) error {
	switch version {
	case 1:
		_, err := tx.Exec(schemaV1)
		return err
	case 2:
		_, err := tx.Exec(schemaV2)
		return err
	case 3:
		_, err := tx.Exec(schemaV3)
		return err
	case 4:
		_, err := tx.Exec(schemaV4)
		return err
	case 5:
		_, err := tx.Exec(schemaV5)
		return err
	case 6:
		_, err := tx.Exec(schemaV6)
		return err
	case 7:
		_, err := tx.Exec(schemaV7)
		return err
	case 8:
		_, err := tx.Exec(schemaV8)
		return err
	case 9:
		_, err := tx.Exec(schemaV9)
		return err
	case 10:
		_, err := tx.Exec(schemaV10)
		return err
	case 11:
		_, err := tx.Exec(schemaV11)
		return err
	case 12:
		_, err := tx.Exec(schemaV12)
		return err
	case 13:
		_, err := tx.Exec(schemaV13)
		return err
	case 14:
		_, err := tx.Exec(schemaV14)
		return err
	case 15:
		_, err := tx.Exec(schemaV15)
		return err
	default:
		return fmt.Errorf("unknown schema version %d", version)
	}
}

const schemaV1 = `
CREATE TABLE channels (
  id TEXT PRIMARY KEY,
  title TEXT NOT NULL DEFAULT '',
  group_name TEXT NOT NULL DEFAULT '',
  logo_url TEXT NOT NULL DEFAULT '',
  upstream TEXT NOT NULL,
  path TEXT NOT NULL,
  ingress TEXT NOT NULL,
  disabled INTEGER NOT NULL DEFAULT 0,
  on_demand INTEGER NOT NULL DEFAULT 1,
  autostart INTEGER NOT NULL DEFAULT 0,
  idle_timeout_sec INTEGER NOT NULL DEFAULT 90,
  max_viewers INTEGER NOT NULL DEFAULT 0,
  keys_file TEXT NOT NULL DEFAULT '',
  user_agent TEXT NOT NULL DEFAULT '',
  headers_json TEXT NOT NULL DEFAULT '{}',
  restart_on_failure INTEGER NOT NULL DEFAULT 0,
  prefer_height INTEGER NOT NULL DEFAULT 0,
  sort_order INTEGER NOT NULL DEFAULT 0,
  updated_at INTEGER NOT NULL
);
CREATE TABLE access_tokens (
  id TEXT PRIMARY KEY,
  name TEXT NOT NULL,
  token_hash TEXT NOT NULL UNIQUE,
  token_prefix TEXT NOT NULL,
  scope_json TEXT NOT NULL,
  enabled INTEGER NOT NULL DEFAULT 1,
  note TEXT NOT NULL DEFAULT '',
  created_at INTEGER NOT NULL,
  last_used_at INTEGER NOT NULL DEFAULT 0,
  revoked_at INTEGER NOT NULL DEFAULT 0
);
CREATE INDEX idx_access_tokens_hash ON access_tokens(token_hash);
CREATE TABLE settings (
  key TEXT PRIMARY KEY,
  value TEXT NOT NULL
);
CREATE TABLE access_logs (
  id INTEGER PRIMARY KEY AUTOINCREMENT,
  token_id TEXT NOT NULL DEFAULT '',
  token_prefix TEXT NOT NULL DEFAULT '',
  path TEXT NOT NULL DEFAULT '',
  channel_id TEXT NOT NULL DEFAULT '',
  status INTEGER NOT NULL DEFAULT 0,
  remote TEXT NOT NULL DEFAULT '',
  created_at INTEGER NOT NULL
);
CREATE INDEX idx_access_logs_created ON access_logs(created_at DESC);
CREATE INDEX idx_access_logs_token ON access_logs(token_id, created_at DESC);
CREATE TABLE proxy_profiles (
  id TEXT PRIMARY KEY,
  name TEXT NOT NULL DEFAULT '',
  url TEXT NOT NULL,
  disabled INTEGER NOT NULL DEFAULT 0
);
CREATE TABLE proxy_rules (
  id TEXT PRIMARY KEY,
  priority INTEGER NOT NULL DEFAULT 100,
  kind TEXT NOT NULL DEFAULT 'host_suffix',
  pattern TEXT NOT NULL DEFAULT '',
  proxy_id TEXT NOT NULL DEFAULT 'direct',
  disabled INTEGER NOT NULL DEFAULT 0
);
`

const schemaV2 = `
ALTER TABLE channels ADD COLUMN revision INTEGER NOT NULL DEFAULT 1;
ALTER TABLE access_tokens ADD COLUMN expires_at INTEGER NOT NULL DEFAULT 0;
ALTER TABLE access_tokens ADD COLUMN revision INTEGER NOT NULL DEFAULT 1;
ALTER TABLE access_tokens ADD COLUMN updated_at INTEGER NOT NULL DEFAULT 0;
UPDATE access_tokens SET updated_at = created_at WHERE updated_at = 0;
ALTER TABLE settings ADD COLUMN revision INTEGER NOT NULL DEFAULT 1;
ALTER TABLE settings ADD COLUMN updated_at INTEGER NOT NULL DEFAULT 0;
ALTER TABLE proxy_profiles ADD COLUMN revision INTEGER NOT NULL DEFAULT 1;
ALTER TABLE proxy_profiles ADD COLUMN updated_at INTEGER NOT NULL DEFAULT 0;
ALTER TABLE proxy_rules ADD COLUMN revision INTEGER NOT NULL DEFAULT 1;
ALTER TABLE proxy_rules ADD COLUMN updated_at INTEGER NOT NULL DEFAULT 0;
UPDATE settings SET updated_at = unixepoch() WHERE updated_at = 0;
UPDATE proxy_profiles SET updated_at = unixepoch() WHERE updated_at = 0;
UPDATE proxy_rules SET updated_at = unixepoch() WHERE updated_at = 0;
UPDATE channels SET user_agent = '' WHERE user_agent = 'Kiln/0.2';
`

const schemaV3 = `
UPDATE access_logs
SET path = '/p/' || CASE WHEN token_prefix = '' THEN '[redacted]' ELSE token_prefix END || '…/' ||
  substr(substr(path, 4), instr(substr(path, 4), '/') + 1)
WHERE path LIKE '/p/%' AND instr(substr(path, 4), '/') > 0;
`

const schemaV4 = `
INSERT OR IGNORE INTO settings(key, value, revision, updated_at)
VALUES ('runtime_settings_revision', '1', 1, unixepoch());
`

const schemaV5 = `
ALTER TABLE channels ADD COLUMN packager TEXT NOT NULL DEFAULT '';
`

const schemaV6 = `
ALTER TABLE channels ADD COLUMN keys TEXT NOT NULL DEFAULT '';
`

const schemaV7 = `
ALTER TABLE channels ADD COLUMN epg_id TEXT NOT NULL DEFAULT '';
ALTER TABLE channels ADD COLUMN epg_name TEXT NOT NULL DEFAULT '';
ALTER TABLE channels ADD COLUMN epg_source TEXT NOT NULL DEFAULT '';
CREATE TABLE epg_sources (
  id TEXT PRIMARY KEY,
  name TEXT NOT NULL DEFAULT '',
  url TEXT NOT NULL DEFAULT '',
  timezone TEXT NOT NULL DEFAULT '',
  proxy TEXT NOT NULL DEFAULT 'direct',
  enabled INTEGER NOT NULL DEFAULT 0,
  revision INTEGER NOT NULL DEFAULT 1,
  updated_at INTEGER NOT NULL DEFAULT 0
);
`

const schemaV8 = `
ALTER TABLE channels ADD COLUMN preferred_audio_languages_json TEXT NOT NULL DEFAULT '[]';
`

const schemaV9 = `
CREATE TABLE auth_overrides (
  config_username TEXT PRIMARY KEY,
  username TEXT NOT NULL UNIQUE,
  password_hash TEXT NOT NULL,
  revision INTEGER NOT NULL DEFAULT 2,
  updated_at INTEGER NOT NULL DEFAULT 0
);
ALTER TABLE channels ADD COLUMN source_url TEXT NOT NULL DEFAULT '';
`

const schemaV10 = `
ALTER TABLE channels ADD COLUMN selection_json TEXT NOT NULL DEFAULT '{}';
`

const schemaV11 = `
CREATE TABLE admin_api_tokens (
  id TEXT PRIMARY KEY,
  name TEXT NOT NULL,
  token_hash TEXT NOT NULL UNIQUE,
  token_prefix TEXT NOT NULL,
  scopes_json TEXT NOT NULL,
  enabled INTEGER NOT NULL DEFAULT 1,
  note TEXT NOT NULL DEFAULT '',
  created_by TEXT NOT NULL DEFAULT '',
  created_at INTEGER NOT NULL,
  expires_at INTEGER NOT NULL DEFAULT 0,
  last_used_at INTEGER NOT NULL DEFAULT 0,
  revoked_at INTEGER NOT NULL DEFAULT 0,
  revision INTEGER NOT NULL DEFAULT 1,
  updated_at INTEGER NOT NULL DEFAULT 0
);
CREATE INDEX idx_admin_api_tokens_hash ON admin_api_tokens(token_hash);
CREATE TABLE admin_api_token_logs (
  id INTEGER PRIMARY KEY AUTOINCREMENT,
  token_id TEXT,
  token_prefix TEXT NOT NULL DEFAULT '',
  method TEXT NOT NULL DEFAULT '',
  path TEXT NOT NULL DEFAULT '',
  required_scope TEXT NOT NULL DEFAULT '',
  decision TEXT NOT NULL DEFAULT '',
  reason TEXT NOT NULL DEFAULT '',
  status INTEGER NOT NULL DEFAULT 0,
  remote TEXT NOT NULL DEFAULT '',
  user_agent TEXT NOT NULL DEFAULT '',
  request_id TEXT NOT NULL DEFAULT '',
  created_at INTEGER NOT NULL,
  FOREIGN KEY(token_id) REFERENCES admin_api_tokens(id) ON DELETE SET NULL
);
CREATE INDEX idx_admin_api_token_logs_created ON admin_api_token_logs(created_at DESC);
CREATE INDEX idx_admin_api_token_logs_token ON admin_api_token_logs(token_id, created_at DESC);
`

const schemaV12 = `
ALTER TABLE epg_sources ADD COLUMN deleted INTEGER NOT NULL DEFAULT 0;
`

const schemaV13 = `
UPDATE channels SET keys_file = '', keys = '';
`

const schemaV14 = `
ALTER TABLE channels ADD COLUMN upgrade_insecure_redirects INTEGER NOT NULL DEFAULT 0;
`

const schemaV15 = `
ALTER TABLE channels ADD COLUMN resolver_id TEXT NOT NULL DEFAULT '';
CREATE TABLE resolver_profiles (
  id TEXT PRIMARY KEY,
  name TEXT NOT NULL DEFAULT '',
  source_url TEXT NOT NULL DEFAULT '',
  key_url TEXT NOT NULL DEFAULT '',
  proxy TEXT NOT NULL DEFAULT 'direct',
  headers_json TEXT NOT NULL DEFAULT '{}',
  timeout_ms INTEGER NOT NULL DEFAULT 5000,
  disabled INTEGER NOT NULL DEFAULT 0,
  revision INTEGER NOT NULL DEFAULT 1,
  updated_at INTEGER NOT NULL DEFAULT 0
);
`

const schemaCurrent = `
CREATE TABLE channels (
  id TEXT PRIMARY KEY,
  title TEXT NOT NULL DEFAULT '',
  group_name TEXT NOT NULL DEFAULT '',
  logo_url TEXT NOT NULL DEFAULT '',
  upstream TEXT NOT NULL,
  path TEXT NOT NULL,
  ingress TEXT NOT NULL,
  disabled INTEGER NOT NULL DEFAULT 0,
  on_demand INTEGER NOT NULL DEFAULT 1,
  autostart INTEGER NOT NULL DEFAULT 0,
  idle_timeout_sec INTEGER NOT NULL DEFAULT 90,
  max_viewers INTEGER NOT NULL DEFAULT 0,
  keys_file TEXT NOT NULL DEFAULT '',
  user_agent TEXT NOT NULL DEFAULT '',
  headers_json TEXT NOT NULL DEFAULT '{}',
  restart_on_failure INTEGER NOT NULL DEFAULT 0,
  prefer_height INTEGER NOT NULL DEFAULT 0,
  sort_order INTEGER NOT NULL DEFAULT 0,
  updated_at INTEGER NOT NULL,
  revision INTEGER NOT NULL DEFAULT 1,
  packager TEXT NOT NULL DEFAULT '',
  keys TEXT NOT NULL DEFAULT '',
  epg_id TEXT NOT NULL DEFAULT '',
  epg_name TEXT NOT NULL DEFAULT '',
  epg_source TEXT NOT NULL DEFAULT '',
  preferred_audio_languages_json TEXT NOT NULL DEFAULT '[]',
  source_url TEXT NOT NULL DEFAULT '',
  selection_json TEXT NOT NULL DEFAULT '{}',
  upgrade_insecure_redirects INTEGER NOT NULL DEFAULT 0,
  resolver_id TEXT NOT NULL DEFAULT ''
);
CREATE TABLE access_tokens (
  id TEXT PRIMARY KEY,
  name TEXT NOT NULL,
  token_hash TEXT NOT NULL UNIQUE,
  token_prefix TEXT NOT NULL,
  scope_json TEXT NOT NULL,
  enabled INTEGER NOT NULL DEFAULT 1,
  note TEXT NOT NULL DEFAULT '',
  created_at INTEGER NOT NULL,
  last_used_at INTEGER NOT NULL DEFAULT 0,
  revoked_at INTEGER NOT NULL DEFAULT 0,
  expires_at INTEGER NOT NULL DEFAULT 0,
  revision INTEGER NOT NULL DEFAULT 1,
  updated_at INTEGER NOT NULL DEFAULT 0
);
CREATE INDEX idx_access_tokens_hash ON access_tokens(token_hash);
CREATE TABLE settings (
  key TEXT PRIMARY KEY,
  value TEXT NOT NULL,
  revision INTEGER NOT NULL DEFAULT 1,
  updated_at INTEGER NOT NULL DEFAULT 0
);
INSERT OR IGNORE INTO settings(key, value, revision, updated_at)
VALUES ('runtime_settings_revision', '1', 1, unixepoch());
CREATE TABLE access_logs (
  id INTEGER PRIMARY KEY AUTOINCREMENT,
  token_id TEXT NOT NULL DEFAULT '',
  token_prefix TEXT NOT NULL DEFAULT '',
  path TEXT NOT NULL DEFAULT '',
  channel_id TEXT NOT NULL DEFAULT '',
  status INTEGER NOT NULL DEFAULT 0,
  remote TEXT NOT NULL DEFAULT '',
  created_at INTEGER NOT NULL
);
CREATE INDEX idx_access_logs_created ON access_logs(created_at DESC);
CREATE INDEX idx_access_logs_token ON access_logs(token_id, created_at DESC);
CREATE TABLE proxy_profiles (
  id TEXT PRIMARY KEY,
  name TEXT NOT NULL DEFAULT '',
  url TEXT NOT NULL,
  disabled INTEGER NOT NULL DEFAULT 0,
  revision INTEGER NOT NULL DEFAULT 1,
  updated_at INTEGER NOT NULL DEFAULT 0
);
CREATE TABLE proxy_rules (
  id TEXT PRIMARY KEY,
  priority INTEGER NOT NULL DEFAULT 100,
  kind TEXT NOT NULL DEFAULT 'host_suffix',
  pattern TEXT NOT NULL DEFAULT '',
  proxy_id TEXT NOT NULL DEFAULT 'direct',
  disabled INTEGER NOT NULL DEFAULT 0,
  revision INTEGER NOT NULL DEFAULT 1,
  updated_at INTEGER NOT NULL DEFAULT 0
);
CREATE TABLE epg_sources (
  id TEXT PRIMARY KEY,
  name TEXT NOT NULL DEFAULT '',
  url TEXT NOT NULL DEFAULT '',
  timezone TEXT NOT NULL DEFAULT '',
  proxy TEXT NOT NULL DEFAULT 'direct',
  enabled INTEGER NOT NULL DEFAULT 0,
  revision INTEGER NOT NULL DEFAULT 1,
  updated_at INTEGER NOT NULL DEFAULT 0,
  deleted INTEGER NOT NULL DEFAULT 0
);
CREATE TABLE auth_overrides (
  config_username TEXT PRIMARY KEY,
  username TEXT NOT NULL UNIQUE,
  password_hash TEXT NOT NULL,
  revision INTEGER NOT NULL DEFAULT 2,
  updated_at INTEGER NOT NULL DEFAULT 0
);
CREATE TABLE admin_api_tokens (
  id TEXT PRIMARY KEY,
  name TEXT NOT NULL,
  token_hash TEXT NOT NULL UNIQUE,
  token_prefix TEXT NOT NULL,
  scopes_json TEXT NOT NULL,
  enabled INTEGER NOT NULL DEFAULT 1,
  note TEXT NOT NULL DEFAULT '',
  created_by TEXT NOT NULL DEFAULT '',
  created_at INTEGER NOT NULL,
  expires_at INTEGER NOT NULL DEFAULT 0,
  last_used_at INTEGER NOT NULL DEFAULT 0,
  revoked_at INTEGER NOT NULL DEFAULT 0,
  revision INTEGER NOT NULL DEFAULT 1,
  updated_at INTEGER NOT NULL DEFAULT 0
);
CREATE INDEX idx_admin_api_tokens_hash ON admin_api_tokens(token_hash);
CREATE TABLE admin_api_token_logs (
  id INTEGER PRIMARY KEY AUTOINCREMENT,
  token_id TEXT,
  token_prefix TEXT NOT NULL DEFAULT '',
  method TEXT NOT NULL DEFAULT '',
  path TEXT NOT NULL DEFAULT '',
  required_scope TEXT NOT NULL DEFAULT '',
  decision TEXT NOT NULL DEFAULT '',
  reason TEXT NOT NULL DEFAULT '',
  status INTEGER NOT NULL DEFAULT 0,
  remote TEXT NOT NULL DEFAULT '',
  user_agent TEXT NOT NULL DEFAULT '',
  request_id TEXT NOT NULL DEFAULT '',
  created_at INTEGER NOT NULL,
  FOREIGN KEY(token_id) REFERENCES admin_api_tokens(id) ON DELETE SET NULL
);
CREATE INDEX idx_admin_api_token_logs_created ON admin_api_token_logs(created_at DESC);
CREATE INDEX idx_admin_api_token_logs_token ON admin_api_token_logs(token_id, created_at DESC);
CREATE TABLE resolver_profiles (
  id TEXT PRIMARY KEY,
  name TEXT NOT NULL DEFAULT '',
  source_url TEXT NOT NULL DEFAULT '',
  key_url TEXT NOT NULL DEFAULT '',
  proxy TEXT NOT NULL DEFAULT 'direct',
  headers_json TEXT NOT NULL DEFAULT '{}',
  timeout_ms INTEGER NOT NULL DEFAULT 5000,
  disabled INTEGER NOT NULL DEFAULT 0,
  revision INTEGER NOT NULL DEFAULT 1,
  updated_at INTEGER NOT NULL DEFAULT 0
);
`

func (db *DB) SeedFromConfig(cfg config.File) error {
	if err := db.seedChannels(cfg); err != nil {
		return err
	}
	if err := db.seedEgress(cfg); err != nil {
		return err
	}
	if err := db.seedResolvers(cfg); err != nil {
		return err
	}
	return db.seedEPGSources(cfg)
}

func (db *DB) ApplyAuthOverrides(configured []config.User) ([]config.User, error) {
	rows, err := db.sql.Query(`SELECT config_username, username, password_hash, revision FROM auth_overrides`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	overrides := make(map[string]config.User)
	for rows.Next() {
		var user config.User
		if err := rows.Scan(&user.ConfigName, &user.Username, &user.PasswordHash, &user.Revision); err != nil {
			return nil, err
		}
		overrides[user.ConfigName] = user
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	users := make([]config.User, 0, len(configured))
	seenUsernames := make(map[string]struct{}, len(configured))
	for _, user := range configured {
		user.ConfigName = user.Username
		user.Revision = 1
		if override, ok := overrides[user.ConfigName]; ok {
			user.Username = override.Username
			user.PasswordHash = override.PasswordHash
			user.Revision = override.Revision
		}
		if _, duplicate := seenUsernames[user.Username]; duplicate {
			return nil, fmt.Errorf("duplicate effective auth username %q", user.Username)
		}
		seenUsernames[user.Username] = struct{}{}
		users = append(users, user)
	}
	return users, nil
}

func (db *DB) ReplaceAuthUser(oldUsername string, user config.User, expectedRevision int64) error {
	db.mu.Lock()
	defer db.mu.Unlock()
	tx, err := db.sql.Begin()
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	configName := user.ConfigName
	if configName == "" {
		configName = oldUsername
	}
	var existingRevision int64
	err = tx.QueryRow(`SELECT revision FROM auth_overrides WHERE config_username=?`, configName).Scan(&existingRevision)
	switch {
	case errors.Is(err, sql.ErrNoRows) && expectedRevision == 1:
		_, err = tx.Exec(`INSERT INTO auth_overrides(config_username, username, password_hash, revision, updated_at)
			VALUES (?,?,?,?,?)`, configName, user.Username, user.PasswordHash, 2, time.Now().Unix())
	case err != nil:
		return err
	case existingRevision != expectedRevision:
		return ErrRevisionConflict
	default:
		result, updateErr := tx.Exec(`UPDATE auth_overrides SET username=?, password_hash=?, revision=revision+1,
			updated_at=? WHERE config_username=? AND revision=?`, user.Username, user.PasswordHash,
			time.Now().Unix(), configName, expectedRevision)
		if updateErr != nil {
			return updateErr
		}
		changed, _ := result.RowsAffected()
		if changed == 0 {
			return ErrRevisionConflict
		}
	}
	if err != nil {
		if strings.Contains(strings.ToLower(err.Error()), "unique") {
			return ErrUsernameConflict
		}
		return err
	}
	return tx.Commit()
}

func (db *DB) seedEPGSources(cfg config.File) error {
	db.mu.Lock()
	defer db.mu.Unlock()
	var count int
	if err := db.sql.QueryRow(`SELECT COUNT(1) FROM epg_sources`).Scan(&count); err != nil {
		return err
	}
	if count > 0 || len(cfg.EPG.Sources) == 0 {
		return nil
	}
	now := time.Now().Unix()
	tx, err := db.sql.Begin()
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	stmt, err := tx.Prepare(`INSERT INTO epg_sources(id, name, url, timezone, proxy, enabled, updated_at)
		VALUES (?,?,?,?,?,?,?)`)
	if err != nil {
		return err
	}
	defer func() { _ = stmt.Close() }()
	for _, source := range cfg.EPG.Sources {
		if _, err := stmt.Exec(source.ID, source.Name, source.URL, source.Timezone, source.Proxy, boolInt(source.Enabled), now); err != nil {
			return err
		}
	}
	_ = stmt.Close()
	return tx.Commit()
}

func (db *DB) seedChannels(cfg config.File) error {
	db.mu.Lock()
	defer db.mu.Unlock()
	var n int
	if err := db.sql.QueryRow(`SELECT COUNT(1) FROM channels`).Scan(&n); err != nil {
		return err
	}
	if n > 0 {
		return nil
	}
	now := time.Now().Unix()
	tx, err := db.sql.Begin()
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	if len(cfg.Channels) > 0 {
		stmt, err := prepareInsertChannelTx(tx)
		if err != nil {
			return err
		}
		defer func() { _ = stmt.Close() }()
		for i, ch := range cfg.Channels {
			if err := execInsertChannelStmt(stmt, ch, i, now); err != nil {
				return err
			}
		}
		_ = stmt.Close()
	}
	if cfg.Server.PublicBaseURL != "" {
		if _, err := tx.Exec(`INSERT OR IGNORE INTO settings(key, value, updated_at) VALUES ('public_base_url', ?, ?)`, cfg.Server.PublicBaseURL, now); err != nil {
			return err
		}
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	db.channelSnap.Store(nil)
	if cfg.Server.PublicBaseURL != "" {
		db.settingSnap.Store(nil)
	}
	return nil
}

func (db *DB) seedEgress(cfg config.File) error {
	db.mu.Lock()
	defer db.mu.Unlock()
	tx, err := db.sql.Begin()
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	now := time.Now().Unix()
	for key, value := range map[string]string{
		"egress_default":    cfg.Egress.Default,
		"playlist_policy":   cfg.Egress.PlaylistPolicy,
		"docker_proxy_host": cfg.Egress.DockerProxyHost,
	} {
		if _, err := tx.Exec(`INSERT OR IGNORE INTO settings(key, value, updated_at) VALUES (?,?,?)`, key, value, now); err != nil {
			return err
		}
		if value == "" {
			continue
		}
		if _, err := tx.Exec(`UPDATE settings SET value=?, revision=revision+1, updated_at=?
			WHERE key=? AND value<>?`, value, now, key, value); err != nil {
			return err
		}
	}
	for _, p := range cfg.Proxies {
		if p.ID == "" {
			continue
		}
		var stored string
		err := tx.QueryRow(`SELECT url FROM proxy_profiles WHERE id=?`, p.ID).Scan(&stored)
		switch {
		case errors.Is(err, sql.ErrNoRows):
		case err != nil:
			return err
		default:
			p.URL = keepProxyCredentials(p.URL, stored)
		}
		if _, err := tx.Exec(`INSERT INTO proxy_profiles(id, name, url, disabled, updated_at) VALUES (?,?,?,?,?)
			ON CONFLICT(id) DO UPDATE SET name=excluded.name, url=excluded.url, disabled=excluded.disabled,
			revision=proxy_profiles.revision+1, updated_at=excluded.updated_at
			WHERE proxy_profiles.name<>excluded.name OR proxy_profiles.url<>excluded.url
				OR proxy_profiles.disabled<>excluded.disabled`,
			p.ID, p.Name, p.URL, boolInt(p.Disabled), now); err != nil {
			return err
		}
	}
	for i, r := range cfg.Egress.Rules {
		id := r.ID
		if id == "" {
			id = fmt.Sprintf("rule-%d", i+1)
		}
		if _, err := tx.Exec(`INSERT INTO proxy_rules(id, priority, kind, pattern, proxy_id, disabled, updated_at) VALUES (?,?,?,?,?,?,?)
			ON CONFLICT(id) DO UPDATE SET priority=excluded.priority, kind=excluded.kind, pattern=excluded.pattern,
			proxy_id=excluded.proxy_id, disabled=excluded.disabled,
			revision=proxy_rules.revision+1, updated_at=excluded.updated_at
			WHERE proxy_rules.priority<>excluded.priority OR proxy_rules.kind<>excluded.kind
				OR proxy_rules.pattern<>excluded.pattern OR proxy_rules.proxy_id<>excluded.proxy_id
				OR proxy_rules.disabled<>excluded.disabled`,
			id, r.Priority, r.Kind, r.Pattern, r.Proxy, boolInt(r.Disabled), now); err != nil {
			return err
		}
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	db.settingSnap.Store(nil)
	return nil
}

func keepProxyCredentials(incoming, stored string) string {
	target, err := url.Parse(incoming)
	if err != nil || target.User != nil {
		return incoming
	}
	previous, err := url.Parse(stored)
	if err != nil || previous.User == nil || previous.Scheme != target.Scheme || previous.Host != target.Host {
		return incoming
	}
	target.User = previous.User
	return target.String()
}

type ProxyProfileRow struct {
	ID        string `json:"id"`
	Name      string `json:"name,omitempty"`
	URL       string `json:"url"`
	Disabled  bool   `json:"disabled"`
	Revision  int64  `json:"revision"`
	UpdatedAt int64  `json:"updated_at"`
}

type ProxyRuleRow struct {
	ID        string `json:"id"`
	Priority  int    `json:"priority"`
	Kind      string `json:"kind"`
	Pattern   string `json:"pattern"`
	ProxyID   string `json:"proxy"`
	Disabled  bool   `json:"disabled"`
	Revision  int64  `json:"revision"`
	UpdatedAt int64  `json:"updated_at"`
}

type EgressSnapshot struct {
	Default         string
	PlaylistPolicy  string
	DockerProxyHost string
	Profiles        []ProxyProfileRow
	Rules           []ProxyRuleRow
	Revision        int64
}

type ChannelEgressBinding struct {
	Mode       string
	ProfileID  string
	NewProfile *ProxyProfileRow
}

const managedChannelRulePrefix = "kiln-channel:"

func ManagedChannelRuleID(channelID string) string {
	return managedChannelRulePrefix + channelID
}

func (db *DB) UpsertChannelWithEgress(ch config.Channel, expectedRevision int64, binding ChannelEgressBinding) error {
	db.mu.Lock()
	defer db.mu.Unlock()
	tx, err := db.sql.Begin()
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	if err := upsertChannelTx(tx, ch, expectedRevision); err != nil {
		return err
	}
	mode := strings.ToLower(strings.TrimSpace(binding.Mode))
	if mode != "auto" && mode != "direct" && mode != "profile" {
		return fmt.Errorf("channel egress mode invalid")
	}
	profileID := strings.TrimSpace(binding.ProfileID)
	if binding.NewProfile != nil {
		profile := *binding.NewProfile
		if mode != "profile" || profile.ID == "" || profile.URL == "" || profile.Disabled {
			return fmt.Errorf("new channel proxy invalid")
		}
		if _, err := tx.Exec(`INSERT INTO proxy_profiles(id, name, url, disabled, updated_at)
			VALUES (?,?,?,?,?)`, profile.ID, profile.Name, profile.URL, 0, time.Now().Unix()); err != nil {
			return err
		}
		profileID = profile.ID
	}
	if mode == "profile" {
		if profileID == "" {
			return fmt.Errorf("channel proxy required")
		}
		var disabled int
		if err := tx.QueryRow(`SELECT disabled FROM proxy_profiles WHERE id=?`, profileID).Scan(&disabled); err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				return fmt.Errorf("channel proxy %q not found", profileID)
			}
			return err
		}
		if intBool(disabled) {
			return fmt.Errorf("channel proxy %q is disabled", profileID)
		}
	}
	ruleID := ManagedChannelRuleID(ch.ID)
	if _, err := tx.Exec(`DELETE FROM proxy_rules WHERE id=?`, ruleID); err != nil {
		return err
	}
	if mode != "auto" {
		if mode == "direct" {
			profileID = "direct"
		}
		if _, err := tx.Exec(`INSERT INTO proxy_rules(
			id, priority, kind, pattern, proxy_id, disabled, updated_at
		) VALUES (?, -10000, 'channel_id', ?, ?, 0, ?)`, ruleID, ch.ID, profileID, time.Now().Unix()); err != nil {
			return err
		}
	}
	if _, err := tx.Exec(`UPDATE settings SET revision=revision+1, updated_at=? WHERE key='egress_default'`, time.Now().Unix()); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	db.channelSnap.Store(nil)
	db.settingSnap.Store(nil)
	return nil
}

func (db *DB) DeleteChannelWithEgress(id string, expectedRevision int64) error {
	db.mu.Lock()
	defer db.mu.Unlock()
	tx, err := db.sql.Begin()
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	var result sql.Result
	if expectedRevision > 0 {
		result, err = tx.Exec(`DELETE FROM channels WHERE id=? AND revision=?`, id, expectedRevision)
	} else {
		result, err = tx.Exec(`DELETE FROM channels WHERE id=?`, id)
	}
	if err != nil {
		return err
	}
	if err := revisionResult(result); err != nil {
		return err
	}
	if _, err := tx.Exec(`DELETE FROM proxy_rules WHERE id=?`, ManagedChannelRuleID(id)); err != nil {
		return err
	}
	if _, err := tx.Exec(`UPDATE settings SET revision=revision+1, updated_at=? WHERE key='egress_default'`, time.Now().Unix()); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	db.channelSnap.Store(nil)
	db.settingSnap.Store(nil)
	return nil
}

func upsertChannelTx(tx *sql.Tx, ch config.Channel, expectedRevision int64) error {
	now := time.Now().Unix()
	if expectedRevision > 0 {
		result, err := tx.Exec(`UPDATE channels SET
			title=?, group_name=?, logo_url=?, epg_id=?, epg_name=?, epg_source=?, upstream=?, path=?, source_url=?, ingress=?, disabled=?, on_demand=?, autostart=?,
			idle_timeout_sec=?, max_viewers=?, user_agent=?, headers_json=?, restart_on_failure=?,
			prefer_height=?, packager=?, preferred_audio_languages_json=?, selection_json=?, upgrade_insecure_redirects=?, resolver_id=?, revision=revision+1, updated_at=?
			WHERE id=? AND revision=?`,
			ch.Title, ch.Group, ch.LogoURL, ch.EPGID, ch.EPGName, ch.EPGSource, ch.Upstream, ch.Path, ch.SourceURL, ch.Ingress,
			boolInt(ch.Disabled), boolInt(ch.OnDemand), boolInt(ch.Autostart), ch.IdleTimeoutSec, ch.MaxViewers,
			ch.UserAgent, encodeHeaders(ch.Headers), boolInt(ch.RestartOnFailure), ch.PreferHeight,
			ch.Packager, encodeStrings(ch.PreferredAudioLanguages), encodeSelection(ch.Selection), boolInt(ch.UpgradeInsecureRedirects), ch.Resolver, now, ch.ID, expectedRevision,
		)
		if err != nil {
			return err
		}
		return revisionResult(result)
	}
	var maxSort int
	if err := tx.QueryRow(`SELECT COALESCE(MAX(sort_order), -1) FROM channels`).Scan(&maxSort); err != nil {
		return err
	}
	_, err := tx.Exec(`INSERT INTO channels(
		id, title, group_name, logo_url, epg_id, epg_name, epg_source, upstream, path, source_url, ingress, disabled, on_demand, autostart,
		idle_timeout_sec, max_viewers, user_agent, headers_json, restart_on_failure, prefer_height, packager,
		preferred_audio_languages_json, selection_json, upgrade_insecure_redirects, resolver_id, sort_order, updated_at
	) VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)
	ON CONFLICT(id) DO UPDATE SET
		title=excluded.title, group_name=excluded.group_name, logo_url=excluded.logo_url,
		epg_id=excluded.epg_id, epg_name=excluded.epg_name, epg_source=excluded.epg_source,
		upstream=excluded.upstream, path=excluded.path, source_url=excluded.source_url, ingress=excluded.ingress,
		disabled=excluded.disabled, on_demand=excluded.on_demand, autostart=excluded.autostart,
		idle_timeout_sec=excluded.idle_timeout_sec, max_viewers=excluded.max_viewers,
		user_agent=excluded.user_agent, headers_json=excluded.headers_json,
		restart_on_failure=excluded.restart_on_failure, prefer_height=excluded.prefer_height,
		packager=excluded.packager, preferred_audio_languages_json=excluded.preferred_audio_languages_json,
		selection_json=excluded.selection_json, upgrade_insecure_redirects=excluded.upgrade_insecure_redirects,
		resolver_id=excluded.resolver_id,
		revision=channels.revision+1, updated_at=excluded.updated_at`,
		ch.ID, ch.Title, ch.Group, ch.LogoURL, ch.EPGID, ch.EPGName, ch.EPGSource, ch.Upstream, ch.Path, ch.SourceURL, ch.Ingress,
		boolInt(ch.Disabled), boolInt(ch.OnDemand), boolInt(ch.Autostart), ch.IdleTimeoutSec, ch.MaxViewers,
		ch.UserAgent, encodeHeaders(ch.Headers), boolInt(ch.RestartOnFailure), ch.PreferHeight,
		ch.Packager, encodeStrings(ch.PreferredAudioLanguages), encodeSelection(ch.Selection), boolInt(ch.UpgradeInsecureRedirects), ch.Resolver, maxSort+1, now,
	)
	return err
}

func (db *DB) GetEgressSnapshot() (EgressSnapshot, error) {
	db.mu.Lock()
	defer db.mu.Unlock()
	var snapshot EgressSnapshot
	rows, err := db.sql.Query(`SELECT id, name, url, disabled, revision, updated_at FROM proxy_profiles ORDER BY id`)
	if err != nil {
		return EgressSnapshot{}, err
	}
	for rows.Next() {
		var profile ProxyProfileRow
		var disabled int
		if err := rows.Scan(&profile.ID, &profile.Name, &profile.URL, &disabled, &profile.Revision, &profile.UpdatedAt); err != nil {
			_ = rows.Close()
			return EgressSnapshot{}, err
		}
		profile.Disabled = intBool(disabled)
		snapshot.Profiles = append(snapshot.Profiles, profile)
	}
	if err := errors.Join(rows.Err(), rows.Close()); err != nil {
		return EgressSnapshot{}, err
	}
	ruleRows, err := db.sql.Query(`SELECT id, priority, kind, pattern, proxy_id, disabled, revision, updated_at FROM proxy_rules ORDER BY priority ASC, id ASC`)
	if err != nil {
		return EgressSnapshot{}, err
	}
	for ruleRows.Next() {
		var rule ProxyRuleRow
		var disabled int
		if err := ruleRows.Scan(&rule.ID, &rule.Priority, &rule.Kind, &rule.Pattern, &rule.ProxyID, &disabled, &rule.Revision, &rule.UpdatedAt); err != nil {
			_ = ruleRows.Close()
			return EgressSnapshot{}, err
		}
		rule.Disabled = intBool(disabled)
		snapshot.Rules = append(snapshot.Rules, rule)
	}
	if err := errors.Join(ruleRows.Err(), ruleRows.Close()); err != nil {
		return EgressSnapshot{}, err
	}
	settingRows, err := db.sql.Query(`SELECT key, value, revision FROM settings
		WHERE key IN ('egress_default','playlist_policy','docker_proxy_host')`)
	if err != nil {
		return EgressSnapshot{}, err
	}
	defer settingRows.Close()
	for settingRows.Next() {
		var key, value string
		var revision int64
		if err := settingRows.Scan(&key, &value, &revision); err != nil {
			return EgressSnapshot{}, err
		}
		switch key {
		case "egress_default":
			snapshot.Default = value
			snapshot.Revision = revision
		case "playlist_policy":
			snapshot.PlaylistPolicy = value
		case "docker_proxy_host":
			snapshot.DockerProxyHost = value
		}
	}
	return snapshot, settingRows.Err()
}

type RuntimeSettingsSnapshot struct {
	Values   map[string]string
	Revision int64
}

func (db *DB) GetRuntimeSettingsSnapshot() (RuntimeSettingsSnapshot, error) {
	snap, err := db.settingsSnapshot()
	if err != nil {
		return RuntimeSettingsSnapshot{}, err
	}
	snapshot := RuntimeSettingsSnapshot{Values: make(map[string]string, 3)}
	for _, key := range []string{"public_base_url", "access_log_retention_days", "tls_enabled"} {
		if row, ok := snap.byKey[key]; ok {
			snapshot.Values[key] = row.Value
		}
	}
	if row, ok := snap.byKey["runtime_settings_revision"]; ok {
		snapshot.Revision = row.Revision
	}
	return snapshot, nil
}

func (db *DB) ListProxyProfiles() ([]ProxyProfileRow, error) {
	db.mu.Lock()
	defer db.mu.Unlock()
	rows, err := db.sql.Query(`SELECT id, name, url, disabled, revision, updated_at FROM proxy_profiles ORDER BY id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []ProxyProfileRow
	for rows.Next() {
		var r ProxyProfileRow
		var dis int
		if err := rows.Scan(&r.ID, &r.Name, &r.URL, &dis, &r.Revision, &r.UpdatedAt); err != nil {
			return nil, err
		}
		r.Disabled = intBool(dis)
		out = append(out, r)
	}
	return out, rows.Err()
}

func (db *DB) UpsertProxyProfile(p ProxyProfileRow) error {
	db.mu.Lock()
	defer db.mu.Unlock()
	return db.upsertProxyProfile(p, 0)
}

func (db *DB) UpsertProxyProfileIfRevision(p ProxyProfileRow, expectedRevision int64) error {
	db.mu.Lock()
	defer db.mu.Unlock()
	return db.upsertProxyProfile(p, expectedRevision)
}

func (db *DB) upsertProxyProfile(p ProxyProfileRow, expectedRevision int64) error {
	now := time.Now().Unix()
	if expectedRevision > 0 {
		result, err := db.sql.Exec(`UPDATE proxy_profiles SET name=?, url=?, disabled=?, revision=revision+1, updated_at=?
			WHERE id=? AND revision=?`, p.Name, p.URL, boolInt(p.Disabled), now, p.ID, expectedRevision)
		if err != nil {
			return err
		}
		return revisionResult(result)
	}
	_, err := db.sql.Exec(`INSERT INTO proxy_profiles(id, name, url, disabled, updated_at) VALUES (?,?,?,?,?)
		ON CONFLICT(id) DO UPDATE SET name=excluded.name, url=excluded.url, disabled=excluded.disabled,
		revision=proxy_profiles.revision+1, updated_at=excluded.updated_at`,
		p.ID, p.Name, p.URL, boolInt(p.Disabled), now)
	return err
}

func (db *DB) DeleteProxyProfile(id string) error {
	db.mu.Lock()
	defer db.mu.Unlock()
	_, err := db.sql.Exec(`DELETE FROM proxy_profiles WHERE id = ?`, id)
	return err
}

func (db *DB) ListProxyRules() ([]ProxyRuleRow, error) {
	db.mu.Lock()
	defer db.mu.Unlock()
	rows, err := db.sql.Query(`SELECT id, priority, kind, pattern, proxy_id, disabled, revision, updated_at FROM proxy_rules ORDER BY priority ASC, id ASC`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []ProxyRuleRow
	for rows.Next() {
		var r ProxyRuleRow
		var dis int
		if err := rows.Scan(&r.ID, &r.Priority, &r.Kind, &r.Pattern, &r.ProxyID, &dis, &r.Revision, &r.UpdatedAt); err != nil {
			return nil, err
		}
		r.Disabled = intBool(dis)
		out = append(out, r)
	}
	return out, rows.Err()
}

func (db *DB) UpsertProxyRule(r ProxyRuleRow) error {
	db.mu.Lock()
	defer db.mu.Unlock()
	return db.upsertProxyRule(r, 0)
}

func (db *DB) UpsertProxyRuleIfRevision(r ProxyRuleRow, expectedRevision int64) error {
	db.mu.Lock()
	defer db.mu.Unlock()
	return db.upsertProxyRule(r, expectedRevision)
}

func (db *DB) upsertProxyRule(r ProxyRuleRow, expectedRevision int64) error {
	if r.ID == "" {
		return fmt.Errorf("rule id required")
	}
	if r.Kind == "" {
		r.Kind = "host_suffix"
	}
	if r.ProxyID == "" {
		r.ProxyID = "direct"
	}
	now := time.Now().Unix()
	if expectedRevision > 0 {
		result, err := db.sql.Exec(`UPDATE proxy_rules SET priority=?, kind=?, pattern=?, proxy_id=?, disabled=?,
			revision=revision+1, updated_at=? WHERE id=? AND revision=?`,
			r.Priority, r.Kind, r.Pattern, r.ProxyID, boolInt(r.Disabled), now, r.ID, expectedRevision)
		if err != nil {
			return err
		}
		return revisionResult(result)
	}
	_, err := db.sql.Exec(`INSERT INTO proxy_rules(id, priority, kind, pattern, proxy_id, disabled, updated_at) VALUES (?,?,?,?,?,?,?)
		ON CONFLICT(id) DO UPDATE SET priority=excluded.priority, kind=excluded.kind, pattern=excluded.pattern,
		proxy_id=excluded.proxy_id, disabled=excluded.disabled, revision=proxy_rules.revision+1,
		updated_at=excluded.updated_at`,
		r.ID, r.Priority, r.Kind, r.Pattern, r.ProxyID, boolInt(r.Disabled), now)
	return err
}

func (db *DB) DeleteProxyRule(id string) error {
	db.mu.Lock()
	defer db.mu.Unlock()
	_, err := db.sql.Exec(`DELETE FROM proxy_rules WHERE id = ?`, id)
	return err
}

func (db *DB) ReplaceAllProxyRules(rules []ProxyRuleRow) error {
	db.mu.Lock()
	defer db.mu.Unlock()
	tx, err := db.sql.Begin()
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	if _, err := tx.Exec(`DELETE FROM proxy_rules`); err != nil {
		return err
	}
	now := time.Now().Unix()
	for _, r := range rules {
		if r.ID == "" {
			continue
		}
		if r.Kind == "" {
			r.Kind = "host_suffix"
		}
		if r.ProxyID == "" {
			r.ProxyID = "direct"
		}
		if _, err := tx.Exec(`INSERT INTO proxy_rules(id, priority, kind, pattern, proxy_id, disabled, updated_at) VALUES (?,?,?,?,?,?,?)`,
			r.ID, r.Priority, r.Kind, r.Pattern, r.ProxyID, boolInt(r.Disabled), now); err != nil {
			return err
		}
	}
	return tx.Commit()
}

func (db *DB) ReplaceEgressConfiguration(defaultID, playlistPolicy, dockerProxyHost string, profiles []ProxyProfileRow, rules []ProxyRuleRow, expectedRevision int64) error {
	db.mu.Lock()
	defer db.mu.Unlock()
	tx, err := db.sql.Begin()
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	now := time.Now().Unix()
	result, err := tx.Exec(`UPDATE settings SET value=?, revision=revision+1, updated_at=?
		WHERE key='egress_default' AND revision=?`, defaultID, now, expectedRevision)
	if err != nil {
		return err
	}
	if err := revisionResult(result); err != nil {
		return err
	}
	for key, value := range map[string]string{
		"playlist_policy":   playlistPolicy,
		"docker_proxy_host": dockerProxyHost,
	} {
		if _, err := tx.Exec(`INSERT INTO settings(key, value, updated_at) VALUES (?,?,?)
			ON CONFLICT(key) DO UPDATE SET value=excluded.value, revision=settings.revision+1,
			updated_at=excluded.updated_at`, key, value, now); err != nil {
			return err
		}
	}
	if _, err := tx.Exec(`DELETE FROM proxy_rules`); err != nil {
		return err
	}
	if _, err := tx.Exec(`DELETE FROM proxy_profiles`); err != nil {
		return err
	}
	for _, profile := range profiles {
		if _, err := tx.Exec(`INSERT INTO proxy_profiles(id, name, url, disabled, updated_at) VALUES (?,?,?,?,?)`,
			profile.ID, profile.Name, profile.URL, boolInt(profile.Disabled), now); err != nil {
			return err
		}
	}
	for _, rule := range rules {
		if _, err := tx.Exec(`INSERT INTO proxy_rules(id, priority, kind, pattern, proxy_id, disabled, updated_at) VALUES (?,?,?,?,?,?,?)`,
			rule.ID, rule.Priority, rule.Kind, rule.Pattern, rule.ProxyID, boolInt(rule.Disabled), now); err != nil {
			return err
		}
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	db.settingSnap.Store(nil)
	return nil
}

const insertChannelSQL = `INSERT INTO channels(
	id, title, group_name, logo_url, epg_id, epg_name, epg_source, upstream, path, source_url, ingress, disabled, on_demand, autostart,
	idle_timeout_sec, max_viewers, user_agent, headers_json, restart_on_failure, prefer_height, packager,
	preferred_audio_languages_json, selection_json, upgrade_insecure_redirects, resolver_id, sort_order, updated_at
) VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)`

func prepareInsertChannelTx(tx *sql.Tx) (*sql.Stmt, error) {
	return tx.Prepare(insertChannelSQL)
}

func execInsertChannelStmt(stmt *sql.Stmt, ch config.Channel, sort int, now int64) error {
	_, err := stmt.Exec(
		ch.ID, ch.Title, ch.Group, ch.LogoURL, ch.EPGID, ch.EPGName, ch.EPGSource, ch.Upstream, ch.Path, ch.SourceURL, ch.Ingress,
		boolInt(ch.Disabled), boolInt(ch.OnDemand), boolInt(ch.Autostart),
		ch.IdleTimeoutSec, ch.MaxViewers, ch.UserAgent, encodeHeaders(ch.Headers),
		boolInt(ch.RestartOnFailure), ch.PreferHeight, ch.Packager, encodeStrings(ch.PreferredAudioLanguages), encodeSelection(ch.Selection),
		boolInt(ch.UpgradeInsecureRedirects), ch.Resolver, sort, now,
	)
	return err
}

func boolInt(v bool) int {
	if v {
		return 1
	}
	return 0
}

func intBool(v int) bool { return v != 0 }

func nonzeroTime(value, fallback int64) int64 {
	if value != 0 {
		return value
	}
	return fallback
}

const legacyEmptySelectionJSON = `{"video":{"track":{}},"audio":{"track":{}},"subtitles":{"track":{}}}`

func decodeHeaders(s string) map[string]string {
	if s == "" || s == "{}" || s == "null" {
		return nil
	}
	if strings.TrimSpace(s) == "" {
		return nil
	}
	var out map[string]string
	_ = json.Unmarshal([]byte(s), &out)
	return out
}

func encodeHeaders(h map[string]string) string {
	if len(h) == 0 {
		return "{}"
	}
	b, err := json.Marshal(h)
	if err != nil {
		return "{}"
	}
	return string(b)
}

func decodeStrings(s string) []string {
	if s == "" || s == "[]" || s == "null" {
		return nil
	}
	var out []string
	if err := json.Unmarshal([]byte(s), &out); err != nil {
		return nil
	}
	return out
}

func encodeStrings(values []string) string {
	if len(values) == 0 {
		return "[]"
	}
	b, err := json.Marshal(values)
	if err != nil {
		return "[]"
	}
	return string(b)
}

func decodeSelection(value string) config.TrackSelection {
	if value == "" || value == "{}" || value == "null" || value == legacyEmptySelectionJSON {
		return config.TrackSelection{}
	}
	var selection config.TrackSelection
	_ = json.Unmarshal([]byte(value), &selection)
	return selection
}

func isZeroSelection(selection config.TrackSelection) bool {
	return selection.Video == (config.VideoSelection{}) &&
		selection.Audio.Mode == "" &&
		selection.Audio.Track == (config.TrackSelector{}) &&
		len(selection.Audio.PreferredLanguages) == 0 &&
		selection.Subtitles == (config.SubtitleSelection{})
}

func encodeSelection(selection config.TrackSelection) string {
	if isZeroSelection(selection) {
		return "{}"
	}
	b, err := json.Marshal(selection)
	if err != nil {
		return "{}"
	}
	return string(b)
}

type ChannelRow struct {
	Channel   config.Channel
	SortOrder int
	Revision  int64
	UpdatedAt int64
}

func scanChannelRow(row interface {
	Scan(dest ...any) error
}) (ChannelRow, error) {
	var ch config.Channel
	var disabled, onDemand, autostart, restart, upgradeInsecure int
	var headers, preferredAudioLanguages, selection string
	var sort, revision, updated int64
	err := row.Scan(
		&ch.ID, &ch.Title, &ch.Group, &ch.LogoURL, &ch.EPGID, &ch.EPGName, &ch.EPGSource, &ch.Upstream, &ch.Path, &ch.SourceURL, &ch.Ingress,
		&disabled, &onDemand, &autostart, &ch.IdleTimeoutSec, &ch.MaxViewers, &ch.UserAgent,
		&headers, &restart, &ch.PreferHeight, &ch.Packager, &preferredAudioLanguages, &selection, &upgradeInsecure, &ch.Resolver, &sort, &revision, &updated,
	)
	if err != nil {
		return ChannelRow{}, err
	}
	ch.Disabled = intBool(disabled)
	ch.OnDemand = intBool(onDemand)
	ch.Autostart = intBool(autostart)
	ch.RestartOnFailure = intBool(restart)
	ch.UpgradeInsecureRedirects = intBool(upgradeInsecure)
	ch.Headers = decodeHeaders(headers)
	ch.PreferredAudioLanguages = decodeStrings(preferredAudioLanguages)
	ch.Selection = decodeSelection(selection)
	return ChannelRow{Channel: ch, SortOrder: int(sort), Revision: revision, UpdatedAt: updated}, nil
}

type channelSnapshot struct {
	byID       map[string]ChannelRow
	all        []ChannelRow
	activeRows []ChannelRow
	active     []config.Channel
}

func cloneChannel(ch config.Channel) config.Channel {
	if len(ch.Headers) > 0 {
		ch.Headers = maps.Clone(ch.Headers)
	}
	if len(ch.PreferredAudioLanguages) > 0 {
		ch.PreferredAudioLanguages = slices.Clone(ch.PreferredAudioLanguages)
	}
	if len(ch.Selection.Audio.PreferredLanguages) > 0 {
		ch.Selection.Audio.PreferredLanguages = slices.Clone(ch.Selection.Audio.PreferredLanguages)
	}
	return ch
}

func cloneChannelRow(row ChannelRow) ChannelRow {
	row.Channel = cloneChannel(row.Channel)
	return row
}

func (db *DB) channelsSnapshot() (*channelSnapshot, error) {
	if snap := db.channelSnap.Load(); snap != nil {
		return snap, nil
	}
	db.mu.Lock()
	defer db.mu.Unlock()
	if snap := db.channelSnap.Load(); snap != nil {
		return snap, nil
	}
	rows, err := db.sql.Query(`SELECT id, title, group_name, logo_url, epg_id, epg_name, epg_source, upstream, path, source_url, ingress, disabled, on_demand, autostart,
		idle_timeout_sec, max_viewers, user_agent, headers_json, restart_on_failure, prefer_height, packager,
		preferred_audio_languages_json, selection_json, upgrade_insecure_redirects, resolver_id, sort_order, revision, updated_at
		FROM channels ORDER BY sort_order ASC, id ASC`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var all []ChannelRow
	for rows.Next() {
		ch, err := scanChannelRow(rows)
		if err != nil {
			return nil, err
		}
		all = append(all, ch)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	byID := make(map[string]ChannelRow, len(all))
	activeRows := make([]ChannelRow, 0, len(all))
	active := make([]config.Channel, 0, len(all))
	for _, r := range all {
		byID[r.Channel.ID] = r
		if !r.Channel.Disabled {
			activeRows = append(activeRows, r)
			active = append(active, r.Channel)
		}
	}
	snap := &channelSnapshot{
		byID:       byID,
		all:        all,
		activeRows: activeRows,
		active:     active,
	}
	db.channelSnap.Store(snap)
	return snap, nil
}

func (db *DB) ListChannelRows(includeDisabled bool) ([]ChannelRow, error) {
	snap, err := db.channelsSnapshot()
	if err != nil {
		return nil, err
	}
	src := snap.activeRows
	if includeDisabled {
		src = snap.all
	}
	if len(src) == 0 {
		return nil, nil
	}
	out := make([]ChannelRow, len(src))
	for i, r := range src {
		out[i] = cloneChannelRow(r)
	}
	return out, nil
}

func (db *DB) ListChannels(includeDisabled bool) ([]config.Channel, error) {
	snap, err := db.channelsSnapshot()
	if err != nil {
		return nil, err
	}
	if includeDisabled {
		out := make([]config.Channel, len(snap.all))
		for i, r := range snap.all {
			out[i] = cloneChannel(r.Channel)
		}
		return out, nil
	}
	out := make([]config.Channel, len(snap.active))
	for i, ch := range snap.active {
		out[i] = cloneChannel(ch)
	}
	return out, nil
}

func (db *DB) ActiveChannels() ([]config.Channel, error) {
	return db.ListChannels(false)
}

func (db *DB) GetChannel(id string) (config.Channel, bool, error) {
	row, ok, err := db.GetChannelRow(id)
	return row.Channel, ok, err
}

func (db *DB) GetChannelRow(id string) (ChannelRow, bool, error) {
	snap, err := db.channelsSnapshot()
	if err != nil {
		return ChannelRow{}, false, err
	}
	row, ok := snap.byID[id]
	if !ok {
		return ChannelRow{}, false, nil
	}
	return cloneChannelRow(row), true, nil
}

func (db *DB) UpsertChannel(ch config.Channel) error {
	db.mu.Lock()
	defer db.mu.Unlock()
	err := db.upsertChannel(ch, 0)
	if err == nil {
		db.channelSnap.Store(nil)
	}
	return err
}

func (db *DB) UpsertChannelIfRevision(ch config.Channel, expectedRevision int64) error {
	db.mu.Lock()
	defer db.mu.Unlock()
	err := db.upsertChannel(ch, expectedRevision)
	if err == nil {
		db.channelSnap.Store(nil)
	}
	return err
}

func (db *DB) UpsertChannelsIfRevisions(channels []config.Channel, revisions map[string]int64) error {
	db.mu.Lock()
	defer db.mu.Unlock()
	tx, err := db.sql.Begin()
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	var maxSort int
	if err := tx.QueryRow(`SELECT COALESCE(MAX(sort_order), -1) FROM channels`).Scan(&maxSort); err != nil {
		return err
	}
	var insertStmt *sql.Stmt
	var updateStmt *sql.Stmt
	defer func() {
		if insertStmt != nil {
			_ = insertStmt.Close()
		}
		if updateStmt != nil {
			_ = updateStmt.Close()
		}
	}()
	now := time.Now().Unix()
	for _, ch := range channels {
		expected := revisions[ch.ID]
		if expected == 0 {
			if insertStmt == nil {
				insertStmt, err = prepareInsertChannelTx(tx)
				if err != nil {
					return err
				}
			}
			maxSort++
			if err := execInsertChannelStmt(insertStmt, ch, maxSort, now); err != nil {
				return ErrRevisionConflict
			}
			continue
		}
		if updateStmt == nil {
			updateStmt, err = tx.Prepare(`UPDATE channels SET
				title=?, group_name=?, logo_url=?, epg_id=?, epg_name=?, epg_source=?, upstream=?, path=?, source_url=?, ingress=?, disabled=?, on_demand=?, autostart=?,
				idle_timeout_sec=?, max_viewers=?, user_agent=?, headers_json=?, restart_on_failure=?,
				prefer_height=?, packager=?, preferred_audio_languages_json=?, selection_json=?, upgrade_insecure_redirects=?, resolver_id=?, revision=revision+1, updated_at=? WHERE id=? AND revision=?`)
			if err != nil {
				return err
			}
		}
		result, err := updateStmt.Exec(
			ch.Title, ch.Group, ch.LogoURL, ch.EPGID, ch.EPGName, ch.EPGSource, ch.Upstream, ch.Path, ch.SourceURL, ch.Ingress, boolInt(ch.Disabled),
			boolInt(ch.OnDemand), boolInt(ch.Autostart), ch.IdleTimeoutSec, ch.MaxViewers, ch.UserAgent,
			encodeHeaders(ch.Headers), boolInt(ch.RestartOnFailure), ch.PreferHeight,
			ch.Packager, encodeStrings(ch.PreferredAudioLanguages), encodeSelection(ch.Selection), boolInt(ch.UpgradeInsecureRedirects), ch.Resolver, now, ch.ID, expected)
		if err != nil {
			return err
		}
		if err := revisionResult(result); err != nil {
			return err
		}
	}
	if insertStmt != nil {
		_ = insertStmt.Close()
		insertStmt = nil
	}
	if updateStmt != nil {
		_ = updateStmt.Close()
		updateStmt = nil
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	db.channelSnap.Store(nil)
	return nil
}

func (db *DB) upsertChannel(ch config.Channel, expectedRevision int64) error {
	now := time.Now().Unix()
	if expectedRevision > 0 {
		result, err := db.sql.Exec(`UPDATE channels SET
			title=?, group_name=?, logo_url=?, epg_id=?, epg_name=?, epg_source=?, upstream=?, path=?, source_url=?, ingress=?, disabled=?, on_demand=?, autostart=?,
			idle_timeout_sec=?, max_viewers=?, user_agent=?, headers_json=?, restart_on_failure=?,
			prefer_height=?, packager=?, preferred_audio_languages_json=?, selection_json=?, upgrade_insecure_redirects=?, resolver_id=?, revision=revision+1, updated_at=?
			WHERE id=? AND revision=?`,
			ch.Title, ch.Group, ch.LogoURL, ch.EPGID, ch.EPGName, ch.EPGSource, ch.Upstream, ch.Path, ch.SourceURL, ch.Ingress,
			boolInt(ch.Disabled), boolInt(ch.OnDemand), boolInt(ch.Autostart),
			ch.IdleTimeoutSec, ch.MaxViewers, ch.UserAgent, encodeHeaders(ch.Headers),
			boolInt(ch.RestartOnFailure), ch.PreferHeight, ch.Packager, encodeStrings(ch.PreferredAudioLanguages), encodeSelection(ch.Selection),
			boolInt(ch.UpgradeInsecureRedirects), ch.Resolver, now, ch.ID, expectedRevision,
		)
		if err != nil {
			return err
		}
		return revisionResult(result)
	}
	var maxSort int
	_ = db.sql.QueryRow(`SELECT COALESCE(MAX(sort_order), -1) FROM channels`).Scan(&maxSort)
	_, err := db.sql.Exec(`INSERT INTO channels(
		id, title, group_name, logo_url, epg_id, epg_name, epg_source, upstream, path, source_url, ingress, disabled, on_demand, autostart,
		idle_timeout_sec, max_viewers, user_agent, headers_json, restart_on_failure, prefer_height, packager,
		preferred_audio_languages_json, selection_json, upgrade_insecure_redirects, resolver_id, sort_order, updated_at
	) VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)
	ON CONFLICT(id) DO UPDATE SET
		title=excluded.title, group_name=excluded.group_name, logo_url=excluded.logo_url,
		epg_id=excluded.epg_id, epg_name=excluded.epg_name, epg_source=excluded.epg_source,
		upstream=excluded.upstream, path=excluded.path, source_url=excluded.source_url, ingress=excluded.ingress,
		disabled=excluded.disabled, on_demand=excluded.on_demand, autostart=excluded.autostart,
		idle_timeout_sec=excluded.idle_timeout_sec, max_viewers=excluded.max_viewers,
		user_agent=excluded.user_agent, headers_json=excluded.headers_json,
		restart_on_failure=excluded.restart_on_failure, prefer_height=excluded.prefer_height,
		packager=excluded.packager, preferred_audio_languages_json=excluded.preferred_audio_languages_json,
		selection_json=excluded.selection_json, upgrade_insecure_redirects=excluded.upgrade_insecure_redirects,
		resolver_id=excluded.resolver_id,
		revision=channels.revision+1, updated_at=excluded.updated_at`,
		ch.ID, ch.Title, ch.Group, ch.LogoURL, ch.EPGID, ch.EPGName, ch.EPGSource, ch.Upstream, ch.Path, ch.SourceURL, ch.Ingress,
		boolInt(ch.Disabled), boolInt(ch.OnDemand), boolInt(ch.Autostart),
		ch.IdleTimeoutSec, ch.MaxViewers, ch.UserAgent, encodeHeaders(ch.Headers),
		boolInt(ch.RestartOnFailure), ch.PreferHeight, ch.Packager, encodeStrings(ch.PreferredAudioLanguages), encodeSelection(ch.Selection),
		boolInt(ch.UpgradeInsecureRedirects), ch.Resolver, maxSort+1, now,
	)
	return err
}

func revisionResult(result sql.Result) error {
	changed, err := result.RowsAffected()
	if err != nil {
		return err
	}
	if changed == 0 {
		return ErrRevisionConflict
	}
	return nil
}

func (db *DB) ReorderChannels(ids []string) error {
	db.mu.Lock()
	defer db.mu.Unlock()
	tx, err := db.sql.Begin()
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	stmt, err := tx.Prepare(`UPDATE channels SET sort_order = ?, revision = revision + 1, updated_at = ? WHERE id = ?`)
	if err != nil {
		return err
	}
	defer func() { _ = stmt.Close() }()
	now := time.Now().Unix()
	for i, id := range ids {
		id = strings.TrimSpace(id)
		if id == "" {
			continue
		}
		if _, err := stmt.Exec(i, now, id); err != nil {
			return err
		}
	}
	_ = stmt.Close()
	if err := tx.Commit(); err != nil {
		return err
	}
	db.channelSnap.Store(nil)
	return nil
}

func (db *DB) ReorderChannelsIfRevisions(ids []string, revisions map[string]int64) error {
	db.mu.Lock()
	defer db.mu.Unlock()
	tx, err := db.sql.Begin()
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	checkStmt, err := tx.Prepare(`SELECT revision FROM channels WHERE id = ?`)
	if err != nil {
		return err
	}
	defer func() { _ = checkStmt.Close() }()
	for _, id := range ids {
		expected := revisions[id]
		if expected == 0 {
			return ErrRevisionConflict
		}
		var current int64
		if err := checkStmt.QueryRow(id).Scan(&current); err != nil {
			return err
		}
		if current != expected {
			return ErrRevisionConflict
		}
	}
	_ = checkStmt.Close()
	updateStmt, err := tx.Prepare(`UPDATE channels SET sort_order=?, revision=revision+1, updated_at=? WHERE id=?`)
	if err != nil {
		return err
	}
	defer func() { _ = updateStmt.Close() }()
	now := time.Now().Unix()
	for i, id := range ids {
		if _, err := updateStmt.Exec(i, now, id); err != nil {
			return err
		}
	}
	_ = updateStmt.Close()
	if err := tx.Commit(); err != nil {
		return err
	}
	db.channelSnap.Store(nil)
	return nil
}

func (db *DB) DeleteChannel(id string) error {
	db.mu.Lock()
	defer db.mu.Unlock()
	_, err := db.sql.Exec(`DELETE FROM channels WHERE id = ?`, id)
	if err == nil {
		db.channelSnap.Store(nil)
	}
	return err
}

func (db *DB) DeleteChannelIfRevision(id string, expectedRevision int64) error {
	db.mu.Lock()
	defer db.mu.Unlock()
	result, err := db.sql.Exec(`DELETE FROM channels WHERE id = ? AND revision = ?`, id, expectedRevision)
	if err != nil {
		return err
	}
	if err := revisionResult(result); err != nil {
		return err
	}
	db.channelSnap.Store(nil)
	return nil
}

func (db *DB) SetAllChannelsDisabled(disabled bool) ([]string, error) {
	db.mu.Lock()
	defer db.mu.Unlock()
	tx, err := db.sql.Begin()
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback() }()
	rows, err := tx.Query(`SELECT id FROM channels WHERE disabled != ? ORDER BY sort_order, id`, boolInt(disabled))
	if err != nil {
		return nil, err
	}
	var ids []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			_ = rows.Close()
			return nil, err
		}
		ids = append(ids, id)
	}
	if err := errors.Join(rows.Err(), rows.Close()); err != nil {
		return nil, err
	}
	if len(ids) > 0 {
		if _, err := tx.Exec(`UPDATE channels SET disabled=?, revision=revision+1, updated_at=? WHERE disabled != ?`,
			boolInt(disabled), time.Now().Unix(), boolInt(disabled)); err != nil {
			return nil, err
		}
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	if len(ids) > 0 {
		db.channelSnap.Store(nil)
	}
	return ids, nil
}

type EPGSourceRow struct {
	ID        string `json:"id"`
	Name      string `json:"name,omitempty"`
	URL       string `json:"url,omitempty"`
	Timezone  string `json:"timezone,omitempty"`
	Proxy     string `json:"proxy"`
	Enabled   bool   `json:"enabled"`
	Deleted   bool   `json:"deleted,omitempty"`
	Revision  int64  `json:"revision"`
	UpdatedAt int64  `json:"updated_at"`
}

func (db *DB) ListEPGSources() ([]EPGSourceRow, error) {
	db.mu.Lock()
	defer db.mu.Unlock()
	rows, err := db.sql.Query(`SELECT id, name, url, timezone, proxy, enabled, deleted, revision, updated_at
		FROM epg_sources ORDER BY id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []EPGSourceRow{}
	for rows.Next() {
		var row EPGSourceRow
		var enabled, deleted int
		if err := rows.Scan(&row.ID, &row.Name, &row.URL, &row.Timezone, &row.Proxy, &enabled, &deleted, &row.Revision, &row.UpdatedAt); err != nil {
			return nil, err
		}
		row.Enabled = intBool(enabled)
		row.Deleted = intBool(deleted)
		out = append(out, row)
	}
	return out, rows.Err()
}

func (db *DB) UpsertEPGSource(row EPGSourceRow) error {
	db.mu.Lock()
	defer db.mu.Unlock()
	return db.upsertEPGSource(row, 0)
}

func (db *DB) UpsertEPGSourceIfRevision(row EPGSourceRow, expectedRevision int64) error {
	db.mu.Lock()
	defer db.mu.Unlock()
	return db.upsertEPGSource(row, expectedRevision)
}

func (db *DB) upsertEPGSource(row EPGSourceRow, expectedRevision int64) error {
	now := time.Now().Unix()
	if expectedRevision > 0 {
		result, err := db.sql.Exec(`UPDATE epg_sources SET name=?, url=?, timezone=?, proxy=?, enabled=?,
			deleted=?, revision=revision+1, updated_at=? WHERE id=? AND revision=?`,
			row.Name, row.URL, row.Timezone, row.Proxy, boolInt(row.Enabled), boolInt(row.Deleted), now, row.ID, expectedRevision)
		if err != nil {
			return err
		}
		return revisionResult(result)
	}
	_, err := db.sql.Exec(`INSERT INTO epg_sources(id, name, url, timezone, proxy, enabled, deleted, updated_at)
		VALUES (?,?,?,?,?,?,?,?)
		ON CONFLICT(id) DO UPDATE SET name=excluded.name, url=excluded.url, timezone=excluded.timezone,
		proxy=excluded.proxy, enabled=excluded.enabled, deleted=excluded.deleted, revision=epg_sources.revision+1,
		updated_at=excluded.updated_at`,
		row.ID, row.Name, row.URL, row.Timezone, row.Proxy, boolInt(row.Enabled), boolInt(row.Deleted), now)
	return err
}

func (db *DB) HideEPGSourceIfRevision(id string, expectedRevision int64) error {
	db.mu.Lock()
	defer db.mu.Unlock()
	now := time.Now().Unix()
	if expectedRevision > 0 {
		result, err := db.sql.Exec(`UPDATE epg_sources SET enabled=0, deleted=1,
			revision=revision+1, updated_at=? WHERE id=? AND revision=?`, now, id, expectedRevision)
		if err != nil {
			return err
		}
		return revisionResult(result)
	}
	result, err := db.sql.Exec(`INSERT INTO epg_sources(id, proxy, enabled, deleted, updated_at)
		VALUES (?, 'direct', 0, 1, ?) ON CONFLICT(id) DO NOTHING`, id, now)
	if err != nil {
		return err
	}
	return revisionResult(result)
}

func (db *DB) DeleteEPGSourceIfRevision(id string, expectedRevision int64) error {
	db.mu.Lock()
	defer db.mu.Unlock()
	result, err := db.sql.Exec(`DELETE FROM epg_sources WHERE id=? AND revision=?`, id, expectedRevision)
	if err != nil {
		return err
	}
	return revisionResult(result)
}

type AccessLogRow struct {
	ID          int64  `json:"id"`
	TokenID     string `json:"token_id"`
	TokenPrefix string `json:"token_prefix"`
	Path        string `json:"path"`
	ChannelID   string `json:"channel_id,omitempty"`
	Status      int    `json:"status"`
	Remote      string `json:"remote,omitempty"`
	CreatedAt   int64  `json:"created_at"`
}

const (
	logFlushInterval      = 50 * time.Millisecond
	logFlushBatchSize     = 64
	maxQueuedAuditLogs    = 2048
	unauthLogSoftCap      = 512
	maxRetainedQueueSlice = 1024
	accessLogSQLBatchSize = 32
	accessLogSQLCols      = 7
	insertAccessLogPrefix = `INSERT INTO access_logs(token_id, token_prefix, path, channel_id, status, remote, created_at) VALUES`
)

var batchInsertAccessLogSQL string

func init() {
	var b strings.Builder
	b.Grow(len(insertAccessLogPrefix) + accessLogSQLBatchSize*16)
	b.WriteString(insertAccessLogPrefix)
	for idx := range accessLogSQLBatchSize {
		if idx > 0 {
			b.WriteByte(',')
		}
		b.WriteString("(?,?,?,?,?,?,?)")
	}
	batchInsertAccessLogSQL = b.String()
}

func insertAccessLogSQLForCount(count int) string {
	return batchInsertAccessLogSQL[:len(insertAccessLogPrefix)+15+(count-1)*16]
}

func (db *DB) ensureLogFlusherLocked() {
	if db.logStarted {
		return
	}
	db.logSignal = make(chan struct{}, 1)
	db.logBatchReady = make(chan struct{}, 1)
	db.logStop = make(chan struct{})
	db.logDone = make(chan struct{})
	db.logStarted = true
	go db.runLogFlusher(db.logSignal, db.logBatchReady, db.logStop, db.logDone)
}

func (db *DB) hasQueuedLogs() bool {
	db.logMu.Lock()
	has := len(db.accessLogQueue)+len(db.adminLogQueue) > 0
	db.logMu.Unlock()
	return has
}

func (db *DB) runLogFlusher(signal, batchReady, stop <-chan struct{}, done chan<- struct{}) {
	defer close(done)
	timer := time.NewTimer(time.Hour)
	if !timer.Stop() {
		select {
		case <-timer.C:
		default:
		}
	}
	for {
		if !db.hasQueuedLogs() {
			select {
			case <-stop:
				return
			case <-batchReady:
				_ = db.flushLogs()
				continue
			case <-signal:
			}
		}
		timer.Reset(logFlushInterval)
		select {
		case <-stop:
			if !timer.Stop() {
				select {
				case <-timer.C:
				default:
				}
			}
			return
		case <-batchReady:
			if !timer.Stop() {
				select {
				case <-timer.C:
				default:
				}
			}
			_ = db.flushLogs()
		case <-timer.C:
			_ = db.flushLogs()
		}
	}
}

func (db *DB) flushLogs() error {
	db.mu.Lock()
	defer db.mu.Unlock()
	return db.flushLogsLocked()
}

func (db *DB) flushLogsLocked() error {
	db.logMu.Lock()
	accessBatch := db.accessLogQueue
	adminBatch := db.adminLogQueue
	if cap(db.accessLogSpare) <= maxRetainedQueueSlice {
		db.accessLogQueue = db.accessLogSpare[:0]
	} else {
		db.accessLogQueue = nil
	}
	db.accessLogSpare = nil
	if cap(db.adminLogSpare) <= maxRetainedQueueSlice {
		db.adminLogQueue = db.adminLogSpare[:0]
	} else {
		db.adminLogQueue = nil
	}
	db.adminLogSpare = nil
	db.logMu.Unlock()

	if len(accessBatch) == 0 && len(adminBatch) == 0 {
		return nil
	}
	defer func() {
		clear(accessBatch)
		clear(adminBatch)
		db.logMu.Lock()
		if db.accessLogSpare == nil && cap(accessBatch) <= maxRetainedQueueSlice {
			db.accessLogSpare = accessBatch[:0]
		}
		if db.adminLogSpare == nil && cap(adminBatch) <= maxRetainedQueueSlice {
			db.adminLogSpare = adminBatch[:0]
		}
		db.logMu.Unlock()
	}()

	tx, err := db.sql.Begin()
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()

	if len(accessBatch) > 0 {
		var args [accessLogSQLBatchSize * accessLogSQLCols]any
		var fullStmt *sql.Stmt
		for offset := 0; offset < len(accessBatch); offset += accessLogSQLBatchSize {
			chunk := accessBatch[offset:min(offset+accessLogSQLBatchSize, len(accessBatch))]
			for idx, row := range chunk {
				base := idx * accessLogSQLCols
				args[base+0] = row.TokenID
				args[base+1] = row.TokenPrefix
				args[base+2] = row.Path
				args[base+3] = row.ChannelID
				args[base+4] = row.Status
				args[base+5] = row.Remote
				args[base+6] = row.CreatedAt
			}
			if len(chunk) == accessLogSQLBatchSize {
				if fullStmt == nil {
					fullStmt, err = tx.Prepare(batchInsertAccessLogSQL)
					if err != nil {
						return err
					}
				}
				if _, err := fullStmt.Exec(args[:]...); err != nil {
					_ = fullStmt.Close()
					return err
				}
			} else {
				if _, err := tx.Exec(insertAccessLogSQLForCount(len(chunk)), args[:len(chunk)*accessLogSQLCols]...); err != nil {
					if fullStmt != nil {
						_ = fullStmt.Close()
					}
					return err
				}
			}
		}
		if fullStmt != nil {
			_ = fullStmt.Close()
		}
		_, _ = tx.Exec(`DELETE FROM access_logs WHERE id <= COALESCE((
			SELECT id FROM access_logs ORDER BY id DESC LIMIT 1 OFFSET 5000
		), 0)`)
	}

	if len(adminBatch) > 0 {
		stmt, err := tx.Prepare(`INSERT INTO admin_api_token_logs(
			token_id, token_prefix, method, path, required_scope, decision, reason, status,
			remote, user_agent, request_id, created_at
		) VALUES (?,?,?,?,?,?,?,?,?,?,?,?)`)
		if err != nil {
			return err
		}
		for _, row := range adminBatch {
			_, _ = stmt.Exec(row.TokenID, row.TokenPrefix, row.Method, row.Path,
				row.Scope, row.Decision, row.Reason, row.Status, row.Remote, row.UserAgent,
				row.RequestID, row.CreatedAt)
		}
		_ = stmt.Close()
		_, _ = tx.Exec(`DELETE FROM admin_api_token_logs WHERE id <= COALESCE((
			SELECT id FROM admin_api_token_logs ORDER BY id DESC LIMIT 1 OFFSET 5000
		), 0)`)
	}

	return tx.Commit()
}

func (db *DB) InsertAccessLog(row AccessLogRow) error {
	if row.CreatedAt == 0 {
		row.CreatedAt = time.Now().Unix()
	}
	db.logMu.Lock()
	if db.logClosed {
		db.logMu.Unlock()
		db.mu.Lock()
		defer db.mu.Unlock()
		_, err := db.sql.Exec(`INSERT INTO access_logs(token_id, token_prefix, path, channel_id, status, remote, created_at)
			VALUES (?,?,?,?,?,?,?)`,
			row.TokenID, row.TokenPrefix, row.Path, row.ChannelID, row.Status, row.Remote, row.CreatedAt,
		)
		return err
	}
	if len(db.accessLogQueue) >= maxQueuedAuditLogs ||
		(len(db.accessLogQueue) >= unauthLogSoftCap && row.TokenID == "") {
		db.logMu.Unlock()
		return nil
	}
	wasEmpty := len(db.accessLogQueue)+len(db.adminLogQueue) == 0
	db.accessLogQueue = append(db.accessLogQueue, row)
	total := len(db.accessLogQueue) + len(db.adminLogQueue)
	db.ensureLogFlusherLocked()
	signal := db.logSignal
	batchReady := db.logBatchReady
	db.logMu.Unlock()

	if total >= logFlushBatchSize {
		select {
		case batchReady <- struct{}{}:
		default:
		}
	} else if wasEmpty {
		select {
		case signal <- struct{}{}:
		default:
		}
	}
	return nil
}

func (db *DB) ListAccessLogs(limit int, tokenID string) ([]AccessLogRow, error) {
	db.mu.Lock()
	defer db.mu.Unlock()
	if err := db.flushLogsLocked(); err != nil {
		return nil, err
	}
	if limit <= 0 || limit > 500 {
		limit = 100
	}
	var rows *sql.Rows
	var err error
	if tokenID != "" {
		rows, err = db.sql.Query(`SELECT id, token_id, token_prefix, path, channel_id, status, remote, created_at
			FROM access_logs WHERE token_id = ? ORDER BY id DESC LIMIT ?`, tokenID, limit)
	} else {
		rows, err = db.sql.Query(`SELECT id, token_id, token_prefix, path, channel_id, status, remote, created_at
			FROM access_logs ORDER BY id DESC LIMIT ?`, limit)
	}
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []AccessLogRow
	for rows.Next() {
		var r AccessLogRow
		if err := rows.Scan(&r.ID, &r.TokenID, &r.TokenPrefix, &r.Path, &r.ChannelID, &r.Status, &r.Remote, &r.CreatedAt); err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

func (db *DB) DeleteAccessLogsBefore(cutoff int64) (int64, error) {
	db.mu.Lock()
	defer db.mu.Unlock()
	if err := db.flushLogsLocked(); err != nil {
		return 0, err
	}
	result, err := db.sql.Exec(`DELETE FROM access_logs WHERE created_at < ?`, cutoff)
	if err != nil {
		return 0, err
	}
	return result.RowsAffected()
}

func (db *DB) ClearAccessLogs() (int64, error) {
	db.mu.Lock()
	defer db.mu.Unlock()
	if err := db.flushLogsLocked(); err != nil {
		return 0, err
	}
	result, err := db.sql.Exec(`DELETE FROM access_logs`)
	if err != nil {
		return 0, err
	}
	return result.RowsAffected()
}

func fromHexByte(c byte) (byte, bool) {
	switch {
	case c >= '0' && c <= '9':
		return c - '0', true
	case c >= 'a' && c <= 'f':
		return c - 'a' + 10, true
	case c >= 'A' && c <= 'F':
		return c - 'A' + 10, true
	default:
		return 0, false
	}
}

func parseSHA256Hex(s string) ([32]byte, bool) {
	var out [32]byte
	if len(s) != 64 {
		return out, false
	}
	for i := range 32 {
		hi, ok1 := fromHexByte(s[i*2])
		lo, ok2 := fromHexByte(s[i*2+1])
		if !ok1 || !ok2 {
			return [32]byte{}, false
		}
		out[i] = (hi << 4) | lo
	}
	return out, true
}

type accessTokenEntry struct {
	row         AccessTokenRow
	lastUsedSec atomic.Int64
	lastTouchNs atomic.Int64
}

type accessTokenSnapshot struct {
	byID     map[string]*accessTokenEntry
	byHash   map[string]*accessTokenEntry
	byDigest map[[32]byte]*accessTokenEntry
	ordered  []*accessTokenEntry
}

func (db *DB) accessTokensSnapshot() (*accessTokenSnapshot, error) {
	if snap := db.accessTokenSnap.Load(); snap != nil {
		return snap, nil
	}
	db.mu.Lock()
	defer db.mu.Unlock()
	if snap := db.accessTokenSnap.Load(); snap != nil {
		return snap, nil
	}
	rows, err := db.sql.Query(`SELECT id, name, token_hash, token_prefix, scope_json, enabled, note, created_at, expires_at, last_used_at, revoked_at, revision, updated_at
		FROM access_tokens ORDER BY created_at DESC`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var ordered []*accessTokenEntry
	for rows.Next() {
		var r AccessTokenRow
		var en int
		if err := rows.Scan(&r.ID, &r.Name, &r.TokenHash, &r.Prefix, &r.ScopeJSON, &en, &r.Note, &r.CreatedAt, &r.ExpiresAt, &r.LastUsedAt, &r.RevokedAt, &r.Revision, &r.UpdatedAt); err != nil {
			return nil, err
		}
		r.Enabled = intBool(en)
		entry := &accessTokenEntry{row: r}
		entry.lastUsedSec.Store(r.LastUsedAt)
		if r.LastUsedAt > 0 {
			entry.lastTouchNs.Store(r.LastUsedAt * int64(time.Second))
		}
		ordered = append(ordered, entry)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	byID := make(map[string]*accessTokenEntry, len(ordered))
	byHash := make(map[string]*accessTokenEntry, len(ordered))
	byDigest := make(map[[32]byte]*accessTokenEntry, len(ordered))
	for _, entry := range ordered {
		byID[entry.row.ID] = entry
		byHash[entry.row.TokenHash] = entry
		if digest, ok := parseSHA256Hex(entry.row.TokenHash); ok {
			byDigest[digest] = entry
		}
	}
	snap := &accessTokenSnapshot{
		byID:     byID,
		byHash:   byHash,
		byDigest: byDigest,
		ordered:  ordered,
	}
	db.accessTokenSnap.Store(snap)
	return snap, nil
}

type AccessTokenRow struct {
	ID         string
	Name       string
	TokenHash  string
	Prefix     string
	ScopeJSON  string
	Enabled    bool
	Note       string
	CreatedAt  int64
	ExpiresAt  int64
	LastUsedAt int64
	RevokedAt  int64
	Revision   int64
	UpdatedAt  int64
}

func (db *DB) InsertAccessToken(row AccessTokenRow) error {
	db.mu.Lock()
	defer db.mu.Unlock()
	_, err := db.sql.Exec(`INSERT INTO access_tokens(
		id, name, token_hash, token_prefix, scope_json, enabled, note, created_at, expires_at, last_used_at, revoked_at, updated_at
	) VALUES (?,?,?,?,?,?,?,?,?,?,?,?)`,
		row.ID, row.Name, row.TokenHash, row.Prefix, row.ScopeJSON, boolInt(row.Enabled), row.Note,
		row.CreatedAt, row.ExpiresAt, row.LastUsedAt, row.RevokedAt, nonzeroTime(row.UpdatedAt, row.CreatedAt),
	)
	if err == nil {
		db.accessTokenSnap.Store(nil)
	}
	return err
}

func (db *DB) ListAccessTokens() ([]AccessTokenRow, error) {
	snap, err := db.accessTokensSnapshot()
	if err != nil {
		return nil, err
	}
	if len(snap.ordered) == 0 {
		return nil, nil
	}
	out := make([]AccessTokenRow, len(snap.ordered))
	for i, entry := range snap.ordered {
		row := entry.row
		row.LastUsedAt = entry.lastUsedSec.Load()
		out[i] = row
	}
	return out, nil
}

func (db *DB) GetAccessTokenByHash(hash string) (AccessTokenRow, bool, error) {
	snap, err := db.accessTokensSnapshot()
	if err != nil {
		return AccessTokenRow{}, false, err
	}
	entry, ok := snap.byHash[hash]
	if !ok {
		return AccessTokenRow{}, false, nil
	}
	row := entry.row
	row.LastUsedAt = entry.lastUsedSec.Load()
	return row, true, nil
}

func (db *DB) GetAccessTokenByDigest(digest [32]byte) (AccessTokenRow, bool, error) {
	snap, err := db.accessTokensSnapshot()
	if err != nil {
		return AccessTokenRow{}, false, err
	}
	entry, ok := snap.byDigest[digest]
	if !ok {
		return AccessTokenRow{}, false, nil
	}
	row := entry.row
	row.LastUsedAt = entry.lastUsedSec.Load()
	return row, true, nil
}

func (db *DB) TouchAccessToken(id string) error {
	snap, err := db.accessTokensSnapshot()
	if err != nil {
		return err
	}
	entry, ok := snap.byID[id]
	if !ok {
		return nil
	}
	now := time.Now()
	nowNs := now.UnixNano()
	if touchedNs := entry.lastTouchNs.Load(); touchedNs != 0 && nowNs-touchedNs < int64(accessTokenTouchInterval) {
		return nil
	}
	nowSec := now.Unix()
	cutoffSec := now.Add(-accessTokenTouchInterval).Unix()
	if entry.lastUsedSec.Load() >= cutoffSec {
		entry.lastTouchNs.Store(nowNs)
		return nil
	}
	db.mu.Lock()
	defer db.mu.Unlock()
	if touchedNs := entry.lastTouchNs.Load(); touchedNs != 0 && nowNs-touchedNs < int64(accessTokenTouchInterval) {
		return nil
	}
	_, err = db.sql.Exec(`UPDATE access_tokens SET last_used_at = ? WHERE id = ? AND last_used_at < ?`,
		nowSec, id, cutoffSec)
	if err != nil {
		return err
	}
	entry.lastUsedSec.Store(nowSec)
	entry.lastTouchNs.Store(nowNs)
	if current := db.accessTokenSnap.Load(); current != nil && current != snap {
		if curEntry, ok := current.byID[id]; ok {
			curEntry.lastUsedSec.Store(nowSec)
			curEntry.lastTouchNs.Store(nowNs)
		}
	}
	return nil
}

func (db *DB) RevokeAccessToken(id string) error {
	db.mu.Lock()
	defer db.mu.Unlock()
	err := db.revokeAccessToken(id, 0)
	if err == nil {
		db.accessTokenSnap.Store(nil)
	}
	return err
}

func (db *DB) RevokeAccessTokenIfRevision(id string, expectedRevision int64) error {
	db.mu.Lock()
	defer db.mu.Unlock()
	err := db.revokeAccessToken(id, expectedRevision)
	if err == nil {
		db.accessTokenSnap.Store(nil)
	}
	return err
}

func (db *DB) revokeAccessToken(id string, expectedRevision int64) error {
	now := time.Now().Unix()
	if expectedRevision > 0 {
		result, err := db.sql.Exec(`UPDATE access_tokens SET revoked_at=?, enabled=0, revision=revision+1, updated_at=?
			WHERE id=? AND revision=? AND revoked_at=0`, now, now, id, expectedRevision)
		if err != nil {
			return err
		}
		return revisionResult(result)
	}
	_, err := db.sql.Exec(`UPDATE access_tokens SET revoked_at=?, enabled=0, revision=revision+1, updated_at=?
		WHERE id=? AND revoked_at=0`, now, now, id)
	return err
}

func (db *DB) DeleteAccessToken(id string) error {
	db.mu.Lock()
	defer db.mu.Unlock()
	_, err := db.sql.Exec(`DELETE FROM access_tokens WHERE id = ?`, id)
	if err == nil {
		db.accessTokenSnap.Store(nil)
	}
	return err
}

func (db *DB) DeleteAccessTokenIfRevision(id string, expectedRevision int64) error {
	db.mu.Lock()
	defer db.mu.Unlock()
	result, err := db.sql.Exec(`DELETE FROM access_tokens WHERE id = ? AND revision = ?`, id, expectedRevision)
	if err != nil {
		return err
	}
	if err := revisionResult(result); err != nil {
		return err
	}
	db.accessTokenSnap.Store(nil)
	return nil
}

type adminTokenEntry struct {
	row         AdminAPITokenRow
	lastUsedSec atomic.Int64
	lastTouchNs atomic.Int64
}

type adminTokenSnapshot struct {
	byID     map[string]*adminTokenEntry
	byHash   map[string]*adminTokenEntry
	byDigest map[[32]byte]*adminTokenEntry
	ordered  []*adminTokenEntry
}

func (db *DB) adminTokensSnapshot() (*adminTokenSnapshot, error) {
	if snap := db.adminTokenSnap.Load(); snap != nil {
		return snap, nil
	}
	db.mu.Lock()
	defer db.mu.Unlock()
	if snap := db.adminTokenSnap.Load(); snap != nil {
		return snap, nil
	}
	rows, err := db.sql.Query(`SELECT id, name, token_hash, token_prefix, scopes_json, enabled,
		note, created_by, created_at, expires_at, last_used_at, revoked_at, revision, updated_at
		FROM admin_api_tokens ORDER BY created_at DESC, id DESC`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var ordered []*adminTokenEntry
	for rows.Next() {
		r, err := scanAdminAPIToken(rows)
		if err != nil {
			return nil, err
		}
		entry := &adminTokenEntry{row: r}
		entry.lastUsedSec.Store(r.LastUsedAt)
		if r.LastUsedAt > 0 {
			entry.lastTouchNs.Store(r.LastUsedAt * int64(time.Second))
		}
		ordered = append(ordered, entry)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	byID := make(map[string]*adminTokenEntry, len(ordered))
	byHash := make(map[string]*adminTokenEntry, len(ordered))
	byDigest := make(map[[32]byte]*adminTokenEntry, len(ordered))
	for _, entry := range ordered {
		byID[entry.row.ID] = entry
		byHash[entry.row.TokenHash] = entry
		if digest, ok := parseSHA256Hex(entry.row.TokenHash); ok {
			byDigest[digest] = entry
		}
	}
	snap := &adminTokenSnapshot{
		byID:     byID,
		byHash:   byHash,
		byDigest: byDigest,
		ordered:  ordered,
	}
	db.adminTokenSnap.Store(snap)
	return snap, nil
}

type AdminAPITokenRow struct {
	ID         string `json:"id"`
	Name       string `json:"name"`
	TokenHash  string `json:"-"`
	Prefix     string `json:"token_prefix"`
	ScopeJSON  string `json:"-"`
	Enabled    bool   `json:"enabled"`
	Note       string `json:"note,omitempty"`
	CreatedBy  string `json:"created_by,omitempty"`
	CreatedAt  int64  `json:"created_at"`
	ExpiresAt  int64  `json:"expires_at,omitempty"`
	LastUsedAt int64  `json:"last_used_at,omitempty"`
	RevokedAt  int64  `json:"revoked_at,omitempty"`
	Revision   int64  `json:"revision"`
	UpdatedAt  int64  `json:"updated_at"`
}

func (db *DB) InsertAdminAPIToken(row AdminAPITokenRow) error {
	db.mu.Lock()
	defer db.mu.Unlock()
	_, err := db.sql.Exec(`INSERT INTO admin_api_tokens(
		id, name, token_hash, token_prefix, scopes_json, enabled, note, created_by,
		created_at, expires_at, last_used_at, revoked_at, revision, updated_at
	) VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?,?)`,
		row.ID, row.Name, row.TokenHash, row.Prefix, row.ScopeJSON, boolInt(row.Enabled),
		row.Note, row.CreatedBy, row.CreatedAt, row.ExpiresAt, row.LastUsedAt, row.RevokedAt,
		nonzeroRevision(row.Revision), nonzeroTime(row.UpdatedAt, row.CreatedAt),
	)
	if err == nil {
		db.adminTokenSnap.Store(nil)
	}
	return err
}

func (db *DB) ListAdminAPITokens() ([]AdminAPITokenRow, error) {
	snap, err := db.adminTokensSnapshot()
	if err != nil {
		return nil, err
	}
	out := make([]AdminAPITokenRow, len(snap.ordered))
	for i, entry := range snap.ordered {
		row := entry.row
		row.LastUsedAt = entry.lastUsedSec.Load()
		out[i] = row
	}
	return out, nil
}

func (db *DB) GetAdminAPITokenByHash(hash string) (AdminAPITokenRow, bool, error) {
	snap, err := db.adminTokensSnapshot()
	if err != nil {
		return AdminAPITokenRow{}, false, err
	}
	entry, ok := snap.byHash[hash]
	if !ok {
		return AdminAPITokenRow{}, false, nil
	}
	row := entry.row
	row.LastUsedAt = entry.lastUsedSec.Load()
	return row, true, nil
}

func (db *DB) GetAdminAPITokenByDigest(digest [32]byte) (AdminAPITokenRow, bool, error) {
	snap, err := db.adminTokensSnapshot()
	if err != nil {
		return AdminAPITokenRow{}, false, err
	}
	entry, ok := snap.byDigest[digest]
	if !ok {
		return AdminAPITokenRow{}, false, nil
	}
	row := entry.row
	row.LastUsedAt = entry.lastUsedSec.Load()
	return row, true, nil
}

func (db *DB) GetAdminAPITokenByID(id string) (AdminAPITokenRow, bool, error) {
	snap, err := db.adminTokensSnapshot()
	if err != nil {
		return AdminAPITokenRow{}, false, err
	}
	entry, ok := snap.byID[id]
	if !ok {
		return AdminAPITokenRow{}, false, nil
	}
	row := entry.row
	row.LastUsedAt = entry.lastUsedSec.Load()
	return row, true, nil
}

func scanAdminAPIToken(row interface{ Scan(...any) error }) (AdminAPITokenRow, error) {
	var token AdminAPITokenRow
	var enabled int
	err := row.Scan(
		&token.ID, &token.Name, &token.TokenHash, &token.Prefix, &token.ScopeJSON, &enabled,
		&token.Note, &token.CreatedBy, &token.CreatedAt, &token.ExpiresAt, &token.LastUsedAt,
		&token.RevokedAt, &token.Revision, &token.UpdatedAt,
	)
	token.Enabled = intBool(enabled)
	return token, err
}

func (db *DB) UpdateAdminAPIToken(row AdminAPITokenRow, expectedRevision int64) error {
	db.mu.Lock()
	defer db.mu.Unlock()
	if expectedRevision <= 0 {
		return ErrRevisionConflict
	}
	result, err := db.sql.Exec(`UPDATE admin_api_tokens SET name=?, scopes_json=?, enabled=?,
		note=?, expires_at=?, revision=revision+1, updated_at=?
		WHERE id=? AND revision=? AND revoked_at=0`, row.Name, row.ScopeJSON, boolInt(row.Enabled),
		row.Note, row.ExpiresAt, time.Now().Unix(), row.ID, expectedRevision)
	if err != nil {
		return err
	}
	if err := revisionResult(result); err != nil {
		return err
	}
	db.adminTokenSnap.Store(nil)
	return nil
}

func (db *DB) RotateAdminAPIToken(id, tokenHash, tokenPrefix string, expectedRevision int64) error {
	db.mu.Lock()
	defer db.mu.Unlock()
	if expectedRevision <= 0 {
		return ErrRevisionConflict
	}
	result, err := db.sql.Exec(`UPDATE admin_api_tokens SET token_hash=?, token_prefix=?,
		last_used_at=0, revision=revision+1, updated_at=? WHERE id=? AND revision=? AND
		enabled=1 AND revoked_at=0`, tokenHash, tokenPrefix, time.Now().Unix(), id, expectedRevision)
	if err != nil {
		return err
	}
	if err := revisionResult(result); err != nil {
		return err
	}
	db.adminTokenSnap.Store(nil)
	return nil
}

func (db *DB) TouchAdminAPIToken(id string) error {
	snap, err := db.adminTokensSnapshot()
	if err != nil {
		return err
	}
	entry, ok := snap.byID[id]
	if !ok {
		return nil
	}
	now := time.Now()
	nowNs := now.UnixNano()
	if touchedNs := entry.lastTouchNs.Load(); touchedNs != 0 && nowNs-touchedNs < int64(accessTokenTouchInterval) {
		return nil
	}
	nowSec := now.Unix()
	cutoffSec := now.Add(-accessTokenTouchInterval).Unix()
	if entry.lastUsedSec.Load() >= cutoffSec {
		entry.lastTouchNs.Store(nowNs)
		return nil
	}
	db.mu.Lock()
	defer db.mu.Unlock()
	if touchedNs := entry.lastTouchNs.Load(); touchedNs != 0 && nowNs-touchedNs < int64(accessTokenTouchInterval) {
		return nil
	}
	_, err = db.sql.Exec(`UPDATE admin_api_tokens SET last_used_at=? WHERE id=? AND last_used_at<?`,
		nowSec, id, cutoffSec)
	if err != nil {
		return err
	}
	entry.lastUsedSec.Store(nowSec)
	entry.lastTouchNs.Store(nowNs)
	if current := db.adminTokenSnap.Load(); current != nil && current != snap {
		if curEntry, ok := current.byID[id]; ok {
			curEntry.lastUsedSec.Store(nowSec)
			curEntry.lastTouchNs.Store(nowNs)
		}
	}
	return nil
}

func (db *DB) RevokeAdminAPIToken(id string, expectedRevision int64) error {
	db.mu.Lock()
	defer db.mu.Unlock()
	if expectedRevision <= 0 {
		return ErrRevisionConflict
	}
	now := time.Now().Unix()
	result, err := db.sql.Exec(`UPDATE admin_api_tokens SET enabled=0, revoked_at=?,
		revision=revision+1, updated_at=? WHERE id=? AND revision=? AND revoked_at=0`,
		now, now, id, expectedRevision)
	if err != nil {
		return err
	}
	if err := revisionResult(result); err != nil {
		return err
	}
	db.adminTokenSnap.Store(nil)
	return nil
}

func (db *DB) DeleteAdminAPIToken(id string, expectedRevision int64) error {
	db.mu.Lock()
	defer db.mu.Unlock()
	if err := db.flushLogsLocked(); err != nil {
		return err
	}
	if expectedRevision <= 0 {
		return ErrRevisionConflict
	}
	result, err := db.sql.Exec(`DELETE FROM admin_api_tokens WHERE id=? AND revision=?`, id, expectedRevision)
	if err != nil {
		return err
	}
	if err := revisionResult(result); err != nil {
		return err
	}
	db.adminTokenSnap.Store(nil)
	return nil
}

type AdminAPITokenLogRow struct {
	ID          int64  `json:"id"`
	TokenID     string `json:"token_id"`
	TokenPrefix string `json:"token_prefix"`
	Method      string `json:"method"`
	Path        string `json:"path"`
	Scope       string `json:"required_scope"`
	Decision    string `json:"decision"`
	Reason      string `json:"reason,omitempty"`
	Status      int    `json:"status"`
	Remote      string `json:"remote,omitempty"`
	UserAgent   string `json:"user_agent,omitempty"`
	RequestID   string `json:"request_id,omitempty"`
	CreatedAt   int64  `json:"created_at"`
}

func (db *DB) InsertAdminAPITokenLog(row AdminAPITokenLogRow) error {
	if row.CreatedAt == 0 {
		row.CreatedAt = time.Now().Unix()
	}
	db.logMu.Lock()
	if db.logClosed {
		db.logMu.Unlock()
		db.mu.Lock()
		defer db.mu.Unlock()
		_, err := db.sql.Exec(`INSERT INTO admin_api_token_logs(
			token_id, token_prefix, method, path, required_scope, decision, reason, status,
			remote, user_agent, request_id, created_at
		) VALUES (?,?,?,?,?,?,?,?,?,?,?,?)`, row.TokenID, row.TokenPrefix, row.Method, row.Path,
			row.Scope, row.Decision, row.Reason, row.Status, row.Remote, row.UserAgent,
			row.RequestID, row.CreatedAt)
		return err
	}
	if len(db.adminLogQueue) >= maxQueuedAuditLogs ||
		(len(db.adminLogQueue) >= unauthLogSoftCap && row.TokenID == "") {
		db.logMu.Unlock()
		return nil
	}
	wasEmpty := len(db.accessLogQueue)+len(db.adminLogQueue) == 0
	db.adminLogQueue = append(db.adminLogQueue, row)
	total := len(db.accessLogQueue) + len(db.adminLogQueue)
	db.ensureLogFlusherLocked()
	signal := db.logSignal
	batchReady := db.logBatchReady
	db.logMu.Unlock()

	if total >= logFlushBatchSize {
		select {
		case batchReady <- struct{}{}:
		default:
		}
	} else if wasEmpty {
		select {
		case signal <- struct{}{}:
		default:
		}
	}
	return nil
}

func (db *DB) ListAdminAPITokenLogs(limit int) ([]AdminAPITokenLogRow, error) {
	db.mu.Lock()
	defer db.mu.Unlock()
	if err := db.flushLogsLocked(); err != nil {
		return nil, err
	}
	if limit <= 0 || limit > 500 {
		limit = 100
	}
	rows, err := db.sql.Query(`SELECT id, COALESCE(token_id, ''), token_prefix, method, path,
		required_scope, decision, reason, status, remote, user_agent, request_id, created_at
		FROM admin_api_token_logs ORDER BY id DESC LIMIT ?`, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []AdminAPITokenLogRow{}
	for rows.Next() {
		var row AdminAPITokenLogRow
		if err := rows.Scan(&row.ID, &row.TokenID, &row.TokenPrefix, &row.Method,
			&row.Path, &row.Scope, &row.Decision, &row.Reason, &row.Status, &row.Remote,
			&row.UserAgent, &row.RequestID, &row.CreatedAt); err != nil {
			return nil, err
		}
		out = append(out, row)
	}
	return out, rows.Err()
}

func nonzeroRevision(value int64) int64 {
	if value > 0 {
		return value
	}
	return 1
}

type settingSnapshot struct {
	byKey map[string]SettingRow
}

func (db *DB) settingsSnapshot() (*settingSnapshot, error) {
	if snap := db.settingSnap.Load(); snap != nil {
		return snap, nil
	}
	db.mu.Lock()
	defer db.mu.Unlock()
	if snap := db.settingSnap.Load(); snap != nil {
		return snap, nil
	}
	rows, err := db.sql.Query(`SELECT key, value, revision, updated_at FROM settings`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	byKey := make(map[string]SettingRow)
	for rows.Next() {
		var row SettingRow
		if err := rows.Scan(&row.Key, &row.Value, &row.Revision, &row.UpdatedAt); err != nil {
			return nil, err
		}
		byKey[row.Key] = row
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	snap := &settingSnapshot{byKey: byKey}
	db.settingSnap.Store(snap)
	return snap, nil
}

func (db *DB) GetSetting(key string) (string, bool, error) {
	row, ok, err := db.GetSettingRow(key)
	return row.Value, ok, err
}

type SettingRow struct {
	Key       string `json:"key"`
	Value     string `json:"value"`
	Revision  int64  `json:"revision"`
	UpdatedAt int64  `json:"updated_at"`
}

func (db *DB) GetSettingRow(key string) (SettingRow, bool, error) {
	snap, err := db.settingsSnapshot()
	if err != nil {
		return SettingRow{}, false, err
	}
	row, ok := snap.byKey[key]
	if !ok {
		return SettingRow{}, false, nil
	}
	return row, true, nil
}

func (db *DB) SetSetting(key, value string) error {
	db.mu.Lock()
	defer db.mu.Unlock()
	err := db.setSetting(key, value, 0)
	if err == nil {
		db.settingSnap.Store(nil)
	}
	return err
}

func (db *DB) SetSettingIfRevision(key, value string, expectedRevision int64) error {
	db.mu.Lock()
	defer db.mu.Unlock()
	err := db.setSetting(key, value, expectedRevision)
	if err == nil {
		db.settingSnap.Store(nil)
	}
	return err
}

func (db *DB) setSetting(key, value string, expectedRevision int64) error {
	now := time.Now().Unix()
	if expectedRevision > 0 {
		result, err := db.sql.Exec(`UPDATE settings SET value=?, revision=revision+1, updated_at=?
			WHERE key=? AND revision=?`, value, now, key, expectedRevision)
		if err != nil {
			return err
		}
		return revisionResult(result)
	}
	_, err := db.sql.Exec(`INSERT INTO settings(key, value, updated_at) VALUES (?,?,?)
		ON CONFLICT(key) DO UPDATE SET value=excluded.value, revision=settings.revision+1,
		updated_at=excluded.updated_at`, key, value, now)
	return err
}

func (db *DB) ReplaceRuntimeSettings(publicBaseURL, retentionDays string, tlsEnabled bool, expectedRevision int64) error {
	db.mu.Lock()
	defer db.mu.Unlock()
	tx, err := db.sql.Begin()
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	now := time.Now().Unix()
	result, err := tx.Exec(`UPDATE settings SET revision=revision+1, updated_at=?
		WHERE key='runtime_settings_revision' AND revision=?`, now, expectedRevision)
	if err != nil {
		return err
	}
	if err := revisionResult(result); err != nil {
		return err
	}
	for key, value := range map[string]string{
		"public_base_url":           publicBaseURL,
		"access_log_retention_days": retentionDays,
		"tls_enabled":               strconv.FormatBool(tlsEnabled),
	} {
		if _, err := tx.Exec(`INSERT INTO settings(key, value, updated_at) VALUES (?,?,?)
			ON CONFLICT(key) DO UPDATE SET value=excluded.value, revision=settings.revision+1,
			updated_at=excluded.updated_at`, key, value, now); err != nil {
			return err
		}
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	db.settingSnap.Store(nil)
	return nil
}

func (db *DB) ListSettings() (map[string]string, error) {
	snap, err := db.settingsSnapshot()
	if err != nil {
		return nil, err
	}
	out := make(map[string]string, len(snap.byKey))
	for k, row := range snap.byKey {
		out[k] = row.Value
	}
	return out, nil
}

type ResolverProfileRow struct {
	Profile   config.ResolverProfile
	Revision  int64
	UpdatedAt int64
}

func (db *DB) seedResolvers(cfg config.File) error {
	db.mu.Lock()
	defer db.mu.Unlock()
	tx, err := db.sql.Begin()
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	now := time.Now().Unix()
	if cfg.Packager.KeyResolver != "" {
		if _, err := tx.Exec(`INSERT OR IGNORE INTO settings(key, value, updated_at) VALUES ('default_key_resolver', ?, ?)`, cfg.Packager.KeyResolver, now); err != nil {
			return err
		}
		if _, err := tx.Exec(`UPDATE settings SET value=?, revision=revision+1, updated_at=? WHERE key='default_key_resolver' AND value<>?`,
			cfg.Packager.KeyResolver, now, cfg.Packager.KeyResolver); err != nil {
			return err
		}
	}
	for _, r := range cfg.Resolvers {
		r = config.NormalizeResolverProfile(r)
		if r.ID == "" {
			continue
		}
		headersJSON := encodeHeaders(r.Headers)
		if _, err := tx.Exec(`INSERT INTO resolver_profiles(
			id, name, source_url, key_url, proxy, headers_json, timeout_ms, disabled, updated_at
		) VALUES (?,?,?,?,?,?,?,?,?)
		ON CONFLICT(id) DO UPDATE SET
			name=excluded.name, source_url=excluded.source_url, key_url=excluded.key_url,
			proxy=excluded.proxy, headers_json=excluded.headers_json, timeout_ms=excluded.timeout_ms,
			disabled=excluded.disabled, revision=resolver_profiles.revision+1, updated_at=excluded.updated_at
		WHERE resolver_profiles.name<>excluded.name OR resolver_profiles.source_url<>excluded.source_url
			OR resolver_profiles.key_url<>excluded.key_url OR resolver_profiles.proxy<>excluded.proxy
			OR resolver_profiles.headers_json<>excluded.headers_json OR resolver_profiles.timeout_ms<>excluded.timeout_ms
			OR resolver_profiles.disabled<>excluded.disabled`,
			r.ID, r.Name, r.SourceURL, r.KeyURL, r.Proxy, headersJSON, r.TimeoutMS, boolInt(r.Disabled), now); err != nil {
			return err
		}
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	db.settingSnap.Store(nil)
	return nil
}

func (db *DB) ListResolverProfileRows() ([]ResolverProfileRow, error) {
	db.mu.Lock()
	defer db.mu.Unlock()
	rows, err := db.sql.Query(`SELECT id, name, source_url, key_url, proxy, headers_json, timeout_ms, disabled, revision, updated_at
		FROM resolver_profiles ORDER BY id ASC`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []ResolverProfileRow
	for rows.Next() {
		var r config.ResolverProfile
		var headers string
		var disabled int
		var rev, updated int64
		if err := rows.Scan(&r.ID, &r.Name, &r.SourceURL, &r.KeyURL, &r.Proxy, &headers, &r.TimeoutMS, &disabled, &rev, &updated); err != nil {
			return nil, err
		}
		r.Disabled = intBool(disabled)
		r.Headers = decodeHeaders(headers)
		r = config.NormalizeResolverProfile(r)
		out = append(out, ResolverProfileRow{Profile: r, Revision: rev, UpdatedAt: updated})
	}
	return out, rows.Err()
}

func (db *DB) ListResolverProfiles() ([]config.ResolverProfile, error) {
	rows, err := db.ListResolverProfileRows()
	if err != nil {
		return nil, err
	}
	out := make([]config.ResolverProfile, len(rows))
	for i, r := range rows {
		out[i] = r.Profile
	}
	return out, nil
}

func (db *DB) GetResolverProfileRow(id string) (ResolverProfileRow, bool, error) {
	db.mu.Lock()
	defer db.mu.Unlock()
	var r config.ResolverProfile
	var headers string
	var disabled int
	var rev, updated int64
	err := db.sql.QueryRow(`SELECT id, name, source_url, key_url, proxy, headers_json, timeout_ms, disabled, revision, updated_at
		FROM resolver_profiles WHERE id=?`, id).Scan(
		&r.ID, &r.Name, &r.SourceURL, &r.KeyURL, &r.Proxy, &headers, &r.TimeoutMS, &disabled, &rev, &updated,
	)
	if errors.Is(err, sql.ErrNoRows) {
		return ResolverProfileRow{}, false, nil
	}
	if err != nil {
		return ResolverProfileRow{}, false, err
	}
	r.Disabled = intBool(disabled)
	r.Headers = decodeHeaders(headers)
	r = config.NormalizeResolverProfile(r)
	return ResolverProfileRow{Profile: r, Revision: rev, UpdatedAt: updated}, true, nil
}

func (db *DB) UpsertResolverProfile(p config.ResolverProfile, expectedRevision int64) (ResolverProfileRow, error) {
	p = config.NormalizeResolverProfile(p)
	if err := config.ValidateResolverProfile(p); err != nil {
		return ResolverProfileRow{}, err
	}
	db.mu.Lock()
	defer db.mu.Unlock()
	now := time.Now().Unix()
	headersJSON := encodeHeaders(p.Headers)
	if expectedRevision > 0 {
		result, err := db.sql.Exec(`UPDATE resolver_profiles SET
			name=?, source_url=?, key_url=?, proxy=?, headers_json=?, timeout_ms=?, disabled=?,
			revision=revision+1, updated_at=? WHERE id=? AND revision=?`,
			p.Name, p.SourceURL, p.KeyURL, p.Proxy, headersJSON, p.TimeoutMS, boolInt(p.Disabled), now, p.ID, expectedRevision)
		if err != nil {
			return ResolverProfileRow{}, err
		}
		if err := revisionResult(result); err != nil {
			return ResolverProfileRow{}, err
		}
	} else {
		_, err := db.sql.Exec(`INSERT INTO resolver_profiles(
			id, name, source_url, key_url, proxy, headers_json, timeout_ms, disabled, updated_at
		) VALUES (?,?,?,?,?,?,?,?,?)
		ON CONFLICT(id) DO UPDATE SET
			name=excluded.name, source_url=excluded.source_url, key_url=excluded.key_url,
			proxy=excluded.proxy, headers_json=excluded.headers_json, timeout_ms=excluded.timeout_ms,
			disabled=excluded.disabled, revision=resolver_profiles.revision+1, updated_at=excluded.updated_at`,
			p.ID, p.Name, p.SourceURL, p.KeyURL, p.Proxy, headersJSON, p.TimeoutMS, boolInt(p.Disabled), now)
		if err != nil {
			return ResolverProfileRow{}, err
		}
	}
	var rev, updated int64
	if err := db.sql.QueryRow(`SELECT revision, updated_at FROM resolver_profiles WHERE id=?`, p.ID).Scan(&rev, &updated); err != nil {
		return ResolverProfileRow{}, err
	}
	return ResolverProfileRow{Profile: p, Revision: rev, UpdatedAt: updated}, nil
}

func (db *DB) DeleteResolverProfile(id string, expectedRevision int64) error {
	db.mu.Lock()
	defer db.mu.Unlock()
	var used int
	if err := db.sql.QueryRow(`SELECT COUNT(1) FROM channels WHERE resolver_id=?`, id).Scan(&used); err != nil {
		return err
	}
	if used > 0 {
		return fmt.Errorf("resolver %q is referenced by %d channel(s)", id, used)
	}
	var result sql.Result
	var err error
	if expectedRevision > 0 {
		result, err = db.sql.Exec(`DELETE FROM resolver_profiles WHERE id=? AND revision=?`, id, expectedRevision)
	} else {
		result, err = db.sql.Exec(`DELETE FROM resolver_profiles WHERE id=?`, id)
	}
	if err != nil {
		return err
	}
	return revisionResult(result)
}

func ValidateChannel(ch config.Channel, upstreams []config.Upstream, hasKeySource bool) error {
	if err := config.ValidateChannelID(ch.ID); err != nil {
		return fmt.Errorf("id: %w", err)
	}
	if ch.SourceURL != "" {
		if err := config.ValidateSourceURL(ch.SourceURL); err != nil {
			return fmt.Errorf("source_url: %w", err)
		}
	} else {
		if ch.Upstream == "" {
			return fmt.Errorf("upstream required")
		}
		found := false
		for _, u := range upstreams {
			if u.ID == ch.Upstream {
				found = true
				break
			}
		}
		if !found {
			return fmt.Errorf("unknown upstream %q", ch.Upstream)
		}
		if ch.Path == "" {
			return fmt.Errorf("path required")
		}
	}
	ch.Ingress = strings.ToLower(ch.Ingress)
	if ch.Ingress != "hls" && ch.Ingress != "dash" {
		return fmt.Errorf("ingress must be hls or dash")
	}
	if ch.Ingress == "dash" && !ch.Disabled && !hasKeySource {
		return fmt.Errorf("dash requires packager.keys_file, a key resolver, or packager.allow_clear_dash")
	}
	if err := config.ValidateTrackSelection(ch.Selection); err != nil {
		return fmt.Errorf("selection: %w", err)
	}
	if err := config.ValidateEngineSelection(ch.Packager, ch.Selection); err != nil {
		return fmt.Errorf("selection: %w", err)
	}
	return nil
}
