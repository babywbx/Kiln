package catalog

import (
	"fmt"
	"net/url"
	"path"
	"strconv"
	"strings"
	"unicode"

	"github.com/babywbx/kiln/modules/config"
)

type ImportAction string

const (
	ImportCreate ImportAction = "create"
	ImportUpdate ImportAction = "update"
	ImportSkip   ImportAction = "skip"
)

type ParsedM3UEntry struct {
	Title            string       `json:"title"`
	Group            string       `json:"group,omitempty"`
	LogoURL          string       `json:"logo_url,omitempty"`
	TvgID            string       `json:"tvg_id,omitempty"`
	TvgName          string       `json:"tvg_name,omitempty"`
	URL              string       `json:"url"`
	SuggestedID      string       `json:"suggested_id,omitempty"`
	SuggestedIngress string       `json:"suggested_ingress,omitempty"`
	Action           ImportAction `json:"action"`
	Skip             bool         `json:"skip,omitempty"`
	Note             string       `json:"note,omitempty"`
}

type ImportResult struct {
	Preview bool             `json:"preview,omitempty"`
	Applied bool             `json:"applied,omitempty"`
	Count   int              `json:"count"`
	Created int              `json:"created"`
	Updated int              `json:"updated"`
	Skipped int              `json:"skipped"`
	Entries []ParsedM3UEntry `json:"entries,omitempty"`
}

func ParseM3U(raw string) []ParsedM3UEntry {
	est := strings.Count(raw, "\n") / 2
	var out []ParsedM3UEntry
	if est > 0 {
		out = make([]ParsedM3UEntry, 0, est)
	}
	var pending ParsedM3UEntry
	var hasPending bool
	rem := raw
	for len(rem) > 0 {
		var line string
		if nl := strings.IndexByte(rem, '\n'); nl >= 0 {
			line = rem[:nl]
			rem = rem[nl+1:]
		} else {
			line = rem
			rem = ""
		}
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		if strings.HasPrefix(line, "#EXTINF:") {
			pending = ParsedM3UEntry{}
			parseExtinfLine(line[len("#EXTINF:"):], &pending)
			hasPending = true
			continue
		}
		if line[0] == '#' {
			continue
		}
		if !hasPending {
			pending = ParsedM3UEntry{Title: "channel"}
		}
		pending.URL = line
		out = append(out, pending)
		hasPending = false
	}
	return out
}

func parseExtinfLine(rest string, entry *ParsedM3UEntry) {
	comma := strings.LastIndexByte(rest, ',')
	if comma < 0 {
		return
	}
	idx := 0
	if idx < len(rest) && rest[idx] == '-' {
		idx++
	}
	digitsStart := idx
	for idx < len(rest) && rest[idx] >= '0' && rest[idx] <= '9' {
		idx++
	}
	entry.Title = strings.TrimSpace(rest[comma+1:])
	if idx > digitsStart && comma >= idx {
		for idx < comma && isExtinfSpace(rest[idx]) {
			idx++
		}
		parseExtinfAttrs(rest[idx:comma], entry)
	}
}

func parseExtinfAttrs(attrs string, entry *ParsedM3UEntry) {
	i := 0
	n := len(attrs)
	for i < n {
		for i < n && !isAttrKeyChar(attrs[i]) {
			i++
		}
		if i >= n {
			break
		}
		keyStart := i
		for i < n && isAttrKeyChar(attrs[i]) {
			i++
		}
		keyEnd := i
		if i+1 >= n || attrs[i] != '=' || attrs[i+1] != '"' {
			continue
		}
		valStart := i + 2
		quoteRel := strings.IndexByte(attrs[valStart:], '"')
		if quoteRel < 0 {
			break
		}
		val := attrs[valStart : valStart+quoteRel]
		i = valStart + quoteRel + 1
		key := attrs[keyStart:keyEnd]
		switch len(key) {
		case 6:
			if strings.EqualFold(key, "tvg-id") {
				entry.TvgID = val
			}
		case 8:
			if strings.EqualFold(key, "tvg-logo") {
				entry.LogoURL = val
			} else if strings.EqualFold(key, "tvg-name") {
				entry.TvgName = val
			}
		case 11:
			if strings.EqualFold(key, "group-title") {
				entry.Group = val
			}
		}
	}
}

