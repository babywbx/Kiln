package config

import (
	"encoding/json"
	"fmt"
	"net"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"
	"unicode"

	"github.com/pelletier/go-toml/v2"
)

type File struct {
	Server     Server            `json:"server" toml:"server"`
	Auth       Auth              `json:"auth" toml:"auth"`
	Security   Security          `json:"security" toml:"security"`
	Upstreams  []Upstream        `json:"upstreams" toml:"upstreams"`
	Channels   []Channel         `json:"channels" toml:"channels"`
	Observe    Observe           `json:"observe" toml:"observe"`
	Debug      Debug             `json:"debug" toml:"debug"`
	FFmpeg     FFmpeg            `json:"ffmpeg" toml:"ffmpeg"`
	Packager   Packager          `json:"packager" toml:"packager"`
	Logging    Logging           `json:"logging" toml:"logging"`
	Proxies    []ProxyProfile    `json:"proxies" toml:"proxies"`
	Resolvers  []ResolverProfile `json:"resolvers,omitempty" toml:"resolvers,omitempty"`
	Egress     Egress            `json:"egress" toml:"egress"`
	EPG        EPG               `json:"epg" toml:"epg"`
	globalKeys []KeyPair

	upstreamIndex        map[string]int
	upstreamFirstPtr     *Upstream
	upstreamIndexLen     int
	channelIndex         map[string]int
	channelFirstPtr      *Channel
	channelIndexLen      int
	explicitAllowedHosts map[string]struct{}
	allowedHostsFirstPtr *string
	allowedHostsLen      int
}

type ProxyProfile struct {
	ID       string `json:"id" toml:"id"`
	Name     string `json:"name" toml:"name"`
	URL      string `json:"url" toml:"url"`
	Disabled bool   `json:"disabled" toml:"disabled"`
}

type ResolverProfile struct {
	ID        string            `json:"id" toml:"id"`
	Name      string            `json:"name,omitempty" toml:"name,omitempty"`
	SourceURL string            `json:"source_url,omitempty" toml:"source_url,omitempty"`
	KeyURL    string            `json:"key_url,omitempty" toml:"key_url,omitempty"`
	Proxy     string            `json:"proxy,omitempty" toml:"proxy,omitempty"`
	Headers   map[string]string `json:"headers,omitempty" toml:"headers,omitempty"`
	TimeoutMS int               `json:"timeout_ms,omitempty" toml:"timeout_ms,omitempty"`
	Disabled  bool              `json:"disabled,omitempty" toml:"disabled,omitempty"`
}

type Egress struct {
	Default         string       `json:"default" toml:"default"`
	PlaylistPolicy  string       `json:"playlist_policy" toml:"playlist_policy"`
	DockerProxyHost string       `json:"docker_proxy_host" toml:"docker_proxy_host"`
	TrustProxyDNS   bool         `json:"trust_proxy_dns" toml:"trust_proxy_dns"`
	MinTestKbps     int          `json:"min_test_kbps" toml:"min_test_kbps"`
	Rules           []EgressRule `json:"rules" toml:"rules"`
}

type EgressRule struct {
	ID       string `json:"id" toml:"id"`
	Priority int    `json:"priority" toml:"priority"`
	Kind     string `json:"kind" toml:"kind"`
	Pattern  string `json:"pattern" toml:"pattern"`
	Proxy    string `json:"proxy" toml:"proxy"`
	Disabled bool   `json:"disabled" toml:"disabled"`
}

type EPG struct {
	Cache                 *bool       `json:"cache,omitempty" toml:"cache,omitempty"`
	CacheDir              string      `json:"cache_dir" toml:"cache_dir"`
	RefreshIntervalMin    int         `json:"refresh_interval_min" toml:"refresh_interval_min"`
	MaxRefreshConcurrency int         `json:"max_refresh_concurrency" toml:"max_refresh_concurrency"`
	MaxSourceBytes        int64       `json:"max_source_bytes" toml:"max_source_bytes"`
	DefaultTimezone       string      `json:"default_timezone" toml:"default_timezone"`
	ServeTimezone         string      `json:"serve_timezone" toml:"serve_timezone"`
	Sources               []EPGSource `json:"sources" toml:"sources"`
}

func (e EPG) CacheEnabled() bool {
	return e.Cache == nil || *e.Cache
}

type EPGSource struct {
	ID       string `json:"id" toml:"id"`
	Name     string `json:"name,omitempty" toml:"name,omitempty"`
	URL      string `json:"url,omitempty" toml:"url,omitempty"`
	Timezone string `json:"timezone,omitempty" toml:"timezone,omitempty"`
	Proxy    string `json:"proxy,omitempty" toml:"proxy,omitempty"`
	Enabled  bool   `json:"enabled" toml:"enabled"`
}

type Server struct {
	Listen        string `json:"listen" toml:"listen"`
	PublicBaseURL string `json:"public_base_url" toml:"public_base_url"`
	DataDir       string `json:"data_dir" toml:"data_dir"`
	ResourceMode  string `json:"resource_mode" toml:"resource_mode"`
	ReadTimeout   int    `json:"read_timeout_sec" toml:"read_timeout_sec"`
	WriteTimeout  int    `json:"write_timeout_sec" toml:"write_timeout_sec"`
	IdleTimeout   int    `json:"idle_timeout_sec" toml:"idle_timeout_sec"`
	MemoryLimitMB int    `json:"memory_limit_mb" toml:"memory_limit_mb"`
	TLSEnabled    bool   `json:"tls_enabled" toml:"tls_enabled"`
	TLSListen     string `json:"tls_listen" toml:"tls_listen"`
	TLSCertFile   string `json:"tls_cert_file" toml:"tls_cert_file"`
	TLSKeyFile    string `json:"tls_key_file" toml:"tls_key_file"`
}

const (
	ResourceModeAuto        = "auto"
	ResourceModePerformance = "performance"
	ResourceModeConstrained = "constrained"
)

type Auth struct {
	TokenPrivateKeyFile string `json:"token_private_key_file" toml:"token_private_key_file"`
	TokenPublicKeyFile  string `json:"token_public_key_file" toml:"token_public_key_file"`
	TokenPrivateKey     string `json:"token_private_key" toml:"token_private_key"`
	TokenPublicKey      string `json:"token_public_key" toml:"token_public_key"`
	TokenIssuer         string `json:"token_issuer" toml:"token_issuer"`
	TokenAudience       string `json:"token_audience" toml:"token_audience"`
	TokenTTLHours       int    `json:"token_ttl_hours" toml:"token_ttl_hours"`
	LoginRatePerMin     int    `json:"login_rate_per_min" toml:"login_rate_per_min"`
	Users               []User `json:"users" toml:"users"`
}

