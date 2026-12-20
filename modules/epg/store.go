package epg

import (
	"bytes"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	_ "modernc.org/sqlite"
)

const storeSchemaVersion = 1

// Bump when ingestion or name normalisation changes so stored rows are rebuilt.
const ingestVersion = "1"

const storeFileName = "epg.db"

type Store struct {
	sql                *sql.DB
	path               string
	mu                 sync.RWMutex
	stmtChannelByID    *sql.Stmt
	stmtChannelsByName *sql.Stmt
	stmtProgrammes     *sql.Stmt
}

type SourceState struct {
	SourceID       string
	Digest         string
	Metadata       CacheMetadata
	UpdatedAt      time.Time
	ChannelCount   int
	ProgrammeCount int
}

type storedChannel struct {
	SourceID     string
	ChannelID    string
	DisplayNames []Text
	Icons        []Icon
	URLs         []string
}

func NewDiskStore(directory string) (*Store, error) {
	return NewDiskStoreWithOptions(directory, false)
}

func NewDiskStoreWithOptions(directory string, lowMemory bool) (*Store, error) {
	if directory == "" {
		return nil, fmt.Errorf("EPG cache directory is empty")
	}
	if err := os.MkdirAll(directory, 0o750); err != nil {
		return nil, fmt.Errorf("create EPG cache directory: %w", err)
	}
	path := filepath.Join(directory, storeFileName)
	file, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, fmt.Errorf("create EPG database: %w", err)
	}
	if err := file.Chmod(0o600); err != nil {
		_ = file.Close()
		return nil, fmt.Errorf("set EPG database permissions: %w", err)
	}
	if err := file.Close(); err != nil {
		return nil, fmt.Errorf("close EPG database: %w", err)
	}
	if err := restrictStoreSidecars(path); err != nil {
		return nil, err
	}
	pragmas := "?_pragma=busy_timeout(5000)&_pragma=journal_mode(WAL)&_pragma=synchronous(NORMAL)&_pragma=temp_store(MEMORY)&_pragma=cache_size(-2000)&_pragma=wal_autocheckpoint(1000)"
	if lowMemory {
		pragmas = "?_pragma=busy_timeout(5000)&_pragma=journal_mode(WAL)&_pragma=synchronous(NORMAL)&_pragma=temp_store(FILE)&_pragma=cache_size(-512)&_pragma=wal_autocheckpoint(256)"
	}
	dsn := "file:" + path + pragmas
	store, err := openStore(dsn, path)
	if err != nil {
		return nil, err
	}
	if err := restrictStoreSidecars(path); err != nil {
		_ = store.Close()
		return nil, err
	}
	return store, nil
}

func NewMemoryStore() (*Store, error) {
	return openStore("file::memory:?_pragma=busy_timeout(5000)", "")
}

func openStore(dsn, path string) (*Store, error) {
	sqlDB, err := sql.Open("sqlite", dsn)
	if err != nil {
		return nil, fmt.Errorf("open EPG database: %w", err)
	}
	sqlDB.SetMaxOpenConns(1)
	store := &Store{sql: sqlDB, path: path}
	if err := store.migrate(); err != nil {
		_ = sqlDB.Close()
		return nil, err
	}
	if err := store.prepareReadStatements(); err != nil {
		_ = store.Close()
		return nil, err
	}
	return store, nil
}

func (s *Store) prepareReadStatements() error {
	var err error
	s.stmtChannelByID, err = s.sql.Prepare(`SELECT names_json, icons_json, urls_json FROM epg_channels
	  WHERE source_id = ? AND channel_id = ?`)
	if err != nil {
		return err
	}
	s.stmtChannelsByName, err = s.sql.Prepare(`SELECT n.channel_id, c.names_json, c.icons_json, c.urls_json
	  FROM epg_channel_names n JOIN epg_channels c
	  ON c.source_id = n.source_id AND c.channel_id = n.channel_id
	  WHERE n.source_id = ? AND n.normalized = ? ORDER BY n.rowid`)
	if err != nil {
		return err
	}
	s.stmtProgrammes, err = s.sql.Prepare(`SELECT start_raw, stop_raw, pdc_raw, vps_raw, showview, videoplus, clumpidx, body
	  FROM epg_programmes WHERE source_id = ? AND channel_id = ? ORDER BY start_at, rowid`)
	return err
}

