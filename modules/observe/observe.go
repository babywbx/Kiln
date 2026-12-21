package observe

import (
	"runtime"
	"sync"
	"sync/atomic"
	"time"
)

type failureKey struct {
	stage    string
	category string
}

type ResolverStat struct {
	SourceRequests   uint64 `json:"source_requests"`
	SourceCacheHits  uint64 `json:"source_cache_hits"`
	SourceErrors     uint64 `json:"source_errors"`
	KeyRequests      uint64 `json:"key_requests"`
	KeyCacheHits     uint64 `json:"key_cache_hits"`
	KeyErrors        uint64 `json:"key_errors"`
	DynamicKeysTotal int    `json:"dynamic_keys_total"`
}

type FailureCount struct {
	Stage    string `json:"stage"`
	Category string `json:"category"`
	Count    uint64 `json:"count"`
}

type Service struct {
	startedAt    time.Time
	bytesIn      atomic.Uint64
	bytesOut     atomic.Uint64
	requests     atomic.Uint64
	errors       atomic.Uint64
	mu           sync.RWMutex
	sessions     map[string]SessionStat
	failures     map[failureKey]uint64
	resolverFunc func() ResolverStat
}

type SessionStat struct {
	ChannelID       string        `json:"channel_id"`
	Mode            string        `json:"mode"`
	Engine          string        `json:"engine,omitempty"`
	PackMode        string        `json:"pack_mode,omitempty"`
	FallbackReason  string        `json:"fallback_reason,omitempty"`
	StartedAt       time.Time     `json:"started_at"`
	LastTouch       time.Time     `json:"last_touch"`
	State           string        `json:"state"`
	Errors          int           `json:"errors"`
	LastError       string        `json:"last_error,omitempty"`
	FailureStage    string        `json:"failure_stage,omitempty"`
	FailureCategory string        `json:"failure_category,omitempty"`
	UpstreamStatus  int           `json:"upstream_status,omitempty"`
	SourceResolveMS int64         `json:"source_resolve_ms,omitempty"`
	Packager        *PackagerStat `json:"packager,omitempty"`
}

type PackagerStat struct {
	SegmentsPublished  uint64  `json:"segments_published,omitempty"`
	PartsPublished     uint64  `json:"parts_published,omitempty"`
	SegmentsFetched    uint64  `json:"segments_fetched,omitempty"`
	SegmentFetchErrs   uint64  `json:"segment_fetch_errors,omitempty"`
	ManifestRefreshes  uint64  `json:"manifest_refreshes,omitempty"`
	ManifestErrs       uint64  `json:"manifest_errors,omitempty"`
	Discontinuities    uint64  `json:"discontinuities,omitempty"`
	Reanchors          uint64  `json:"reanchors,omitempty"`
	Reresolves         uint64  `json:"reresolves,omitempty"`
	TrackHolds         uint64  `json:"track_holds,omitempty"`
	KeyMismatches      uint64  `json:"key_mismatches,omitempty"`
	DecryptSeconds     float64 `json:"decrypt_seconds,omitempty"`
	CacheBytes         int64   `json:"cache_bytes,omitempty"`
	CacheItems         int     `json:"cache_items,omitempty"`
	VideoFrontier      uint64  `json:"video_frontier,omitempty"`
	AudioFrontier      uint64  `json:"audio_frontier,omitempty"`
	VideoTracks        int     `json:"video_tracks,omitempty"`
	AudioTracks        int     `json:"audio_tracks,omitempty"`
	TextTracks         int     `json:"text_tracks,omitempty"`
	ClockOffsetSeconds float64 `json:"clock_offset_seconds,omitempty"`
	ManifestFetchMS    int64   `json:"manifest_fetch_ms,omitempty"`
	ClockSyncMS        int64   `json:"clock_sync_ms,omitempty"`
	KeyResolveMS       int64   `json:"key_resolve_ms,omitempty"`
	InitParseMS        int64   `json:"init_parse_ms,omitempty"`
	FirstSegmentMS     int64   `json:"first_segment_ms,omitempty"`
	FirstPlayableMS    int64   `json:"first_playable_ms,omitempty"`
	DynamicKeys        int     `json:"dynamic_keys,omitempty"`
	AuthRefreshes      uint64  `json:"auth_refreshes,omitempty"`
	LastManifestError  string  `json:"last_manifest_error,omitempty"`
}