type User struct {
	Username     string   `json:"username" toml:"username"`
	PasswordHash string   `json:"password_hash" toml:"password_hash"`
	Role         string   `json:"role" toml:"role"`
	ChannelIDs   []string `json:"channel_ids" toml:"channel_ids"`
	Revision     int64    `json:"-" toml:"-"`
	ConfigName   string   `json:"-" toml:"-"`
}

type Security struct {
	PlayRequireAuth  *bool    `json:"play_require_auth" toml:"play_require_auth"`
	AllowedHosts     []string `json:"allowed_hosts" toml:"allowed_hosts"`
	MaxPlaylistBytes int64    `json:"max_playlist_bytes" toml:"max_playlist_bytes"`
	MaxBodyBytes     int64    `json:"max_body_bytes" toml:"max_body_bytes"`
	CORSOrigins      []string `json:"cors_origins" toml:"cors_origins"`
	PublicHosts      []string `json:"public_hosts" toml:"public_hosts"`

	UpstreamRSAKeyExchange *bool `json:"upstream_rsa_key_exchange" toml:"upstream_rsa_key_exchange"`
}

func (s Security) PlayAuthRequired() bool {
	return s.PlayRequireAuth == nil || *s.PlayRequireAuth
}

func (s Security) UpstreamRSAKeyExchangeAllowed() bool {
	return s.UpstreamRSAKeyExchange == nil || *s.UpstreamRSAKeyExchange
}

type Upstream struct {
	ID      string            `json:"id" toml:"id"`
	BaseURL string            `json:"base_url" toml:"base_url"`
	Headers map[string]string `json:"headers" toml:"headers"`

	UpgradeInsecureRedirects bool `json:"upgrade_insecure_redirects,omitempty" toml:"upgrade_insecure_redirects,omitempty"`
}

type Channel struct {
	ID                       string            `json:"id" toml:"id"`
	Title                    string            `json:"title" toml:"title"`
	Group                    string            `json:"group" toml:"group"`
	LogoURL                  string            `json:"logo_url" toml:"logo_url"`
	EPGID                    string            `json:"epg_id" toml:"epg_id"`
	EPGName                  string            `json:"epg_name" toml:"epg_name"`
	EPGSource                string            `json:"epg_source" toml:"epg_source"`
	SourceURL                string            `json:"source_url,omitempty" toml:"source_url,omitempty"`
	Upstream                 string            `json:"upstream" toml:"upstream"`
	Path                     string            `json:"path" toml:"path"`
	Ingress                  string            `json:"ingress" toml:"ingress"`
	Disabled                 bool              `json:"disabled" toml:"disabled"`
	OnDemand                 bool              `json:"on_demand" toml:"on_demand"`
	Autostart                bool              `json:"autostart" toml:"autostart"`
	IdleTimeoutSec           int               `json:"idle_timeout_sec" toml:"idle_timeout_sec"`
	MaxViewers               int               `json:"max_viewers" toml:"max_viewers"`
	UserAgent                string            `json:"user_agent" toml:"user_agent"`
	Headers                  map[string]string `json:"headers" toml:"headers"`
	RestartOnFailure         bool              `json:"restart_on_failure" toml:"restart_on_failure"`
	PreferHeight             int               `json:"prefer_height" toml:"prefer_height"`
	PreferredAudioLanguages  []string          `json:"preferred_audio_languages,omitempty" toml:"preferred_audio_languages,omitempty"`
	Selection                TrackSelection    `json:"selection,omitempty" toml:"selection,omitempty"`
	Packager                 string            `json:"packager" toml:"packager"`
	Resolver                 string            `json:"resolver,omitempty" toml:"resolver,omitempty"`
	UpgradeInsecureRedirects bool              `json:"upgrade_insecure_redirects,omitempty" toml:"upgrade_insecure_redirects,omitempty"`
}

type TrackSelector struct {
	Key              string `json:"key,omitempty" toml:"key,omitempty"`
	AdaptationSetID  string `json:"adaptation_set_id,omitempty" toml:"adaptation_set_id,omitempty"`
	RepresentationID string `json:"representation_id,omitempty" toml:"representation_id,omitempty"`
	Language         string `json:"language,omitempty" toml:"language,omitempty"`
	Role             string `json:"role,omitempty" toml:"role,omitempty"`
	Codec            string `json:"codec,omitempty" toml:"codec,omitempty"`
	Height           int    `json:"height,omitempty" toml:"height,omitempty"`
	FrameRate        string `json:"frame_rate,omitempty" toml:"frame_rate,omitempty"`
}

type VideoSelection struct {
	Mode         string        `json:"mode,omitempty" toml:"mode,omitempty"` // auto | cap | exact
	MaxHeight    int           `json:"max_height,omitempty" toml:"max_height,omitempty"`
	MaxFrameRate string        `json:"max_frame_rate,omitempty" toml:"max_frame_rate,omitempty"`
	Track        TrackSelector `json:"track,omitempty" toml:"track,omitempty"`
}

type AudioSelection struct {
	Mode               string        `json:"mode,omitempty" toml:"mode,omitempty"` // auto | prefer | only
	Track              TrackSelector `json:"track,omitempty" toml:"track,omitempty"`
	PreferredLanguages []string      `json:"preferred_languages,omitempty" toml:"preferred_languages,omitempty"`
}

type SubtitleSelection struct {
	Mode  string        `json:"mode,omitempty" toml:"mode,omitempty"` // auto | off | prefer | only
	Track TrackSelector `json:"track,omitempty" toml:"track,omitempty"`
}

type TrackSelection struct {
	Video     VideoSelection    `json:"video,omitempty" toml:"video,omitempty"`
	Audio     AudioSelection    `json:"audio,omitempty" toml:"audio,omitempty"`
	Subtitles SubtitleSelection `json:"subtitles,omitempty" toml:"subtitles,omitempty"`
}

type Observe struct {
	Enabled          *bool   `json:"enabled" toml:"enabled"`
	OTLPEndpoint     string  `json:"otlp_endpoint,omitempty" toml:"otlp_endpoint,omitempty"`
	OTLPInsecure     bool    `json:"otlp_insecure,omitempty" toml:"otlp_insecure,omitempty"`
	TraceSampleRatio float64 `json:"trace_sample_ratio,omitempty" toml:"trace_sample_ratio,omitempty"`
	ServiceName      string  `json:"service_name,omitempty" toml:"service_name,omitempty"`
}

