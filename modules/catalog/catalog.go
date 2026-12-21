package catalog

import (
	"fmt"
	"net/url"
	"strings"

	"github.com/babywbx/kiln/modules/channelconfig"
	"github.com/babywbx/kiln/modules/config"
	"github.com/babywbx/kiln/modules/epg"
	"github.com/babywbx/kiln/modules/mediaurl"
	"github.com/babywbx/kiln/modules/store"
)

type Service struct {
	cfg    config.File
	db     *store.DB
	byID   map[string]int
	active []config.Channel
}

type ChannelView struct {
	ID                      string   `json:"id"`
	Title                   string   `json:"title"`
	Group                   string   `json:"group,omitempty"`
	LogoURL                 string   `json:"logo_url,omitempty"`
	EPGID                   string   `json:"epg_id,omitempty"`
	EPGName                 string   `json:"epg_name,omitempty"`
	EPGSource               string   `json:"epg_source,omitempty"`
	Ingress                 string   `json:"ingress"`
	OnDemand                bool     `json:"on_demand"`
	Autostart               bool     `json:"autostart"`
	SourceURL               string   `json:"source_url,omitempty"`
	Upstream                string   `json:"upstream,omitempty"`
	Path                    string   `json:"path,omitempty"`
	Disabled                bool     `json:"disabled,omitempty"`
	PreferH                 int      `json:"prefer_height,omitempty"`
	PreferredAudioLanguages []string `json:"preferred_audio_languages,omitempty"`
	SortOrder               int      `json:"sort_order"`
	Revision                int64    `json:"revision,omitempty"`
	PlayURL                 string   `json:"play_url,omitempty"`
}

func New(cfg config.File, db *store.DB) *Service {
	cfg.BuildIndexes()
	var byID map[string]int
	var active []config.Channel
	if db == nil && len(cfg.Channels) > 0 {
		byID = make(map[string]int, len(cfg.Channels))
		active = make([]config.Channel, 0, len(cfg.Channels))
		for i, ch := range cfg.Channels {
			if _, exists := byID[ch.ID]; !exists {
				byID[ch.ID] = i
			}
			if !ch.Disabled {
				active = append(active, ch)
			}
		}
	}
	return &Service{cfg: cfg, db: db, byID: byID, active: active}
}

func (s *Service) Config() config.File { return s.cfg }
func (s *Service) DB() *store.DB       { return s.db }

func (s *Service) PublicBase() string {
	if s.db != nil {
		if v, ok, err := s.db.GetSetting("public_base_url"); err == nil && ok && strings.TrimSpace(v) != "" {
			return strings.TrimRight(strings.TrimSpace(v), "/")
		}
	}
	return s.cfg.Server.PublicBaseURL
}

func (s *Service) ActiveChannels() []config.Channel {
	channels, err := s.List(false)
	if err != nil {
		return s.cfg.ActiveChannels()
	}
	return channels
}

func (s *Service) List(includeDisabled bool) ([]config.Channel, error) {
	if s.db == nil {
		if includeDisabled {
			return append([]config.Channel(nil), s.cfg.Channels...), nil
		}
		return append([]config.Channel(nil), s.active...), nil
	}
	return s.db.ListChannels(includeDisabled)
}