type Snapshot struct {
	UptimeSec    uint64         `json:"uptime_sec"`
	BytesIn      uint64         `json:"bytes_in"`
	BytesOut     uint64         `json:"bytes_out"`
	Requests     uint64         `json:"requests"`
	Errors       uint64         `json:"errors"`
	Goroutines   int            `json:"goroutines"`
	Sessions     []SessionStat  `json:"sessions"`
	SessionCount int            `json:"session_count"`
	Resolver     *ResolverStat  `json:"resolver,omitempty"`
	Failures     []FailureCount `json:"failures,omitempty"`
}

func New() *Service {
	return &Service{
		startedAt: time.Now(),
		sessions:  map[string]SessionStat{},
		failures:  map[failureKey]uint64{},
	}
}

func (s *Service) SetResolverStats(fn func() ResolverStat) {
	s.mu.Lock()
	s.resolverFunc = fn
	s.mu.Unlock()
}

func (s *Service) RecordFailure(stage, category string) {
	if stage == "" || category == "" {
		return
	}
	s.mu.Lock()
	if len(s.failures) < 256 {
		s.failures[failureKey{stage: stage, category: category}]++
	} else if _, ok := s.failures[failureKey{stage: stage, category: category}]; ok {
		s.failures[failureKey{stage: stage, category: category}]++
	}
	s.mu.Unlock()
}

func (s *Service) AddBytesIn(n int64) {
	if n > 0 {
		s.bytesIn.Add(uint64(n))
	}
}

func (s *Service) AddBytesOut(n int64) {
	if n > 0 {
		s.bytesOut.Add(uint64(n))
	}
}

func (s *Service) IncRequest() { s.requests.Add(1) }
func (s *Service) IncError()   { s.errors.Add(1) }

func (s *Service) UpsertSession(st SessionStat) {
	s.mu.Lock()
	s.sessions[st.ChannelID] = st
	s.mu.Unlock()
}

func (s *Service) TouchSession(channelID string, at time.Time) {
	s.mu.Lock()
	st, ok := s.sessions[channelID]
	if ok {
		st.LastTouch = at
		s.sessions[channelID] = st
	}
	s.mu.Unlock()
}

func (s *Service) RemoveSession(channelID string) {
	s.mu.Lock()
	delete(s.sessions, channelID)
	s.mu.Unlock()
}

func (s *Service) Snapshot() Snapshot {
	s.mu.RLock()
	list := make([]SessionStat, 0, len(s.sessions))
	for _, v := range s.sessions {
		list = append(list, v)
	}
	n := len(s.sessions)
	var failures []FailureCount
	if len(s.failures) > 0 {
		failures = make([]FailureCount, 0, len(s.failures))
		for k, count := range s.failures {
			failures = append(failures, FailureCount{Stage: k.stage, Category: k.category, Count: count})
		}
	}
	resFn := s.resolverFunc
	s.mu.RUnlock()
	var resStat *ResolverStat
	if resFn != nil {
		st := resFn()
		resStat = &st
	}
	return Snapshot{
		UptimeSec:    uint64(time.Since(s.startedAt).Seconds()),
		BytesIn:      s.bytesIn.Load(),
		BytesOut:     s.bytesOut.Load(),
		Requests:     s.requests.Load(),
		Errors:       s.errors.Load(),
		Goroutines:   runtime.NumGoroutine(),
		Sessions:     list,
		SessionCount: n,
		Resolver:     resStat,
		Failures:     failures,
	}
}