func (o Observe) EnabledOrDefault() bool {
	return o.Enabled == nil || *o.Enabled
}

type Debug struct {
	Pprof Pprof `json:"pprof" toml:"pprof"`
}

type Pprof struct {
	Enabled bool   `json:"enabled" toml:"enabled"`
	Listen  string `json:"listen" toml:"listen"`
}

type FFmpegMode string

const (
	FFmpegModeNative FFmpegMode = "native"
	FFmpegModeDocker FFmpegMode = "docker"
)

func (m FFmpegMode) Valid() bool {
	return m == FFmpegModeNative || m == FFmpegModeDocker
}

func (m FFmpegMode) IsDocker() bool {
	return m == FFmpegModeDocker
}

type FFmpeg struct {
	Binary       string     `json:"binary" toml:"binary"`
	Mode         FFmpegMode `json:"mode" toml:"mode"`
	DockerImage  string     `json:"docker_image" toml:"docker_image"`
	HLSTime      int        `json:"hls_time" toml:"hls_time"`
	HLSListSize  int        `json:"hls_list_size" toml:"hls_list_size"`
	LogLevel     string     `json:"log_level" toml:"log_level"`
	PreferHeight int        `json:"prefer_height" toml:"prefer_height"`
	LowLatency   bool       `json:"low_latency" toml:"low_latency"`
	MaxStarts    int        `json:"max_starts" toml:"max_starts"`
}

type Packager struct {
	Engine              string `json:"engine" toml:"engine"`
	KeysFile            string `json:"keys_file" toml:"keys_file"`
	KeyResolver         string `json:"key_resolver,omitempty" toml:"key_resolver,omitempty"`
	AllowClearDASH      bool   `json:"allow_clear_dash,omitempty" toml:"allow_clear_dash,omitempty"`
	PlaylistSize        int    `json:"playlist_size" toml:"playlist_size"`
	LLHLS               bool   `json:"ll_hls" toml:"ll_hls"`
	PartTargetMS        int    `json:"part_target_ms" toml:"part_target_ms"`
	StartSegments       int    `json:"start_segments" toml:"start_segments"`
	PrefetchSegments    int    `json:"prefetch_segments" toml:"prefetch_segments"`
	MaxSegmentBytes     int64  `json:"max_segment_bytes" toml:"max_segment_bytes"`
	GraceSec            int    `json:"grace_sec" toml:"grace_sec"`
	PrimaryTrackHoldSec int    `json:"primary_track_hold_sec" toml:"primary_track_hold_sec"`
	StallTimeoutSec     int    `json:"stall_timeout_sec" toml:"stall_timeout_sec"`
	FetchStallSec       int    `json:"fetch_stall_sec" toml:"fetch_stall_sec"`
	InflightBytes       int64  `json:"inflight_bytes" toml:"inflight_bytes"`

	RenditionIdleSec     int `json:"rendition_idle_sec" toml:"rendition_idle_sec"`
	ReanchorSec          int `json:"reanchor_sec" toml:"reanchor_sec"`
	SegmentFetchCapSec   int `json:"segment_fetch_cap_sec" toml:"segment_fetch_cap_sec"`
	ManifestFetchRetries int `json:"manifest_fetch_retries" toml:"manifest_fetch_retries"`
}

const (
	EngineAuto   = "auto"
	EngineNative = "native"
	EngineFFmpeg = "ffmpeg"
)

func ValidEngine(s string) bool {
	switch s {
	case EngineAuto, EngineNative, EngineFFmpeg:
		return true
	}
	return false
}

func (f FFmpeg) Dependency() string {
	if f.Mode.IsDocker() {
		return "docker"
	}
	return f.Binary
}

type Logging struct {
	Level  string `json:"level" toml:"level"`
	Format string `json:"format" toml:"format"` // text | json
	Color  string `json:"color" toml:"color"`   // auto | always | never (text only)
}

func (c File) TokenTTL() time.Duration {
	h := c.Auth.TokenTTLHours
	if h <= 0 {
		h = 24
	}
	return time.Duration(h) * time.Hour
}

func (c File) EngineFor(ch Channel) string {
	if ValidEngine(ch.Packager) {
		return ch.Packager
	}
	if ValidEngine(c.Packager.Engine) {
		return c.Packager.Engine
	}
	return EngineAuto
}

func (c File) UpgradeInsecureRedirectsFor(ch Channel) bool {
	if ch.UpgradeInsecureRedirects {
		return true
	}
	if ch.SourceURL != "" || ch.Upstream == "" {
		return false
	}
	if up, ok := c.UpstreamByID(ch.Upstream); ok {
		return up.UpgradeInsecureRedirects
	}
	return false
}

func (c File) GlobalKeys() []KeyPair {
	return append([]KeyPair(nil), c.globalKeys...)
}

func (c File) HasGlobalKeys() bool {
	return len(c.globalKeys) > 0
}

func (c File) ResolverByID(id string) (ResolverProfile, bool) {
	id = strings.TrimSpace(id)
	if id == "" {
		return ResolverProfile{}, false
	}
	for _, r := range c.Resolvers {
		if r.ID == id {
			return r, true
		}
	}
	return ResolverProfile{}, false
}

func (c File) ChannelHasKeyResolver(ch Channel) bool {
	if id := strings.TrimSpace(ch.Resolver); id != "" {
		if r, ok := c.ResolverByID(id); ok && !r.Disabled && strings.TrimSpace(r.KeyURL) != "" {
			return true
		}
	}
	if id := strings.TrimSpace(c.Packager.KeyResolver); id != "" {
		if r, ok := c.ResolverByID(id); ok && !r.Disabled && strings.TrimSpace(r.KeyURL) != "" {
			return true
		}
	}
	return false
}

func (c File) ChannelHasKeySource(ch Channel) bool {
	return len(c.globalKeys) > 0 || c.Packager.AllowClearDASH || c.ChannelHasKeyResolver(ch)
}

func (c File) IdleTimeout(ch Channel) time.Duration {
	sec := ch.IdleTimeoutSec
	if sec <= 0 {
		sec = 90
	}
	return time.Duration(sec) * time.Second
}

func Load(path string) (File, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return File{}, err
	}
	ext := strings.ToLower(filepath.Ext(path))
	var cfg File
	switch ext {
	case ".toml":
		if err := toml.Unmarshal(raw, &cfg); err != nil {
			return File{}, fmt.Errorf("parse toml: %w", err)
		}
	case ".json", ".jsonc":
		if err := json.Unmarshal(StripJSONC(raw), &cfg); err != nil {
			return File{}, fmt.Errorf("parse jsonc: %w", err)
		}
	default:
		return File{}, fmt.Errorf("unsupported config extension %q (use .toml .json .jsonc)", ext)
	}
	cfg.applyEnvOverrides()
	cfg.applyDefaults()
	cfg.resolveKeysPath(path)
	if err := cfg.loadGlobalKeys(); err != nil {
		return File{}, err
	}
	if err := cfg.validate(); err != nil {
		return File{}, err
	}
	cfg.BuildIndexes()
	return cfg, nil
}