func (s *Service) ListViews(publicBase string, includeDisabled, includeSource bool) ([]ChannelView, error) {
	if s.db != nil {
		rows, err := s.db.ListChannelRows(includeDisabled)
		if err != nil {
			return nil, err
		}
		out := make([]ChannelView, 0, len(rows))
		for _, row := range rows {
			ch := row.Channel
			title := ch.Title
			if title == "" {
				title = ch.ID
			}
			view := ChannelView{
				ID: ch.ID, Title: title, Group: ch.Group, LogoURL: ch.LogoURL,
				EPGID: ch.EPGID, EPGName: ch.EPGName, EPGSource: ch.EPGSource,
				Ingress: ch.Ingress, OnDemand: ch.OnDemand, Autostart: ch.Autostart,
				Disabled:  ch.Disabled,
				SortOrder: row.SortOrder, Revision: row.Revision,
			}
			if includeSource {
				view.SourceURL = ch.SourceURL
				view.Upstream = ch.Upstream
				view.Path = ch.Path
				view.PreferH = ch.PreferHeight
				view.PreferredAudioLanguages = append([]string(nil), ch.PreferredAudioLanguages...)
			}
			if publicBase != "" && !ch.Disabled {
				view.PlayURL = publicBase + "/v1/play/" + ch.ID + "/index.m3u8"
			}
			out = append(out, view)
		}
		return out, nil
	}
	chs, err := s.List(includeDisabled)
	if err != nil {
		return nil, err
	}
	out := make([]ChannelView, 0, len(chs))
	for i, ch := range chs {
		title := ch.Title
		if title == "" {
			title = ch.ID
		}
		view := ChannelView{
			ID: ch.ID, Title: title, Group: ch.Group, LogoURL: ch.LogoURL,
			EPGID: ch.EPGID, EPGName: ch.EPGName, EPGSource: ch.EPGSource,
			Ingress: ch.Ingress, OnDemand: ch.OnDemand, Autostart: ch.Autostart,
			Disabled:  ch.Disabled,
			SortOrder: i,
		}
		if includeSource {
			view.SourceURL = ch.SourceURL
			view.Upstream = ch.Upstream
			view.Path = ch.Path
			view.PreferH = ch.PreferHeight
			view.PreferredAudioLanguages = append([]string(nil), ch.PreferredAudioLanguages...)
		}
		if publicBase != "" && !ch.Disabled {
			view.PlayURL = publicBase + "/v1/play/" + ch.ID + "/index.m3u8"
		}
		out = append(out, view)
	}
	return out, nil
}

func (s *Service) Reorder(ids []string) error {
	if s.db == nil {
		return fmt.Errorf("store not available")
	}
	return s.db.ReorderChannels(ids)
}

func (s *Service) ReorderIfRevisions(ids []string, revisions map[string]int64) error {
	if s.db == nil {
		return fmt.Errorf("store not available")
	}
	return s.db.ReorderChannelsIfRevisions(ids, revisions)
}

func (s *Service) Get(id string) (config.Channel, bool) {
	if s.db != nil {
		ch, ok, err := s.db.GetChannel(id)
		if err != nil || !ok || ch.Disabled {
			return config.Channel{}, false
		}
		return ch, true
	}
	idx, ok := s.byID[id]
	if !ok {
		return config.Channel{}, false
	}
	ch := s.cfg.Channels[idx]
	if ch.Disabled {
		return config.Channel{}, false
	}
	return ch, true
}

func (s *Service) GetAny(id string) (config.Channel, bool) {
	if s.db != nil {
		ch, ok, err := s.db.GetChannel(id)
		if err != nil || !ok {
			return config.Channel{}, false
		}
		return ch, true
	}
	idx, ok := s.byID[id]
	if !ok {
		return config.Channel{}, false
	}
	return s.cfg.Channels[idx], true
}

func (s *Service) Upsert(ch config.Channel) error {
	if s.db == nil {
		return fmt.Errorf("store not available")
	}
	ch, err := s.PrepareChannel(ch)
	if err != nil {
		return err
	}
	return s.db.UpsertChannel(ch)
}

func (s *Service) UpsertIfRevision(ch config.Channel, expectedRevision int64) error {
	if s.db == nil {
		return fmt.Errorf("store not available")
	}
	ch, err := s.PrepareChannel(ch)
	if err != nil {
		return err
	}
	return s.db.UpsertChannelIfRevision(ch, expectedRevision)
}

func (s *Service) PrepareChannel(ch config.Channel) (config.Channel, error) {
	ch = normalizeChannel(ch)
	hasKeySource, err := s.validateChannelResolver(ch)
	if err != nil {
		return config.Channel{}, err
	}
	if err := store.ValidateChannel(ch, s.cfg.Upstreams, hasKeySource); err != nil {
		return config.Channel{}, err
	}
	return ch, nil
}