func restrictStoreSidecars(path string) error {
	for _, suffix := range []string{"-wal", "-shm"} {
		if err := os.Chmod(path+suffix, 0o600); err != nil && !os.IsNotExist(err) {
			return fmt.Errorf("set EPG database permissions: %w", err)
		}
	}
	return nil
}

func (s *Store) Close() error {
	if s == nil || s.sql == nil {
		return nil
	}
	for _, stmt := range []*sql.Stmt{s.stmtChannelByID, s.stmtChannelsByName, s.stmtProgrammes} {
		if stmt != nil {
			_ = stmt.Close()
		}
	}
	return s.sql.Close()
}

func (s *Store) migrate() error {
	tx, err := s.sql.Begin()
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
	if version > storeSchemaVersion {
		return fmt.Errorf("EPG database schema version %d is newer than supported version %d", version, storeSchemaVersion)
	}
	for version < storeSchemaVersion {
		next := version + 1
		if err := applyStoreMigration(tx, next); err != nil {
			return fmt.Errorf("migrate EPG database to version %d: %w", next, err)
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

func applyStoreMigration(tx *sql.Tx, version int) error {
	switch version {
	case 1:
		_, err := tx.Exec(storeSchemaV1)
		return err
	default:
		return fmt.Errorf("unknown EPG schema version %d", version)
	}
}

const storeSchemaV1 = `
CREATE TABLE epg_sources (
  source_id TEXT PRIMARY KEY,
  digest TEXT NOT NULL DEFAULT '',
  etag TEXT NOT NULL DEFAULT '',
  last_modified TEXT NOT NULL DEFAULT '',
  content_type TEXT NOT NULL DEFAULT '',
  cache_control TEXT NOT NULL DEFAULT '',
  fetched_at INTEGER NOT NULL DEFAULT 0,
  updated_at INTEGER NOT NULL DEFAULT 0,
  channel_count INTEGER NOT NULL DEFAULT 0,
  programme_count INTEGER NOT NULL DEFAULT 0
);
CREATE TABLE epg_channels (
  source_id TEXT NOT NULL,
  channel_id TEXT NOT NULL,
  names_json TEXT NOT NULL DEFAULT '[]',
  icons_json TEXT NOT NULL DEFAULT '[]',
  urls_json TEXT NOT NULL DEFAULT '[]',
  PRIMARY KEY (source_id, channel_id)
);
CREATE TABLE epg_channel_names (
  source_id TEXT NOT NULL,
  channel_id TEXT NOT NULL,
  normalized TEXT NOT NULL
);
CREATE INDEX idx_epg_channel_names ON epg_channel_names(source_id, normalized);
CREATE TABLE epg_programmes (
  source_id TEXT NOT NULL,
  channel_id TEXT NOT NULL,
  start_at INTEGER NOT NULL,
  start_raw TEXT NOT NULL,
  stop_raw TEXT NOT NULL DEFAULT '',
  pdc_raw TEXT NOT NULL DEFAULT '',
  vps_raw TEXT NOT NULL DEFAULT '',
  showview TEXT NOT NULL DEFAULT '',
  videoplus TEXT NOT NULL DEFAULT '',
  clumpidx TEXT NOT NULL DEFAULT '',
  body TEXT NOT NULL DEFAULT ''
);
CREATE INDEX idx_epg_programmes ON epg_programmes(source_id, channel_id, start_at);
`

func (s *Store) states() (map[string]SourceState, error) {
	rows, err := s.sql.Query(`SELECT source_id, digest, etag, last_modified, content_type, cache_control,
	  fetched_at, updated_at, channel_count, programme_count FROM epg_sources`)
	if err != nil {
		return nil, fmt.Errorf("read EPG source state: %w", err)
	}
	defer func() { _ = rows.Close() }()
	states := make(map[string]SourceState)
	for rows.Next() {
		var state SourceState
		var fetchedAt, updatedAt int64
		if err := rows.Scan(&state.SourceID, &state.Digest, &state.Metadata.ETag, &state.Metadata.LastModified,
			&state.Metadata.ContentType, &state.Metadata.CacheControl, &fetchedAt, &updatedAt,
			&state.ChannelCount, &state.ProgrammeCount); err != nil {
			return nil, fmt.Errorf("read EPG source state: %w", err)
		}
		if fetchedAt > 0 {
			state.Metadata.FetchedAt = time.Unix(fetchedAt, 0).UTC()
		}
		if updatedAt > 0 {
			state.UpdatedAt = time.Unix(updatedAt, 0).UTC()
		}
		states[state.SourceID] = state
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("read EPG source state: %w", err)
	}
	return states, nil
}

func (s *Store) saveMetadata(sourceID string, metadata CacheMetadata) error {
	_, err := s.sql.Exec(`UPDATE epg_sources SET etag = ?, last_modified = ?, content_type = ?,
	  cache_control = ?, fetched_at = ? WHERE source_id = ?`,
		metadata.ETag, metadata.LastModified, metadata.ContentType, metadata.CacheControl,
		unixOrZero(metadata.FetchedAt), sourceID)
	if err != nil {
		return fmt.Errorf("save EPG source metadata %q: %w", sourceID, err)
	}
	return nil
}

func (s *Store) retain(sourceIDs []string) error {
	if len(sourceIDs) == 0 {
		for _, table := range []string{"epg_sources", "epg_channels", "epg_channel_names", "epg_programmes"} {
			if _, err := s.sql.Exec(`DELETE FROM ` + table); err != nil {
				return fmt.Errorf("prune EPG sources: %w", err)
			}
		}
		return nil
	}
	placeholders := strings.TrimSuffix(strings.Repeat("?,", len(sourceIDs)), ",")
	arguments := make([]any, 0, len(sourceIDs))
	for _, id := range sourceIDs {
		arguments = append(arguments, id)
	}
	for _, table := range []string{"epg_sources", "epg_channels", "epg_channel_names", "epg_programmes"} {
		if _, err := s.sql.Exec(`DELETE FROM `+table+` WHERE source_id NOT IN (`+placeholders+`)`, arguments...); err != nil {
			return fmt.Errorf("prune EPG sources: %w", err)
		}
	}
	return nil
}

const (
	ingestProgrammeBatchSize = 256
	ingestProgrammeCols      = 11
	insertProgrammesPrefix   = `INSERT INTO epg_programmes(source_id, channel_id, start_at, start_raw, stop_raw, pdc_raw, vps_raw, showview, videoplus, clumpidx, body) VALUES`
)

var batchInsertProgrammesSQL string

func init() {
	var b strings.Builder
	b.Grow(len(insertProgrammesPrefix) + ingestProgrammeBatchSize*24)
	b.WriteString(insertProgrammesPrefix)
	for idx := range ingestProgrammeBatchSize {
		if idx > 0 {
			b.WriteByte(',')
		}
		b.WriteString("(?,?,?,?,?,?,?,?,?,?,?)")
	}
	batchInsertProgrammesSQL = b.String()
}

func insertProgrammesSQLForCount(count int) string {
	return batchInsertProgrammesSQL[:len(insertProgrammesPrefix)+23+(count-1)*24]
}

type ingest struct {
	store           *Store
	tx              *sql.Tx
	sourceID        string
	channels        *sql.Stmt
	names           *sql.Stmt
	batchProgrammes *sql.Stmt
	batchArgs       [ingestProgrammeBatchSize * ingestProgrammeCols]any
	batchCount      int
	channelCount    int
	programmeCount  int
	done            bool
}

func (s *Store) beginIngest(sourceID string) (*ingest, error) {
	tx, err := s.sql.Begin()
	if err != nil {
		return nil, fmt.Errorf("ingest EPG source %q: %w", sourceID, err)
	}
	item := &ingest{store: s, tx: tx, sourceID: sourceID}
	for _, table := range []string{"epg_channels", "epg_channel_names", "epg_programmes"} {
		if _, err := tx.Exec(`DELETE FROM `+table+` WHERE source_id = ?`, sourceID); err != nil {
			item.close()
			return nil, fmt.Errorf("ingest EPG source %q: %w", sourceID, err)
		}
	}
	item.channels, err = tx.Prepare(`INSERT INTO epg_channels(source_id, channel_id, names_json, icons_json, urls_json)
	  VALUES(?, ?, ?, ?, ?) ON CONFLICT(source_id, channel_id) DO UPDATE SET
	  names_json = excluded.names_json, icons_json = excluded.icons_json, urls_json = excluded.urls_json`)
	if err != nil {
		item.close()
		return nil, fmt.Errorf("ingest EPG source %q: %w", sourceID, err)
	}
	item.names, err = tx.Prepare(`INSERT INTO epg_channel_names(source_id, channel_id, normalized) VALUES(?, ?, ?)`)
	if err != nil {
		item.close()
		return nil, fmt.Errorf("ingest EPG source %q: %w", sourceID, err)
	}
	return item, nil
}

func (i *ingest) addChannel(channel Channel) error {
	names, err := marshalTextsJSON(channel.DisplayNames)
	if err != nil {
		return err
	}
	icons, err := marshalIconsJSON(channel.Icons)
	if err != nil {
		return err
	}
	urls, err := marshalStringsJSON(channel.URLs)
	if err != nil {
		return err
	}
	if _, err := i.channels.Exec(i.sourceID, channel.ID, names, icons, urls); err != nil {
		return err
	}
	if len(channel.DisplayNames) == 1 {
		normalized := NormalizeName(channel.DisplayNames[0].Value)
		if normalized != "" {
			if _, err := i.names.Exec(i.sourceID, channel.ID, normalized); err != nil {
				return err
			}
		}
	} else if len(channel.DisplayNames) > 1 {
		seen := make(map[string]struct{}, len(channel.DisplayNames))
		for _, name := range channel.DisplayNames {
			normalized := NormalizeName(name.Value)
			if normalized == "" {
				continue
			}
			if _, ok := seen[normalized]; ok {
				continue
			}
			seen[normalized] = struct{}{}
			if _, err := i.names.Exec(i.sourceID, channel.ID, normalized); err != nil {
				return err
			}
		}
	}
	i.channelCount++
	return nil
}

func (i *ingest) addProgramme(programme Programme) error {
	base := i.batchCount * ingestProgrammeCols
	i.batchArgs[base+0] = i.sourceID
	i.batchArgs[base+1] = programme.Channel
	i.batchArgs[base+2] = programme.Start.Time.Unix()
	i.batchArgs[base+3] = programme.Start.Raw
	i.batchArgs[base+4] = optionalRaw(programme.Stop)
	i.batchArgs[base+5] = optionalRaw(programme.PDCStart)
	i.batchArgs[base+6] = optionalRaw(programme.VPSStart)
	i.batchArgs[base+7] = programme.ShowView
	i.batchArgs[base+8] = programme.VideoPlus
	i.batchArgs[base+9] = programme.ClumpIndex
	i.batchArgs[base+10] = programme.InnerXML
	i.batchCount++
	i.programmeCount++
	if i.batchCount == ingestProgrammeBatchSize {
		return i.flushFullProgrammeBatch()
	}
	return nil
}

func (i *ingest) flushFullProgrammeBatch() error {
	if i.batchProgrammes == nil {
		var err error
		i.batchProgrammes, err = i.tx.Prepare(batchInsertProgrammesSQL)
		if err != nil {
			return err
		}
	}
	_, err := i.batchProgrammes.Exec(i.batchArgs[:]...)
	i.batchCount = 0
	return err
}

func (i *ingest) flushRemainingProgrammes() error {
	if i.batchCount == 0 {
		return nil
	}
	count := i.batchCount
	i.batchCount = 0
	_, err := i.tx.Exec(insertProgrammesSQLForCount(count), i.batchArgs[:count*ingestProgrammeCols]...)
	return err
}

func (i *ingest) commit(digest string, metadata CacheMetadata, updatedAt time.Time) (SourceState, error) {
	if err := i.flushRemainingProgrammes(); err != nil {
		i.close()
		return SourceState{}, fmt.Errorf("ingest EPG source %q: %w", i.sourceID, err)
	}
	_, err := i.tx.Exec(`INSERT INTO epg_sources(source_id, digest, etag, last_modified, content_type,
	  cache_control, fetched_at, updated_at, channel_count, programme_count)
	  VALUES(?, ?, ?, ?, ?, ?, ?, ?, ?, ?) ON CONFLICT(source_id) DO UPDATE SET
	  digest = excluded.digest, etag = excluded.etag, last_modified = excluded.last_modified,
	  content_type = excluded.content_type, cache_control = excluded.cache_control,
	  fetched_at = excluded.fetched_at, updated_at = excluded.updated_at,
	  channel_count = excluded.channel_count, programme_count = excluded.programme_count`,
		i.sourceID, digest, metadata.ETag, metadata.LastModified, metadata.ContentType,
		metadata.CacheControl, unixOrZero(metadata.FetchedAt), unixOrZero(updatedAt),
		i.channelCount, i.programmeCount)
	if err != nil {
		i.close()
		return SourceState{}, fmt.Errorf("ingest EPG source %q: %w", i.sourceID, err)
	}
	i.closeStatements()
	if err := i.tx.Commit(); err != nil {
		i.done = true
		return SourceState{}, fmt.Errorf("ingest EPG source %q: %w", i.sourceID, err)
	}
	i.done = true
	i.store.checkpoint()
	return SourceState{
		SourceID: i.sourceID, Digest: digest, Metadata: metadata, UpdatedAt: updatedAt,
		ChannelCount: i.channelCount, ProgrammeCount: i.programmeCount,
	}, nil
}

func (i *ingest) close() {
	if i.done {
		return
	}
	i.done = true
	i.closeStatements()
	_ = i.tx.Rollback()
}

func (i *ingest) closeStatements() {
	for _, statement := range []*sql.Stmt{i.channels, i.names, i.batchProgrammes} {
		if statement != nil {
			_ = statement.Close()
		}
	}
	i.channels, i.names, i.batchProgrammes = nil, nil, nil
}

func (s *Store) checkpoint() {
	if s.path == "" {
		return
	}
	var busy, log, checkpointed int
	_ = s.sql.QueryRow(`PRAGMA wal_checkpoint(TRUNCATE)`).Scan(&busy, &log, &checkpointed)
	_ = restrictStoreSidecars(s.path)
}

func (s *Store) channelByID(sourceID, channelID string) (storedChannel, bool, error) {
	row := s.stmtChannelByID.QueryRow(sourceID, channelID)
	channel := storedChannel{SourceID: sourceID, ChannelID: channelID}
	var names, icons, urls string
	if err := row.Scan(&names, &icons, &urls); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return storedChannel{}, false, nil
		}
		return storedChannel{}, false, fmt.Errorf("read EPG channel %q: %w", channelID, err)
	}
	if err := decodeChannelPayload(&channel, names, icons, urls); err != nil {
		return storedChannel{}, false, err
	}
	return channel, true, nil
}

func (s *Store) channelsByName(sourceID, normalized string) ([]storedChannel, error) {
	rows, err := s.stmtChannelsByName.Query(sourceID, normalized)
	if err != nil {
		return nil, fmt.Errorf("match EPG channel name %q: %w", normalized, err)
	}
	defer func() { _ = rows.Close() }()
	var channels []storedChannel
	for rows.Next() {
		channel := storedChannel{SourceID: sourceID}
		var names, icons, urls string
		if err := rows.Scan(&channel.ChannelID, &names, &icons, &urls); err != nil {
			return nil, fmt.Errorf("match EPG channel name %q: %w", normalized, err)
		}
		if err := decodeChannelPayload(&channel, names, icons, urls); err != nil {
			return nil, err
		}
		channels = append(channels, channel)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("match EPG channel name %q: %w", normalized, err)
	}
	return channels, nil
}

func isSafeSimpleJSONString(s string) bool {
	for i := 0; i < len(s); i++ {
		c := s[i]
		if c < 0x20 || c == '"' || c == '\\' || c == '<' || c == '>' || c == '&' {
			return false
		}
	}
	return true
}

func marshalTextsJSON(values []Text) (string, error) {
	if len(values) == 0 {
		return "[]", nil
	}
	if len(values) == 1 && isSafeSimpleJSONString(values[0].Lang) && isSafeSimpleJSONString(values[0].Value) {
		if values[0].Lang == "" {
			return `[{"value":"` + values[0].Value + `"}]`, nil
		}
		return `[{"lang":"` + values[0].Lang + `","value":"` + values[0].Value + `"}]`, nil
	}
	raw, err := json.Marshal(values)
	return string(raw), err
}

func marshalIconsJSON(values []Icon) (string, error) {
	if len(values) == 0 {
		return "[]", nil
	}
	if len(values) == 1 && values[0].Width == "" && values[0].Height == "" && isSafeSimpleJSONString(values[0].Src) {
		return `[{"src":"` + values[0].Src + `"}]`, nil
	}
	raw, err := json.Marshal(values)
	return string(raw), err
}

func marshalStringsJSON(values []string) (string, error) {
	if len(values) == 0 {
		return "[]", nil
	}
	if len(values) == 1 && isSafeSimpleJSONString(values[0]) {
		return `["` + values[0] + `"]`, nil
	}
	raw, err := json.Marshal(values)
	return string(raw), err
}

func decodeChannelPayload(channel *storedChannel, names, icons, urls string) error {
	if !fastDecodeTexts(names, &channel.DisplayNames) {
		if err := json.Unmarshal([]byte(names), &channel.DisplayNames); err != nil {
			return fmt.Errorf("decode EPG channel %q names: %w", channel.ChannelID, err)
		}
	}
	if !fastDecodeIcons(icons, &channel.Icons) {
		if err := json.Unmarshal([]byte(icons), &channel.Icons); err != nil {
			return fmt.Errorf("decode EPG channel %q icons: %w", channel.ChannelID, err)
		}
	}
	if !fastDecodeStrings(urls, &channel.URLs) {
		if err := json.Unmarshal([]byte(urls), &channel.URLs); err != nil {
			return fmt.Errorf("decode EPG channel %q urls: %w", channel.ChannelID, err)
		}
	}
	return nil
}

func fastDecodeTexts(s string, dst *[]Text) bool {
	if s == "" || s == "[]" || s == "null" {
		*dst = nil
		return true
	}
	if strings.IndexByte(s, '\\') >= 0 {
		return false
	}
	if strings.HasPrefix(s, `[{"value":"`) && strings.HasSuffix(s, `"}]`) {
		val := s[len(`[{"value":"`) : len(s)-len(`"}]`)]
		if strings.IndexByte(val, '"') < 0 {
			*dst = []Text{{Value: val}}
			return true
		}
	}
	if strings.HasPrefix(s, `[{"lang":"`) && strings.HasSuffix(s, `"}]`) {
		inner := s[len(`[{"lang":"`) : len(s)-len(`"}]`)]
		const sep = `","value":"`
		if cut := strings.Index(inner, sep); cut >= 0 {
			lang := inner[:cut]
			val := inner[cut+len(sep):]
			if strings.IndexByte(lang, '"') < 0 && strings.IndexByte(val, '"') < 0 {
				*dst = []Text{{Lang: lang, Value: val}}
				return true
			}
		}
	}
	return false
}

func fastDecodeIcons(s string, dst *[]Icon) bool {
	if s == "" || s == "[]" || s == "null" {
		*dst = nil
		return true
	}
	if strings.IndexByte(s, '\\') >= 0 {
		return false
	}
	if strings.HasPrefix(s, `[{"src":"`) && strings.HasSuffix(s, `"}]`) {
		src := s[len(`[{"src":"`) : len(s)-len(`"}]`)]
		if strings.IndexByte(src, '"') < 0 {
			*dst = []Icon{{Src: src}}
			return true
		}
	}
	return false
}

func fastDecodeStrings(s string, dst *[]string) bool {
	if s == "" || s == "[]" || s == "null" {
		*dst = nil
		return true
	}
	if strings.IndexByte(s, '\\') >= 0 {
		return false
	}
	if strings.HasPrefix(s, `["`) && strings.HasSuffix(s, `"]`) {
		val := s[2 : len(s)-2]
		if strings.IndexByte(val, '"') < 0 {
			*dst = []string{val}
			return true
		}
	}
	return false
}

func (s *Store) appendProgrammes(dst *[]Programme, arena *docArena, sourceID, kilnChannelID, channelID, sourceTimezone string) error {
	location, err := loadSourceLocation(sourceTimezone)
	if err != nil {
		return err
	}
	rows, err := s.stmtProgrammes.Query(sourceID, channelID)
	if err != nil {
		return fmt.Errorf("read EPG programmes for %q: %w", channelID, err)
	}
	defer func() { _ = rows.Close() }()
	out := *dst
	for rows.Next() {
		var startRaw, stopRaw, pdcRaw, vpsRaw string
		programme := Programme{Channel: kilnChannelID}
		if err := rows.Scan(&startRaw, &stopRaw, &pdcRaw, &vpsRaw, &programme.ShowView,
			&programme.VideoPlus, &programme.ClumpIndex, &programme.InnerXML); err != nil {
			return fmt.Errorf("read EPG programmes for %q: %w", channelID, err)
		}
		programme.Start, err = parseTimestamp(startRaw, location)
		if err != nil {
			return fmt.Errorf("read EPG programmes for %q: %w", channelID, err)
		}
		if stopRaw != "" {
			ts, err := parseTimestamp(stopRaw, location)
			if err != nil {
				return fmt.Errorf("read EPG programmes for %q: %w", channelID, err)
			}
			programme.Stop = arena.allocTimestamp(ts)
		}
		if pdcRaw != "" {
			ts, err := parseTimestamp(pdcRaw, location)
			if err != nil {
				return fmt.Errorf("read EPG programmes for %q: %w", channelID, err)
			}
			programme.PDCStart = arena.allocTimestamp(ts)
		}
		if vpsRaw != "" {
			ts, err := parseTimestamp(vpsRaw, location)
			if err != nil {
				return fmt.Errorf("read EPG programmes for %q: %w", channelID, err)
			}
			programme.VPSStart = arena.allocTimestamp(ts)
		}
		out = append(out, programme)
	}
	if err := rows.Err(); err != nil {
		return fmt.Errorf("read EPG programmes for %q: %w", channelID, err)
	}
	*dst = out
	return nil
}

func (s *Store) writeChannelProgrammesXML(dst *bytes.Buffer, sourceID, kilnChannelID, channelID, sourceTimezone string) error {
	location, err := loadSourceLocation(sourceTimezone)
	if err != nil {
		return err
	}
	rows, err := s.stmtProgrammes.Query(sourceID, channelID)
	if err != nil {
		return fmt.Errorf("read EPG programmes for %q: %w", channelID, err)
	}
	defer func() { _ = rows.Close() }()

	escapeChanID := false
	for i := 0; i < len(kilnChannelID); i++ {
		if needsXMLEscape(kilnChannelID[i]) {
			escapeChanID = true
			break
		}
	}
	var tsBuf [20]byte
	for rows.Next() {
		var startRaw, stopRaw, pdcRaw, vpsRaw, showView, videoPlus, clumpIdx, body string
		if err := rows.Scan(&startRaw, &stopRaw, &pdcRaw, &vpsRaw, &showView, &videoPlus, &clumpIdx, &body); err != nil {
			return fmt.Errorf("read EPG programmes for %q: %w", channelID, err)
		}
		dst.WriteString("\n  <programme start=\"")
		if err := writeStoredTimestamp(dst, &tsBuf, startRaw, location); err != nil {
			return fmt.Errorf("read EPG programmes for %q: %w", channelID, err)
		}
		dst.WriteByte('"')
		if stopRaw != "" {
			dst.WriteString(` stop="`)
			if err := writeStoredTimestamp(dst, &tsBuf, stopRaw, location); err != nil {
				return fmt.Errorf("read EPG programmes for %q: %w", channelID, err)
			}
			dst.WriteByte('"')
		}
		if pdcRaw != "" {
			dst.WriteString(` pdc-start="`)
			if err := writeStoredTimestamp(dst, &tsBuf, pdcRaw, location); err != nil {
				return fmt.Errorf("read EPG programmes for %q: %w", channelID, err)
			}
			dst.WriteByte('"')
		}
		if vpsRaw != "" {
			dst.WriteString(` vps-start="`)
			if err := writeStoredTimestamp(dst, &tsBuf, vpsRaw, location); err != nil {
				return fmt.Errorf("read EPG programmes for %q: %w", channelID, err)
			}
			dst.WriteByte('"')
		}
		dst.WriteString(` channel="`)
		if escapeChanID {
			writeEscapedXML(dst, kilnChannelID)
		} else {
			dst.WriteString(kilnChannelID)
		}
		dst.WriteByte('"')
		writeOptionalAttr(dst, ` showview="`, showView)
		writeOptionalAttr(dst, ` videoplus="`, videoPlus)
		writeOptionalAttr(dst, ` clumpidx="`, clumpIdx)
		dst.WriteByte('>')
		dst.WriteString(body)
		dst.WriteString("</programme>")
	}
	if err := rows.Err(); err != nil {
		return fmt.Errorf("read EPG programmes for %q: %w", channelID, err)
	}
	return nil
}

func writeStoredTimestamp(dst *bytes.Buffer, tsBuf *[20]byte, raw string, location *time.Location) error {
	if isCanonicalXMLTVTimestamp(raw) {
		dst.WriteString(raw)
		return nil
	}
	parsed, err := parseTimestamp(raw, location)
	if err != nil {
		return err
	}
	n := parsed.formatInto(tsBuf)
	writeEscapedXMLBytes(dst, tsBuf[:n])
	return nil
}

func optionalRaw(timestamp *Timestamp) string {
	if timestamp == nil {
		return ""
	}
	return timestamp.Raw
}

func unixOrZero(value time.Time) int64 {
	if value.IsZero() {
		return 0
	}
	return value.Unix()
}