func (c *File) BuildIndexes() {
	if len(c.Upstreams) > 0 {
		idx := make(map[string]int, len(c.Upstreams))
		for i, u := range c.Upstreams {
			if _, exists := idx[u.ID]; !exists {
				idx[u.ID] = i
			}
		}
		c.upstreamIndex = idx
		c.upstreamFirstPtr = &c.Upstreams[0]
		c.upstreamIndexLen = len(c.Upstreams)
	} else {
		c.upstreamIndex = nil
		c.upstreamFirstPtr = nil
		c.upstreamIndexLen = 0
	}
	if len(c.Channels) > 0 {
		idx := make(map[string]int, len(c.Channels))
		for i, ch := range c.Channels {
			if _, exists := idx[ch.ID]; !exists {
				idx[ch.ID] = i
			}
		}
		c.channelIndex = idx
		c.channelFirstPtr = &c.Channels[0]
		c.channelIndexLen = len(c.Channels)
	} else {
		c.channelIndex = nil
		c.channelFirstPtr = nil
		c.channelIndexLen = 0
	}
	if len(c.Security.AllowedHosts) > 0 {
		var hosts map[string]struct{}
		for _, h := range c.Security.AllowedHosts {
			h = strings.ToLower(strings.TrimSpace(h))
			if h != "" {
				if hosts == nil {
					hosts = make(map[string]struct{}, len(c.Security.AllowedHosts))
				}
				hosts[h] = struct{}{}
			}
		}
		c.explicitAllowedHosts = hosts
		c.allowedHostsFirstPtr = &c.Security.AllowedHosts[0]
		c.allowedHostsLen = len(c.Security.AllowedHosts)
	} else {
		c.explicitAllowedHosts = nil
		c.allowedHostsFirstPtr = nil
		c.allowedHostsLen = 0
	}
}

func (c *File) applyEnvOverrides() {
	if v := os.Getenv("KILN_TOKEN_PRIVATE_KEY"); v != "" {
		c.Auth.TokenPrivateKey = v
	}
	if v := os.Getenv("KILN_TOKEN_PUBLIC_KEY"); v != "" {
		c.Auth.TokenPublicKey = v
	}
	if v := os.Getenv("KILN_TOKEN_PRIVATE_KEY_FILE"); v != "" {
		c.Auth.TokenPrivateKeyFile = v
	}
	if v := os.Getenv("KILN_TOKEN_PUBLIC_KEY_FILE"); v != "" {
		c.Auth.TokenPublicKeyFile = v
	}
	if v := os.Getenv("KILN_LISTEN"); v != "" {
		c.Server.Listen = v
	}
	if v := os.Getenv("KILN_PUBLIC_BASE_URL"); v != "" {
		c.Server.PublicBaseURL = v
	}
	if v := os.Getenv("KILN_DATA_DIR"); v != "" {
		c.Server.DataDir = v
	}
	if v := os.Getenv("KILN_RESOURCE_MODE"); v != "" {
		c.Server.ResourceMode = v
	}
	if v := os.Getenv("KILN_LOG_LEVEL"); v != "" {
		c.Logging.Level = v
	}
	if v := os.Getenv("KILN_LOG_FORMAT"); v != "" {
		c.Logging.Format = v
	}
	if v := os.Getenv("KILN_LOG_COLOR"); v != "" {
		c.Logging.Color = v
	}
	switch os.Getenv("KILN_PLAY_OPEN") {
	case "1", "true", "TRUE":
		c.Security.PlayRequireAuth = Bool(false)
	case "0", "false", "FALSE":
		c.Security.PlayRequireAuth = Bool(true)
	}
}

func Bool(b bool) *bool { return &b }