func (s *Service) UpsertBatchIfRevisions(channels []config.Channel, revisions map[string]int64) error {
	if s.db == nil {
		return fmt.Errorf("store not available")
	}
	normalized := make([]config.Channel, 0, len(channels))
	for _, ch := range channels {
		ch = normalizeChannel(ch)
		hasKeySource, err := s.validateChannelResolver(ch)
		if err != nil {
			return err
		}
		if err := store.ValidateChannel(ch, s.cfg.Upstreams, hasKeySource); err != nil {
			return err
		}
		normalized = append(normalized, ch)
	}
	return s.db.UpsertChannelsIfRevisions(normalized, revisions)
}

func (s *Service) lookupResolver(id string) (config.ResolverProfile, bool, error) {
	id = strings.TrimSpace(id)
	if id == "" {
		return config.ResolverProfile{}, false, nil
	}
	if s.db != nil {
		row, ok, err := s.db.GetResolverProfileRow(id)
		if err != nil {
			return config.ResolverProfile{}, false, err
		}
		if ok {
			return row.Profile, true, nil
		}
	}
	r, ok := s.cfg.ResolverByID(id)
	return r, ok, nil
}

func (s *Service) defaultKeyResolverID() string {
	if s.db != nil {
		if val, ok, err := s.db.GetSetting("default_key_resolver"); err == nil && ok && strings.TrimSpace(val) != "" {
			return strings.TrimSpace(val)
		}
	}
	return strings.TrimSpace(s.cfg.Packager.KeyResolver)
}

func (s *Service) ChannelHasKeySource(ch config.Channel) bool {
	if s.cfg.HasGlobalKeys() || s.cfg.Packager.AllowClearDASH {
		return true
	}
	if ch.Resolver != "" {
		if r, ok, err := s.lookupResolver(ch.Resolver); err == nil && ok && !r.Disabled && r.KeyURL != "" {
			return true
		}
	}
	if def := s.defaultKeyResolverID(); def != "" {
		if r, ok, err := s.lookupResolver(def); err == nil && ok && !r.Disabled && r.KeyURL != "" {
			return true
		}
	}
	return false
}

func (s *Service) validateChannelResolver(ch config.Channel) (bool, error) {
	if ch.Resolver != "" {
		r, ok, err := s.lookupResolver(ch.Resolver)
		if err != nil {
			return false, err
		}
		if !ok {
			return false, fmt.Errorf("resolver: unknown resolver %q", ch.Resolver)
		}
		if !ch.Disabled && r.Disabled {
			return false, fmt.Errorf("resolver: resolver %q is disabled", ch.Resolver)
		}
	}
	return s.ChannelHasKeySource(ch), nil
}

func NormalizeChannel(ch config.Channel) config.Channel {
	return normalizeChannel(ch)
}

func ParseRunMode(raw string) (string, bool, bool, bool) {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "ondemand", "on-demand", "on_demand":
		return "ondemand", true, false, true
	case "persistent":
		return "persistent", false, true, true
	case "prewarm":
		return "prewarm", true, true, true
	default:
		return "", false, false, false
	}
}

