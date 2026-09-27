package epg

import (
	"strings"
	"unicode"
)

type MatchStatus string

const (
	MatchMatched   MatchStatus = "matched"
	MatchSuggested MatchStatus = "suggested"
	MatchUnmatched MatchStatus = "unmatched"
)

type ChannelRef struct {
	ID        string `json:"id"`
	Title     string `json:"title,omitempty"`
	LogoURL   string `json:"logo_url,omitempty"`
	EPGID     string `json:"epg_id,omitempty"`
	EPGName   string `json:"epg_name,omitempty"`
	EPGSource string `json:"epg_source,omitempty"`
}

type MatchCandidate struct {
	SourceID  string   `json:"source_id"`
	ChannelID string   `json:"channel_id"`
	Name      string   `json:"name,omitempty"`
	Names     []string `json:"names,omitempty"`
}

type MatchResult struct {
	ChannelID  string           `json:"channel_id"`
	Status     MatchStatus      `json:"status"`
	Match      *MatchCandidate  `json:"match,omitempty"`
	Candidates []MatchCandidate `json:"candidates,omitempty"`
	Logos      []LogoCandidate  `json:"logo_candidates,omitempty"`
}

func foldBroadcastRune(r rune) rune {
	switch r {
	case '綫', '線':
		return '线'
	case '臺', '檯':
		return '台'
	case '無':
		return '无'
	case '聞':
		return '闻'
	case '視':
		return '视'
	case '頻':
		return '频'
	case '華':
		return '华'
	case '衛':
		return '卫'
	case '國':
		return '国'
	case '廣':
		return '广'
	case '東':
		return '东'
	case '鳳':
		return '凤'
	case '灣':
		return '湾'
	case '財':
		return '财'
	case '經':
		return '经'
	case '濟':
		return '济'
	case '體':
		return '体'
	case '綜':
		return '综'
	case '藝':
		return '艺'
	case '兒':
		return '儿'
	case '樂':
		return '乐'
	case '電':
		return '电'
	case '劇':
		return '剧'
	case '場':
		return '场'
	case '資':
		return '资'
	case '訊':
		return '讯'
	case '粵':
		return '粤'
	case '麗':
		return '丽'
	case '門':
		return '门'
	case '亞':
		return '亚'
	case '歐':
		return '欧'
	case '動':
		return '动'
	case '畫':
		return '画'
	case '戲':
		return '戏'
	case '寶':
		return '宝'
	case '島':
		return '岛'
	case '馬':
		return '马'
	default:
		return r
	}
}

var removableBroadcastSuffixes = []string{
	"超高清", "ultrahd", "fullhd", "高清", "uhd", "fhd", "hd", "8k", "4k",
}

func NormalizeName(value string) string {
	if value == "" {
		return ""
	}
	cleanLowerASCII := true
	for i := 0; i < len(value); i++ {
		c := value[i]
		if c >= 0x80 || c <= ' ' || (c >= 'A' && c <= 'Z') {
			cleanLowerASCII = false
			break
		}
	}
	var normalized string
	if cleanLowerASCII {
		normalized = value
	} else {
		var folded strings.Builder
		folded.Grow(len(value))
		hasUnicodeUpper := false
		for _, current := range value {
			if current < 0x80 {
				if current == ' ' || current == '\t' || current == '\n' || current == '\r' || current == '\v' || current == '\f' {
					continue
				}
				if current >= 'A' && current <= 'Z' {
					current += 'a' - 'A'
				}
				folded.WriteByte(byte(current))
				continue
			}
			switch {
			case current == '\u3000':
				continue
			case current >= '\uff01' && current <= '\uff5e':
				current -= '\ufee0'
				if current >= 'A' && current <= 'Z' {
					current += 'a' - 'A'
				}
				folded.WriteByte(byte(current))
				continue
			case current >= 0x4e00:
				current = foldBroadcastRune(current)
			}
			if unicode.IsSpace(current) {
				continue
			}
			if unicode.IsUpper(current) {
				hasUnicodeUpper = true
			}
			folded.WriteRune(current)
		}
		normalized = folded.String()
		if hasUnicodeUpper {
			normalized = strings.ToLower(normalized)
		}
	}
	for {
		before := normalized
		for _, suffix := range removableBroadcastSuffixes {
			if strings.HasSuffix(normalized, suffix) {
				normalized = strings.TrimRight(strings.TrimSuffix(normalized, suffix), "-_")
				break
			}
		}
		if normalized == before {
			return normalized
		}
	}
}