func (c *File) applyDefaults() {
	if c.Server.Listen == "" {
		c.Server.Listen = "0.0.0.0:8080"
	}
	if c.Server.DataDir == "" {
		c.Server.DataDir = "./data"
	}
	if c.Server.ResourceMode == "" {
		c.Server.ResourceMode = ResourceModeAuto
	}
	if c.Server.PublicBaseURL == "" {
		c.Server.PublicBaseURL = "http://127.0.0.1:8080"
	}
	c.Server.PublicBaseURL = strings.TrimRight(c.Server.PublicBaseURL, "/")
	if c.Server.ReadTimeout <= 0 {
		c.Server.ReadTimeout = 15
	}
	if c.Server.IdleTimeout <= 0 {
		c.Server.IdleTimeout = 120
	}
	if c.Auth.TokenTTLHours <= 0 {
		c.Auth.TokenTTLHours = 24
	}
	if c.Auth.LoginRatePerMin <= 0 {
		c.Auth.LoginRatePerMin = 20
	}
	if c.Auth.TokenIssuer == "" {
		c.Auth.TokenIssuer = "kiln"
	}
	if c.Auth.TokenAudience == "" {
		c.Auth.TokenAudience = "kiln"
	}
	if c.FFmpeg.Binary == "" {
		c.FFmpeg.Binary = "ffmpeg"
	}
	if c.FFmpeg.Mode == "" {
		c.FFmpeg.Mode = FFmpegModeNative
	}
	if c.FFmpeg.DockerImage == "" {
		c.FFmpeg.DockerImage = "kiln:local"
	}
	if c.FFmpeg.HLSTime <= 0 {
		c.FFmpeg.HLSTime = 2
	}
	if c.FFmpeg.HLSListSize <= 0 {
		if c.FFmpeg.LowLatency {
			c.FFmpeg.HLSListSize = 4
		} else {
			c.FFmpeg.HLSListSize = 8
		}
	}
	if c.FFmpeg.LogLevel == "" {
		c.FFmpeg.LogLevel = "error"
	}
	if c.Packager.Engine == "" {
		c.Packager.Engine = strings.TrimSpace(os.Getenv("KILN_DEFAULT_PACKAGER_ENGINE"))
		if c.Packager.Engine == "" {
			c.Packager.Engine = EngineAuto
		}
	}
	if c.Packager.PlaylistSize <= 0 {
		c.Packager.PlaylistSize = 8
	}
	if c.Packager.PartTargetMS <= 0 {
		c.Packager.PartTargetMS = 500
	}
	if c.Packager.StartSegments <= 0 {
		c.Packager.StartSegments = 3
	}
	if c.Packager.PrefetchSegments <= 0 {
		c.Packager.PrefetchSegments = 3
	}
	if c.Packager.MaxSegmentBytes <= 0 {
		c.Packager.MaxSegmentBytes = 32 << 20
	}
	if c.Packager.GraceSec <= 0 {
		c.Packager.GraceSec = 30
	}
	if c.Packager.PrimaryTrackHoldSec <= 0 {
		c.Packager.PrimaryTrackHoldSec = 12
	}
	if c.Packager.StallTimeoutSec == 0 {
		c.Packager.StallTimeoutSec = 180
	}
	if c.Packager.FetchStallSec <= 0 {
		c.Packager.FetchStallSec = 30
	}
	if c.Packager.InflightBytes <= 0 {
		c.Packager.InflightBytes = 96 << 20
	}
	if c.Packager.RenditionIdleSec == 0 {
		c.Packager.RenditionIdleSec = 30
	}
	if c.Packager.ReanchorSec == 0 {
		c.Packager.ReanchorSec = 30
	}
	if c.Packager.ManifestFetchRetries == 0 {
		c.Packager.ManifestFetchRetries = 2
	}
	if c.Observe.TraceSampleRatio <= 0 {
		c.Observe.TraceSampleRatio = 1
	}
	if c.Observe.ServiceName == "" {
		c.Observe.ServiceName = "kiln"
	}
	if c.Debug.Pprof.Listen == "" {
		c.Debug.Pprof.Listen = "127.0.0.1:6060"
	}
	if c.Logging.Level == "" {
		c.Logging.Level = "info"
	}
	if c.Logging.Format == "" {
		c.Logging.Format = "text"
	}
	if c.Logging.Color == "" {
		c.Logging.Color = "auto"
	}
	if c.Security.MaxPlaylistBytes <= 0 {
		c.Security.MaxPlaylistBytes = 8 << 20
	}
	if c.Security.MaxBodyBytes <= 0 {
		c.Security.MaxBodyBytes = 1 << 20
	}
	if c.Egress.Default == "" {
		c.Egress.Default = "direct"
	}
	if c.Egress.PlaylistPolicy == "" {
		c.Egress.PlaylistPolicy = "rewrite"
	}
	if c.Egress.DockerProxyHost == "" {
		c.Egress.DockerProxyHost = "host.docker.internal"
	}
	if c.EPG.Cache == nil {
		cache := true
		c.EPG.Cache = &cache
	}
	if c.EPG.CacheDir == "" {
		c.EPG.CacheDir = filepath.Join(c.Server.DataDir, "epg")
	}
	if c.EPG.RefreshIntervalMin <= 0 {
		c.EPG.RefreshIntervalMin = 360
	}
	if c.EPG.MaxSourceBytes <= 0 {
		c.EPG.MaxSourceBytes = 64 << 20
	}
	if c.EPG.DefaultTimezone == "" {
		c.EPG.DefaultTimezone = "UTC"
	}
	if c.EPG.ServeTimezone == "" {
		c.EPG.ServeTimezone = "keep"
	}
	for i := range c.EPG.Sources {
		if c.EPG.Sources[i].Proxy == "" {
			c.EPG.Sources[i].Proxy = "direct"
		}
	}
	for i := range c.Resolvers {
		c.Resolvers[i].ID = strings.TrimSpace(c.Resolvers[i].ID)
		c.Resolvers[i].SourceURL = strings.TrimSpace(c.Resolvers[i].SourceURL)
		c.Resolvers[i].KeyURL = strings.TrimSpace(c.Resolvers[i].KeyURL)
		c.Resolvers[i].Proxy = strings.TrimSpace(c.Resolvers[i].Proxy)
		if c.Resolvers[i].Proxy == "" {
			c.Resolvers[i].Proxy = "direct"
		}
		if c.Resolvers[i].TimeoutMS <= 0 {
			c.Resolvers[i].TimeoutMS = 5000
		}
	}
	c.Packager.KeyResolver = strings.TrimSpace(c.Packager.KeyResolver)
	for i := range c.Channels {
		ch := &c.Channels[i]
		ch.Resolver = strings.TrimSpace(ch.Resolver)
		if ch.Ingress == "" {
			ch.Ingress = "hls"
		}
		ch.Ingress = strings.ToLower(ch.Ingress)
		if ch.IdleTimeoutSec <= 0 {
			ch.IdleTimeoutSec = 90
		}
		if ch.Ingress == "dash" {
			ch.RestartOnFailure = true
		}
		if !ch.OnDemand && !ch.Autostart {
			ch.OnDemand = true
		}
	}
}

func (c *File) resolveKeysPath(configPath string) {
	cfgDir := filepath.Dir(configPath)
	kf := strings.TrimSpace(c.Packager.KeysFile)
	c.Packager.KeysFile = kf
	if kf != "" && !filepath.IsAbs(kf) {
		c.Packager.KeysFile = filepath.Clean(filepath.Join(cfgDir, kf))
	}
}

func (c *File) loadGlobalKeys() error {
	if c.Packager.KeysFile == "" {
		return nil
	}
	keys, err := LoadKeysFile(c.Packager.KeysFile)
	if err != nil {
		return fmt.Errorf("packager.keys_file: %w", err)
	}
	c.globalKeys = keys
	return nil
}

