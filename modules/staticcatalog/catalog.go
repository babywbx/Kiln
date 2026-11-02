package staticcatalog

import (
	"github.com/babywbx/kiln/modules/channelconfig"
	"github.com/babywbx/kiln/modules/config"
)

type Service struct {
	cfg    config.File
	byID   map[string]int
	active []config.Channel
}

func New(cfg config.File) *Service {
	cfg.BuildIndexes()
	var byID map[string]int
	var active []config.Channel
	if len(cfg.Channels) > 0 {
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
	return &Service{cfg: cfg, byID: byID, active: active}
}

func (s *Service) Config() config.File {
	return s.cfg
}

func (s *Service) Get(id string) (config.Channel, bool) {
	idx, ok := s.byID[id]
	if !ok {
		return config.Channel{}, false
	}
	channel := s.cfg.Channels[idx]
	if channel.Disabled {
		return config.Channel{}, false
	}
	return channel, true
}

func (s *Service) List() []config.Channel {
	return append([]config.Channel(nil), s.active...)
}

func (s *Service) ActiveChannels() []config.Channel {
	return append([]config.Channel(nil), s.active...)
}

func (s *Service) FilterByIDs(channels []config.Channel, ids []string) []config.Channel {
	return channelconfig.FilterByIDs(channels, ids)
}

func (s *Service) Playlist(channels []config.Channel, token string) string {
	return channelconfig.M3U(channels, channelconfig.M3UOptions{
		PublicBase: s.cfg.Server.PublicBaseURL, PlayPathPrefix: "/v1/play/", Token: token,
	})
}

func (s *Service) SourceURL(channel config.Channel) (string, error) {
	return channelconfig.SourceURL(s.cfg, channel)
}

func (s *Service) Upstream(channel config.Channel) (config.Upstream, error) {
	return channelconfig.Upstream(s.cfg, channel)
}