func (s *Service) matchChannel(channel ChannelRef) (MatchResult, []storedChannel, error) {
	queryName := firstNonEmpty(channel.EPGName, channel.Title)
	normalizedQuery := NormalizeName(queryName)
	result := MatchResult{
		ChannelID: channel.ID,
		Status:    MatchUnmatched,
		Logos:     logoCandidatesNormalized(normalizedQuery),
	}
	if s.store == nil {
		return result, nil, s.storeErr
	}
	sources := s.matchableSources(channel.EPGSource)
	if len(sources) == 0 {
		return result, nil, nil
	}
	if channel.EPGID != "" {
		matches := make([]storedChannel, 0, len(sources))
		for _, source := range sources {
			stored, found, err := s.store.channelByID(source, channel.EPGID)
			if err != nil {
				return result, nil, err
			}
			if found {
				matches = append(matches, stored)
			}
		}
		if len(matches) > 0 {
			result.Status = MatchMatched
			result.Candidates = candidatesFor(matches)
			result.Match = &result.Candidates[0]
			if len(result.Logos) == 0 {
				result.Logos = LogoCandidates(result.Candidates[0].Name)
			}
			return result, matches, nil
		}
	}

	if normalizedQuery == "" {
		return result, nil, nil
	}
	var matches []storedChannel
	for _, source := range sources {
		stored, err := s.store.channelsByName(source, normalizedQuery)
		if err != nil {
			return result, nil, err
		}
		matches = append(matches, stored...)
	}
	if len(matches) > 0 {
		result.Status = MatchSuggested
		result.Candidates = candidatesFor(matches)
	}
	return result, matches, nil
}

func (s *Service) matchChannelSource(channel ChannelRef, sources []string) (storedChannel, bool, error) {
	if s.store == nil {
		return storedChannel{}, false, s.storeErr
	}
	if channel.EPGID == "" || len(sources) == 0 {
		return storedChannel{}, false, nil
	}
	for _, sourceID := range sources {
		if channel.EPGSource != "" && sourceID != channel.EPGSource {
			continue
		}
		stored, found, err := s.store.channelByID(sourceID, channel.EPGID)
		if err != nil {
			return storedChannel{}, false, err
		}
		if found {
			return stored, true, nil
		}
	}
	return storedChannel{}, false, nil
}

func (s *Service) matchableSources(sourceID string) []string {
	s.mu.RLock()
	defer s.mu.RUnlock()
	sources := make([]string, 0, len(s.config.Sources))
	for _, source := range s.config.Sources {
		if sourceID != "" && source.ID != sourceID {
			continue
		}
		sources = append(sources, source.ID)
	}
	return sources
}

func candidatesFor(matches []storedChannel) []MatchCandidate {
	candidates := make([]MatchCandidate, 0, len(matches))
	for _, stored := range matches {
		names := make([]string, 0, len(stored.DisplayNames))
		for _, name := range stored.DisplayNames {
			if name.Value != "" {
				names = append(names, name.Value)
			}
		}
		candidate := MatchCandidate{SourceID: stored.SourceID, ChannelID: stored.ChannelID, Names: names}
		if len(names) > 0 {
			candidate.Name = names[0]
		}
		candidates = append(candidates, candidate)
	}
	return candidates
}

func firstNonEmpty(values ...string) string {
	for _, value := range values {
		if strings.TrimSpace(value) != "" {
			return value
		}
	}
	return ""
}