func (c File) validate() error {
	if c.Server.MemoryLimitMB < 0 {
		return fmt.Errorf("server.memory_limit_mb must not be negative")
	}
	if int64(c.Server.MemoryLimitMB) > int64(^uint64(0)>>1)>>20 {
		return fmt.Errorf("server.memory_limit_mb is too large")
	}
	switch c.Server.ResourceMode {
	case ResourceModeAuto, ResourceModePerformance, ResourceModeConstrained:
	default:
		return fmt.Errorf("server.resource_mode must be auto, performance or constrained")
	}
	if !c.FFmpeg.Mode.Valid() {
		return fmt.Errorf("ffmpeg.mode must be native or docker")
	}
	if c.EPG.MaxRefreshConcurrency < 0 {
		return fmt.Errorf("epg.max_refresh_concurrency must not be negative")
	}
	if !ValidEngine(c.Packager.Engine) {
		return fmt.Errorf("packager.engine must be auto, native or ffmpeg")
	}
	if c.Debug.Pprof.Enabled {
		host, _, err := net.SplitHostPort(c.Debug.Pprof.Listen)
		if err != nil {
			return fmt.Errorf("debug.pprof.listen must be a loopback IP and port: %w", err)
		}
		ip := net.ParseIP(host)
		if ip == nil || !ip.IsLoopback() {
			return fmt.Errorf("debug.pprof.listen must use a loopback IP")
		}
	}
	if listen := strings.TrimSpace(c.Server.TLSListen); listen != "" {
		host, port, err := net.SplitHostPort(listen)
		if err != nil {
			return fmt.Errorf("server.tls_listen must be host:port: %w", err)
		}
		portNumber, err := strconv.ParseUint(port, 10, 16)
		if err != nil || portNumber == 0 {
			return fmt.Errorf("server.tls_listen port must be between 1 and 65535")
		}
		plainHost, plainPort, plainErr := net.SplitHostPort(strings.TrimSpace(c.Server.Listen))
		plainPortNumber, portErr := strconv.ParseUint(plainPort, 10, 16)
		hostsOverlap := strings.EqualFold(host, plainHost) || host == "" || plainHost == ""
		tlsIP, plainIP := net.ParseIP(host), net.ParseIP(plainHost)
		if tlsIP != nil && plainIP != nil {
			hostsOverlap = tlsIP.Equal(plainIP) || tlsIP.IsUnspecified() || plainIP.IsUnspecified()
		}
		if listen == strings.TrimSpace(c.Server.Listen) ||
			plainErr == nil && portErr == nil && hostsOverlap && portNumber == plainPortNumber {
			return fmt.Errorf("server.tls_listen must differ from server.listen")
		}
	}
	if len(c.Auth.Users) == 0 {
		return fmt.Errorf("auth.users must not be empty")
	}
	if c.Server.DataDir == "" &&
		c.Auth.TokenPrivateKey == "" &&
		c.Auth.TokenPrivateKeyFile == "" {
		return fmt.Errorf("auth requires token_private_key, token_private_key_file, or server.data_dir for auto-managed Ed25519 keys")
	}
	users := map[string]struct{}{}
	for _, u := range c.Auth.Users {
		if u.Username == "" || u.PasswordHash == "" {
			return fmt.Errorf("auth.users require username and password_hash")
		}
		if _, ok := users[u.Username]; ok {
			return fmt.Errorf("duplicate username %q", u.Username)
		}
		users[u.Username] = struct{}{}
		if u.Role == "" {
			return fmt.Errorf("user %q requires role", u.Username)
		}
	}
	up := map[string]Upstream{}
	for _, u := range c.Upstreams {
		if u.ID == "" || u.BaseURL == "" {
			return fmt.Errorf("upstream requires id and base_url")
		}
		if _, err := url.ParseRequestURI(u.BaseURL); err != nil {
			return fmt.Errorf("upstream %q base_url invalid: %w", u.ID, err)
		}
		up[u.ID] = u
	}
	proxyDisabled := map[string]bool{"direct": false}
	for _, p := range c.Proxies {
		if p.ID == "" || p.URL == "" {
			return fmt.Errorf("proxies require id and url")
		}
		if _, err := url.ParseRequestURI(p.URL); err != nil {
			u, e2 := url.Parse(p.URL)
			if e2 != nil || u.Scheme == "" || u.Host == "" {
				return fmt.Errorf("proxy %q url invalid: %v", p.ID, err)
			}
		}
		proxyDisabled[p.ID] = p.Disabled
	}
	resolvers := map[string]ResolverProfile{}
	for _, r := range c.Resolvers {
		if err := ValidateResolverProfile(r); err != nil {
			return err
		}
		if _, exists := resolvers[r.ID]; exists {
			return fmt.Errorf("duplicate resolver id %q", r.ID)
		}
		if r.Proxy != "auto" {
			disabled, ok := proxyDisabled[r.Proxy]
			if !ok {
				return fmt.Errorf("resolver %q references unknown proxy %q", r.ID, r.Proxy)
			}
			if !r.Disabled && disabled {
				return fmt.Errorf("resolver %q references disabled proxy %q", r.ID, r.Proxy)
			}
		}
		resolvers[r.ID] = r
	}
	if c.Packager.KeyResolver != "" {
		r, ok := resolvers[c.Packager.KeyResolver]
		if !ok {
			return fmt.Errorf("packager.key_resolver references unknown resolver %q", c.Packager.KeyResolver)
		}
		if r.Disabled {
			return fmt.Errorf("packager.key_resolver references disabled resolver %q", c.Packager.KeyResolver)
		}
		if r.KeyURL == "" {
			return fmt.Errorf("packager.key_resolver %q has no key_url", c.Packager.KeyResolver)
		}
	}
	seen := map[string]struct{}{}
	for _, ch := range c.Channels {
		if err := ValidateChannelID(ch.ID); err != nil {
			return fmt.Errorf("channel id %q invalid: %w", ch.ID, err)
		}
		if _, ok := seen[ch.ID]; ok {
			return fmt.Errorf("duplicate channel id %q", ch.ID)
		}
		seen[ch.ID] = struct{}{}
		if ch.SourceURL != "" {
			if err := ValidateSourceURL(ch.SourceURL); err != nil {
				return fmt.Errorf("channel %q source_url: %w", ch.ID, err)
			}
		} else {
			if _, ok := up[ch.Upstream]; !ok {
				return fmt.Errorf("channel %q references unknown upstream %q", ch.ID, ch.Upstream)
			}
			if ch.Path == "" {
				return fmt.Errorf("channel %q path is required", ch.ID)
			}
		}
		if ch.Resolver != "" {
			r, ok := resolvers[ch.Resolver]
			if !ok {
				return fmt.Errorf("channel %q references unknown resolver %q", ch.ID, ch.Resolver)
			}
			if !ch.Disabled && r.Disabled {
				return fmt.Errorf("channel %q references disabled resolver %q", ch.ID, ch.Resolver)
			}
		}
		switch ch.Ingress {
		case "hls", "dash":
		default:
			return fmt.Errorf("channel %q ingress must be hls or dash", ch.ID)
		}
		if ch.Ingress == "dash" && !ch.Disabled && !c.ChannelHasKeySource(ch) {
			return fmt.Errorf("channel %q dash ingress requires packager.keys_file, a key resolver, or packager.allow_clear_dash", ch.ID)
		}
		if ch.Packager != "" && !ValidEngine(ch.Packager) {
			return fmt.Errorf("channel %q packager must be auto, native or ffmpeg", ch.ID)
		}
		if err := ValidateTrackSelection(ch.Selection); err != nil {
			return fmt.Errorf("channel %q selection: %w", ch.ID, err)
		}
		if err := ValidateEngineSelection(c.EngineFor(ch), ch.Selection); err != nil {
			return fmt.Errorf("channel %q selection: %w", ch.ID, err)
		}
	}
	defaultDisabled, ok := proxyDisabled[c.Egress.Default]
	if !ok {
		return fmt.Errorf("egress.default unknown proxy %q", c.Egress.Default)
	}
	if defaultDisabled {
		return fmt.Errorf("egress.default references disabled proxy %q", c.Egress.Default)
	}
	switch c.Egress.PlaylistPolicy {
	case "rewrite", "passthrough", "auto":
	default:
		return fmt.Errorf("egress.playlist_policy must be rewrite|passthrough|auto")
	}
	for _, rule := range c.Egress.Rules {
		if rule.Proxy == "" {
			return fmt.Errorf("egress rule requires proxy")
		}
		disabled, ok := proxyDisabled[rule.Proxy]
		if !ok {
			return fmt.Errorf("egress rule references unknown proxy %q", rule.Proxy)
		}
		if rule.Disabled {
			continue
		}
		if disabled {
			return fmt.Errorf("egress rule references disabled proxy %q", rule.Proxy)
		}
		if strings.TrimSpace(rule.Pattern) == "" {
			return fmt.Errorf("egress rule requires pattern")
		}
		kind := rule.Kind
		if kind == "" {
			kind = "host_suffix"
		}
		switch kind {
		case "host_suffix", "host_exact", "channel_id":
		case "host_regex", "url_regex":
			if _, err := regexp.Compile(rule.Pattern); err != nil {
				return fmt.Errorf("egress rule pattern: %w", err)
			}
		default:
			return fmt.Errorf("egress rule has invalid kind %q", rule.Kind)
		}
	}
	if c.EPG.ServeTimezone != "keep" {
		return fmt.Errorf("epg.serve_timezone must be keep")
	}
	if c.Packager.PartTargetMS < 100 || c.Packager.PartTargetMS > 5000 {
		return fmt.Errorf("packager.part_target_ms must be between 100 and 5000")
	}
	if c.Packager.RenditionIdleSec > 86400 {
		return fmt.Errorf("packager.rendition_idle_sec must not exceed 86400")
	}
	if c.Packager.ReanchorSec > 3600 {
		return fmt.Errorf("packager.reanchor_sec must not exceed 3600")
	}
	if c.Packager.SegmentFetchCapSec > 3600 {
		return fmt.Errorf("packager.segment_fetch_cap_sec must not exceed 3600")
	}
	if c.Packager.ManifestFetchRetries > 10 {
		return fmt.Errorf("packager.manifest_fetch_retries must not exceed 10")
	}
	if c.Observe.TraceSampleRatio < 0 || c.Observe.TraceSampleRatio > 1 {
		return fmt.Errorf("observe.trace_sample_ratio must be between 0 and 1")
	}
	if c.Observe.OTLPEndpoint != "" {
		u, err := url.ParseRequestURI(c.Observe.OTLPEndpoint)
		if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
			return fmt.Errorf("observe.otlp_endpoint invalid")
		}
	}
	if _, err := LoadLocation(c.EPG.DefaultTimezone); err != nil {
		return fmt.Errorf("epg.default_timezone invalid: %w", err)
	}
	epgIDs := map[string]struct{}{}
	for _, source := range c.EPG.Sources {
		if source.ID == "" {
			return fmt.Errorf("epg source requires id")
		}
		if _, exists := epgIDs[source.ID]; exists {
			return fmt.Errorf("duplicate epg source id %q", source.ID)
		}
		epgIDs[source.ID] = struct{}{}
		if source.URL != "" {
			u, err := url.ParseRequestURI(source.URL)
			if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
				return fmt.Errorf("epg source %q url invalid", source.ID)
			}
		}
		if source.Timezone != "" {
			if _, err := LoadLocation(source.Timezone); err != nil {
				return fmt.Errorf("epg source %q timezone invalid: %w", source.ID, err)
			}
		}
		if source.Proxy != "auto" {
			if _, ok := proxyDisabled[source.Proxy]; !ok {
				return fmt.Errorf("epg source %q references unknown proxy %q", source.ID, source.Proxy)
			}
		}
	}
	return nil
}