func isAttrKeyChar(c byte) bool {
	return (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') || c == '_' || c == '-'
}

func isExtinfSpace(c byte) bool {
	return c == ' ' || c == '\t' || c == '\r' || c == '\n' || c == '\f' || c == '\v'
}

func (s *Service) PreviewM3U(raw string) (ImportResult, error) {
	result, _, err := s.planM3U(raw)
	if err != nil {
		return ImportResult{}, err
	}
	result.Preview = true
	return result, nil
}

func (s *Service) ApplyM3U(raw string, revisions map[string]int64) (ImportResult, error) {
	result, pending, err := s.planM3U(raw)
	if err != nil {
		return ImportResult{}, err
	}
	if len(pending) > 0 {
		if s.db == nil {
			return ImportResult{}, fmt.Errorf("store not available")
		}
		if err := s.db.UpsertChannelsIfRevisions(pending, revisions); err != nil {
			return ImportResult{}, err
		}
	}
	result.Applied = true
	return result, nil
}

func (s *Service) planM3U(raw string) (ImportResult, []config.Channel, error) {
	if strings.TrimSpace(raw) == "" {
		return ImportResult{}, nil, fmt.Errorf("m3u content required")
	}
	existingChannels, err := s.List(true)
	if err != nil {
		return ImportResult{}, nil, err
	}
	existing := make(map[string]config.Channel, len(existingChannels))
	for _, channel := range existingChannels {
		existing[channel.ID] = channel
	}

	parsed := ParseM3U(raw)
	result := ImportResult{Count: len(parsed), Entries: make([]ParsedM3UEntry, 0, len(parsed))}
	pending := make([]config.Channel, 0, len(parsed))
	used := make(map[string]int, len(parsed))
	for _, entry := range parsed {
		entry.URL = strings.TrimSpace(entry.URL)
		parsedURL, urlErr := config.ParseSourceURL(entry.URL)
		if urlErr != nil && parsedURL == nil {
			parsedURL, _ = url.Parse(entry.URL)
		}
		pathHint := ""
		if parsedURL != nil {
			pathHint = parsedURL.Path
		}
		entry.SuggestedID = uniqueImportID(slugID(entry.Title, entry.TvgID, pathHint), used)
		entry.SuggestedIngress = inferImportIngress(parsedURL)

		if urlErr != nil {
			entry.Skip = true
			entry.Action = ImportSkip
			entry.Note = joinNote(entry.Note, "invalid source URL: "+urlErr.Error())
			result.Skipped++
			result.Entries = append(result.Entries, entry)
			continue
		}

		channel, exists := existing[entry.SuggestedID]
		if !exists {
			channel = config.Channel{ID: entry.SuggestedID, OnDemand: true, IdleTimeoutSec: 90}
			entry.Action = ImportCreate
		} else {
			entry.Action = ImportUpdate
		}
		if entry.Title != "" {
			channel.Title = entry.Title
		}
		if entry.Group != "" {
			channel.Group = entry.Group
		}
		if entry.LogoURL != "" {
			channel.LogoURL = entry.LogoURL
		}
		if entry.TvgID != "" {
			channel.EPGID = entry.TvgID
		}
		if entry.TvgName != "" {
			channel.EPGName = entry.TvgName
		}
		channel.SourceURL = entry.URL
		channel.Upstream = ""
		channel.Path = ""
		channel.Ingress = entry.SuggestedIngress
		channel = normalizeChannel(channel)
		if err := validateImportedSourceChannel(channel, s.ChannelHasKeySource(channel)); err != nil {
			entry.Skip = true
			entry.Action = ImportSkip
			entry.Note = joinNote(entry.Note, err.Error())
			result.Skipped++
			result.Entries = append(result.Entries, entry)
			continue
		}

		if entry.Action == ImportCreate {
			result.Created++
		} else {
			result.Updated++
		}
		pending = append(pending, channel)
		result.Entries = append(result.Entries, entry)
	}
	return result, pending, nil
}

func validateImportedSourceChannel(ch config.Channel, hasGlobalKeys bool) error {
	if err := config.ValidateChannelID(ch.ID); err != nil {
		return fmt.Errorf("id: %w", err)
	}
	if ch.Ingress != "hls" && ch.Ingress != "dash" {
		return fmt.Errorf("ingress must be hls or dash")
	}
	if ch.Ingress == "dash" && !ch.Disabled && !hasGlobalKeys {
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

func inferImportIngress(parsedURL *url.URL) string {
	if parsedURL != nil && strings.EqualFold(path.Ext(parsedURL.Path), ".mpd") {
		return "dash"
	}
	return "hls"
}

func uniqueImportID(base string, used map[string]int) string {
	count := used[base] + 1
	used[base] = count
	if count == 1 {
		return base
	}
	return base + "-" + strconv.Itoa(count)
}

func joinNote(a, b string) string {
	a = strings.TrimSpace(a)
	b = strings.TrimSpace(b)
	if a == "" {
		return b
	}
	if b == "" {
		return a
	}
	return a + "; " + b
}

func slugID(title, tvgID, pathHint string) string {
	base := tvgID
	if base == "" {
		base = title
	}
	if base == "" {
		base = pathHint
	}
	base = strings.TrimSpace(base)
	var builder strings.Builder
	builder.Grow(len(base))
	lastDash := false
	isASCII := true
	for i := 0; i < len(base); i++ {
		if base[i] >= 0x80 {
			isASCII = false
			break
		}
	}
	if isASCII {
		for i := 0; i < len(base); i++ {
			c := base[i]
			if c >= 'A' && c <= 'Z' {
				c += 'a' - 'A'
			}
			if (c >= 'a' && c <= 'z') || (c >= '0' && c <= '9') {
				builder.WriteByte(c)
				lastDash = false
				continue
			}
			if !lastDash && builder.Len() > 0 {
				builder.WriteByte('-')
				lastDash = true
			}
		}
	} else {
		base = strings.ToLower(base)
		for _, char := range base {
			if unicode.IsLetter(char) || unicode.IsDigit(char) {
				builder.WriteRune(char)
				lastDash = false
				continue
			}
			if !lastDash && builder.Len() > 0 {
				builder.WriteByte('-')
				lastDash = true
			}
		}
	}
	slug := strings.Trim(builder.String(), "-")
	if slug == "" {
		return "ch"
	}
	if len(slug) > 48 {
		count := 0
		for i := range slug {
			if count == 48 {
				return slug[:i]
			}
			count++
		}
	}
	return slug
}