func normalizeChannel(ch config.Channel) config.Channel {
	ch.SourceURL = strings.TrimSpace(ch.SourceURL)
	ch.Resolver = strings.TrimSpace(ch.Resolver)
	if ch.Ingress == "" {
		ch.Ingress = "hls"
	}
	ch.Ingress = strings.ToLower(ch.Ingress)
	ch.Packager = strings.ToLower(strings.TrimSpace(ch.Packager))
	if !config.ValidEngine(ch.Packager) {
		ch.Packager = ""
	}
	if ch.IdleTimeoutSec <= 0 {
		ch.IdleTimeoutSec = 90
	}
	if ch.Ingress == "dash" {
		ch.RestartOnFailure = true
	}
	for i := range ch.PreferredAudioLanguages {
		ch.PreferredAudioLanguages[i] = strings.TrimSpace(ch.PreferredAudioLanguages[i])
	}
	ch.Selection.Video.Mode = strings.ToLower(strings.TrimSpace(ch.Selection.Video.Mode))
	ch.Selection.Audio.Mode = strings.ToLower(strings.TrimSpace(ch.Selection.Audio.Mode))
	ch.Selection.Subtitles.Mode = strings.ToLower(strings.TrimSpace(ch.Selection.Subtitles.Mode))
	trimSelector := func(selector *config.TrackSelector) {
		selector.Key = strings.TrimSpace(selector.Key)
		selector.AdaptationSetID = strings.TrimSpace(selector.AdaptationSetID)
		selector.RepresentationID = strings.TrimSpace(selector.RepresentationID)
		selector.Language = strings.TrimSpace(selector.Language)
		selector.Role = strings.TrimSpace(selector.Role)
		selector.Codec = strings.TrimSpace(selector.Codec)
		selector.FrameRate = strings.TrimSpace(selector.FrameRate)
	}
	trimSelector(&ch.Selection.Video.Track)
	trimSelector(&ch.Selection.Audio.Track)
	trimSelector(&ch.Selection.Subtitles.Track)
	if !ch.OnDemand && !ch.Autostart {
		ch.OnDemand = true
	}
	return ch
}

func (s *Service) Delete(id string) error {
	if s.db == nil {
		return fmt.Errorf("store not available")
	}
	return s.db.DeleteChannel(id)
}

func (s *Service) DeleteIfRevision(id string, expectedRevision int64) error {
	if s.db == nil {
		return fmt.Errorf("store not available")
	}
	return s.db.DeleteChannelIfRevision(id, expectedRevision)
}

func (s *Service) SetAllDisabled(disabled bool) ([]string, error) {
	if s.db == nil {
		return nil, fmt.Errorf("store not available")
	}
	return s.db.SetAllChannelsDisabled(disabled)
}

func (s *Service) SetRunMode(mode string, filter store.ChannelRunModeFilter) (int, []string, error) {
	if s.db == nil {
		return 0, nil, fmt.Errorf("store not available")
	}
	_, onDemand, autostart, ok := ParseRunMode(mode)
	if !ok {
		return 0, nil, fmt.Errorf("invalid run mode %q", mode)
	}
	return s.db.SetChannelsRunMode(onDemand, autostart, filter)
}

func (s *Service) SourceURL(ch config.Channel) (string, error) {
	return channelconfig.SourceURL(s.cfg, ch)
}

func (s *Service) Upstream(ch config.Channel) (config.Upstream, error) {
	return channelconfig.Upstream(s.cfg, ch)
}

func (s *Service) Upstreams() []config.Upstream {
	return append([]config.Upstream(nil), s.cfg.Upstreams...)
}

func (s *Service) M3U(channels []config.Channel, publicBase, playPathPrefix, token, epgURL string) string {
	return channelconfig.M3U(channels, channelconfig.M3UOptions{
		PublicBase: publicBase, PlayPathPrefix: playPathPrefix, Token: token, EPGURL: epgURL,
		FallbackLogo: func(channel config.Channel, title string) string {
			logoName := channel.EPGName
			if logoName == "" {
				logoName = title
			}
			if candidates := epg.LogoCandidates(logoName); len(candidates) > 0 {
				return strings.TrimRight(publicBase, "/") + "/v1/logo/" + url.PathEscape(channel.ID)
			}
			return ""
		},
	})
}

func (s *Service) FilterByIDs(all []config.Channel, ids []string) []config.Channel {
	return channelconfig.FilterByIDs(all, ids)
}

func JoinURL(base, p string) string {
	return channelconfig.JoinURL(base, p)
}

func ResolveRef(baseURL, ref string) (string, error) {
	return mediaurl.ResolveRef(baseURL, ref)
}