func ValidateChannelID(id string) error {
	if id == "" {
		return fmt.Errorf("is required")
	}
	if id == "." || id == ".." {
		return fmt.Errorf("uses a reserved value")
	}
	for _, char := range id {
		if char == '/' || char == '\\' || unicode.IsControl(char) {
			return fmt.Errorf("must not contain path separators or control characters")
		}
	}
	return nil
}

func ParseSourceURL(raw string) (*url.URL, error) {
	u, err := url.ParseRequestURI(strings.TrimSpace(raw))
	if err != nil || u.Host == "" {
		return u, fmt.Errorf("must be an absolute URL")
	}
	if u.Scheme != "http" && u.Scheme != "https" {
		return u, fmt.Errorf("scheme must be http or https")
	}
	if u.Fragment != "" {
		return u, fmt.Errorf("fragment is not allowed")
	}
	return u, nil
}

func ValidateSourceURL(raw string) error {
	_, err := ParseSourceURL(raw)
	return err
}

func NormalizeResolverProfile(r ResolverProfile) ResolverProfile {
	r.ID = strings.TrimSpace(r.ID)
	r.Name = strings.TrimSpace(r.Name)
	r.SourceURL = strings.TrimSpace(r.SourceURL)
	r.KeyURL = strings.TrimSpace(r.KeyURL)
	r.Proxy = strings.TrimSpace(r.Proxy)
	if r.Proxy == "" {
		r.Proxy = "direct"
	}
	if r.TimeoutMS <= 0 {
		r.TimeoutMS = 5000
	}
	return r
}

func ValidateResolverProfile(r ResolverProfile) error {
	r = NormalizeResolverProfile(r)
	if err := ValidateChannelID(r.ID); err != nil {
		return fmt.Errorf("resolver id %q invalid: %w", r.ID, err)
	}
	if strings.EqualFold(r.ID, "default") || strings.EqualFold(r.ID, "test") {
		return fmt.Errorf("resolver id %q is reserved", r.ID)
	}
	if r.SourceURL == "" && r.KeyURL == "" {
		return fmt.Errorf("resolver %q requires source_url or key_url", r.ID)
	}
	if r.SourceURL != "" {
		if err := ValidateSourceURL(r.SourceURL); err != nil {
			return fmt.Errorf("resolver %q source_url: %w", r.ID, err)
		}
	}
	if r.KeyURL != "" {
		if err := ValidateSourceURL(r.KeyURL); err != nil {
			return fmt.Errorf("resolver %q key_url: %w", r.ID, err)
		}
	}
	if r.TimeoutMS < 100 || r.TimeoutMS > 60000 {
		return fmt.Errorf("resolver %q timeout_ms must be between 100 and 60000", r.ID)
	}
	for k, v := range r.Headers {
		if strings.TrimSpace(k) == "" {
			return fmt.Errorf("resolver %q header name is empty", r.ID)
		}
		for _, ch := range k + v {
			if ch == '\r' || ch == '\n' {
				return fmt.Errorf("resolver %q header contains CR/LF", r.ID)
			}
		}
	}
	return nil
}

