package packager

import (
	"context"
	"log/slog"
	"time"

	"github.com/babywbx/kiln/modules/config"
	"github.com/babywbx/kiln/modules/packager/mpd"
)

type ResolvedAuth struct {
	SourceURL string
	UserAgent string
	Headers   map[string]string
}

type SourceRefreshFunc func(ctx context.Context, reason string) (ResolvedAuth, error)

type KeyResolveFunc func(ctx context.Context, sourceURL string, kids []string, protections []mpd.ProtectionInfo) ([]config.KeyPair, error)

type Request struct {
	ChannelID                string
	SourceURL                string
	Keys                     []config.KeyPair
	AllowClear               bool
	Headers                  map[string]string
	UserAgent                string
	WorkDir                  string
	PreferHeight             int
	PreferredAudioLanguages  []string
	Selection                config.TrackSelection
	Engine                   string
	UpgradeInsecureRedirects bool
	SourceResolveMS          int64
	RefreshSource            SourceRefreshFunc
	ResolveKeys              KeyResolveFunc
	Log                      *slog.Logger
}

const (
	StrategyAuto   = "auto"
	StrategyNative = "native"
	StrategyFFmpeg = "ffmpeg"
)

func ValidStrategy(s string) bool {
	switch s {
	case StrategyAuto, StrategyNative, StrategyFFmpeg:
		return true
	}
	return false
}

type Packager interface {
	Start(ctx context.Context, req Request) (Job, error)
}

type Job interface {
	Publication() Publication

	Engine() string

	PackMode() string

	FallbackReason() string
	Done() <-chan struct{}
	Err() error
	Stop() error

	IntentionalStop() bool
	Stats() Stats
}

type Stats struct {
	SegmentsPublished uint64 `json:"segments_published,omitempty"`
	PartsPublished    uint64 `json:"parts_published,omitempty"`
	SegmentsFetched   uint64 `json:"segments_fetched,omitempty"`
	SegmentFetchErrs  uint64 `json:"segment_fetch_errors,omitempty"`
	ManifestRefreshes uint64 `json:"manifest_refreshes,omitempty"`
	ManifestErrs      uint64 `json:"manifest_errors,omitempty"`
	Discontinuities   uint64 `json:"discontinuities,omitempty"`
	Reanchors         uint64 `json:"reanchors,omitempty"`

	Reresolves uint64 `json:"reresolves,omitempty"`

	TrackHolds     uint64  `json:"track_holds,omitempty"`
	KeyMismatches  uint64  `json:"key_mismatches,omitempty"`
	DecryptSeconds float64 `json:"decrypt_seconds,omitempty"`
	CacheBytes     int64   `json:"cache_bytes,omitempty"`
	CacheItems     int     `json:"cache_items,omitempty"`

	VideoFrontier uint64 `json:"video_frontier,omitempty"`
	AudioFrontier uint64 `json:"audio_frontier,omitempty"`

	VideoTracks        int     `json:"video_tracks,omitempty"`
	AudioTracks        int     `json:"audio_tracks,omitempty"`
	TextTracks         int     `json:"text_tracks,omitempty"`
	ClockOffsetSeconds float64 `json:"clock_offset_seconds,omitempty"`

	ManifestFetchMS   int64  `json:"manifest_fetch_ms,omitempty"`
	ClockSyncMS       int64  `json:"clock_sync_ms,omitempty"`
	KeyResolveMS      int64  `json:"key_resolve_ms,omitempty"`
	InitParseMS       int64  `json:"init_parse_ms,omitempty"`
	FirstSegmentMS    int64  `json:"first_segment_ms,omitempty"`
	FirstPlayableMS   int64  `json:"first_playable_ms,omitempty"`
	DynamicKeys       int    `json:"dynamic_keys,omitempty"`
	AuthRefreshes     uint64 `json:"auth_refreshes,omitempty"`
	LastManifestError string `json:"last_manifest_error,omitempty"`
}

type Publication interface {
	Master() string
	Playlist(name string) ([]byte, bool)
	Asset(name string) (Asset, bool)
}

type PlaylistRequest struct {
	Skip bool
	MSN  *uint64
	Part *uint64
}

type PlaylistView struct {
	Body     []byte
	Revision uint64
}

type ContextPublication interface {
	PlaylistContext(context.Context, string, PlaylistRequest) (PlaylistView, bool, error)
	AssetContext(context.Context, string) (Asset, bool, error)
}

type Asset struct {
	Path      string
	Immutable bool
	ModTime   time.Time
}