func ValidateTrackSelection(selection TrackSelection) error {
	if !validSelectionMode(selection.Video.Mode, "", "auto", "cap", "exact") {
		return fmt.Errorf("video mode must be auto, cap or exact")
	}
	if !validSelectionMode(selection.Audio.Mode, "", "auto", "prefer", "only") {
		return fmt.Errorf("audio mode must be auto, prefer or only")
	}
	if !validSelectionMode(selection.Subtitles.Mode, "", "auto", "off", "prefer", "only") {
		return fmt.Errorf("subtitle mode must be auto, off, prefer or only")
	}
	if strings.EqualFold(strings.TrimSpace(selection.Video.Mode), "exact") && emptyTrackSelector(selection.Video.Track) {
		return fmt.Errorf("exact video mode requires a track selector")
	}
	if strings.EqualFold(strings.TrimSpace(selection.Audio.Mode), "only") && emptyTrackSelector(selection.Audio.Track) {
		return fmt.Errorf("audio-only mode requires a track selector")
	}
	if mode := strings.ToLower(strings.TrimSpace(selection.Subtitles.Mode)); (mode == "prefer" || mode == "only") && emptyTrackSelector(selection.Subtitles.Track) {
		return fmt.Errorf("explicit subtitle mode requires a track selector")
	}
	for _, selector := range []TrackSelector{selection.Video.Track, selection.Audio.Track, selection.Subtitles.Track} {
		for _, value := range []string{
			selector.Key, selector.AdaptationSetID, selector.RepresentationID,
			selector.Language, selector.Role, selector.Codec, selector.FrameRate,
		} {
			if len(value) > 512 {
				return fmt.Errorf("track selector value is too long")
			}
			for _, r := range value {
				if unicode.IsControl(r) {
					return fmt.Errorf("track selector contains control characters")
				}
			}
		}
	}
	return nil
}

func ValidateEngineSelection(engine string, selection TrackSelection) error {
	if !strings.EqualFold(strings.TrimSpace(engine), EngineFFmpeg) {
		return nil
	}
	if mode := strings.ToLower(strings.TrimSpace(selection.Subtitles.Mode)); mode == "prefer" || mode == "only" {
		return fmt.Errorf("ffmpeg engine cannot honor an explicit subtitle selection; use auto or off")
	}
	return nil
}

func emptyTrackSelector(selector TrackSelector) bool {
	return strings.TrimSpace(selector.Key) == "" && strings.TrimSpace(selector.AdaptationSetID) == "" &&
		strings.TrimSpace(selector.RepresentationID) == "" && strings.TrimSpace(selector.Language) == "" &&
		strings.TrimSpace(selector.Role) == "" && strings.TrimSpace(selector.Codec) == "" &&
		selector.Height <= 0 && strings.TrimSpace(selector.FrameRate) == ""
}

func validSelectionMode(value string, allowed ...string) bool {
	value = strings.ToLower(strings.TrimSpace(value))
	for _, candidate := range allowed {
		if value == candidate {
			return true
		}
	}
	return false
}

func (c File) UpstreamByID(id string) (Upstream, bool) {
	if len(c.Upstreams) == 0 {
		return Upstream{}, false
	}
	if c.upstreamIndex != nil && c.upstreamIndexLen == len(c.Upstreams) && c.upstreamFirstPtr == &c.Upstreams[0] {
		if idx, ok := c.upstreamIndex[id]; ok && c.Upstreams[idx].ID == id {
			return c.Upstreams[idx], true
		}
		return Upstream{}, false
	}
	for _, u := range c.Upstreams {
		if u.ID == id {
			return u, true
		}
	}
	return Upstream{}, false
}

func (c File) ChannelByID(id string) (Channel, bool) {
	if len(c.Channels) == 0 {
		return Channel{}, false
	}
	if c.channelIndex != nil && c.channelIndexLen == len(c.Channels) && c.channelFirstPtr == &c.Channels[0] {
		if idx, ok := c.channelIndex[id]; ok && c.Channels[idx].ID == id {
			return c.Channels[idx], true
		}
		return Channel{}, false
	}
	for _, ch := range c.Channels {
		if ch.ID == id {
			return ch, true
		}
	}
	return Channel{}, false
}

func (c File) ActiveChannels() []Channel {
	out := make([]Channel, 0, len(c.Channels))
	for _, ch := range c.Channels {
		if !ch.Disabled {
			out = append(out, ch)
		}
	}
	return out
}

func (c File) AllowedHostSet() map[string]struct{} {
	out := make(map[string]struct{}, len(c.Security.AllowedHosts)+len(c.Upstreams)+len(c.Channels))
	for _, h := range c.Security.AllowedHosts {
		h = strings.ToLower(strings.TrimSpace(h))
		if h != "" {
			out[h] = struct{}{}
		}
	}
	for _, u := range c.Upstreams {
		pu, err := url.Parse(u.BaseURL)
		if err != nil {
			continue
		}
		host := strings.ToLower(pu.Hostname())
		if host != "" {
			out[host] = struct{}{}
		}
	}
	for _, channel := range c.Channels {
		source, err := url.Parse(channel.SourceURL)
		if err != nil {
			continue
		}
		host := strings.ToLower(source.Hostname())
		if host != "" {
			out[host] = struct{}{}
		}
	}
	return out
}

func (c File) ExplicitAllowedHostSet() map[string]struct{} {
	if len(c.Security.AllowedHosts) == 0 {
		return nil
	}
	if c.allowedHostsLen == len(c.Security.AllowedHosts) && c.allowedHostsFirstPtr == &c.Security.AllowedHosts[0] {
		return c.explicitAllowedHosts
	}
	var out map[string]struct{}
	for _, h := range c.Security.AllowedHosts {
		h = strings.ToLower(strings.TrimSpace(h))
		if h != "" {
			if out == nil {
				out = make(map[string]struct{}, len(c.Security.AllowedHosts))
			}
			out[h] = struct{}{}
		}
	}
	return out
}
