package channelconfig

import (
	"net/url"
	"strings"

	"github.com/babywbx/kiln/modules/apperr"
	"github.com/babywbx/kiln/modules/config"
)

type M3UOptions struct {
	PublicBase     string
	PlayPathPrefix string
	Token          string
	EPGURL         string
	FallbackLogo   func(config.Channel, string) string
}

func SourceURL(file config.File, channel config.Channel) (string, error) {
	if raw := strings.TrimSpace(channel.SourceURL); raw != "" {
		if err := config.ValidateSourceURL(raw); err != nil {
			return "", apperr.Wrap(apperr.CodeInternal, 500, "invalid source url", err)
		}
		return raw, nil
	}
	upstream, ok := file.UpstreamByID(channel.Upstream)
	if !ok {
		return "", apperr.New(apperr.CodeInternal, 500, "unknown upstream")
	}
	return JoinURL(upstream.BaseURL, channel.Path), nil
}

func Upstream(file config.File, channel config.Channel) (config.Upstream, error) {
	if strings.TrimSpace(channel.SourceURL) != "" {
		return config.Upstream{}, nil
	}
	upstream, ok := file.UpstreamByID(channel.Upstream)
	if !ok {
		return config.Upstream{}, apperr.New(apperr.CodeInternal, 500, "unknown upstream")
	}
	return upstream, nil
}

func FilterByIDs(channels []config.Channel, ids []string) []config.Channel {
	if len(ids) == 0 {
		return channels
	}
	allowed := make(map[string]struct{}, len(ids))
	for _, id := range ids {
		allowed[id] = struct{}{}
	}
	filtered := make([]config.Channel, 0, len(ids))
	for _, channel := range channels {
		if _, ok := allowed[channel.ID]; ok {
			filtered = append(filtered, channel)
		}
	}
	return filtered
}

func M3U(channels []config.Channel, options M3UOptions) string {
	var body strings.Builder
	body.Grow(len(channels) * 160)
	body.WriteString("#EXTM3U")
	if options.EPGURL != "" {
		body.WriteString(` x-tvg-url="`)
		body.WriteString(escapeAttribute(options.EPGURL))
		body.WriteByte('"')
	}
	body.WriteByte('\n')
	escapedToken := ""
	if options.Token != "" {
		escapedToken = url.QueryEscape(options.Token)
	}
	for _, channel := range channels {
		if channel.Disabled {
			continue
		}
		title := channel.Title
		if title == "" {
			title = channel.ID
		}
		body.WriteString("#EXTINF:-1")
		if channel.Group != "" {
			body.WriteString(` group-title="`)
			body.WriteString(escapeAttribute(channel.Group))
			body.WriteByte('"')
		}
		logoURL := channel.LogoURL
		if logoURL == "" && options.FallbackLogo != nil {
			logoURL = options.FallbackLogo(channel, title)
		}
		if logoURL != "" {
			body.WriteString(` tvg-logo="`)
			body.WriteString(escapeAttribute(logoURL))
			body.WriteByte('"')
		}
		epgName := channel.EPGName
		if epgName == "" {
			epgName = title
		}
		body.WriteString(` tvg-id="`)
		body.WriteString(escapeAttribute(channel.ID))
		body.WriteString(`" tvg-name="`)
		body.WriteString(escapeAttribute(epgName))
		body.WriteString(`",`)
		body.WriteString(title)
		body.WriteByte('\n')
		body.WriteString(options.PublicBase)
		body.WriteString(options.PlayPathPrefix)
		body.WriteString(channel.ID)
		body.WriteString("/index.m3u8")
		if escapedToken != "" {
			body.WriteString("?token=")
			body.WriteString(escapedToken)
		}
		body.WriteByte('\n')
	}
	return body.String()
}

func JoinURL(base, path string) string {
	base = strings.TrimRight(base, "/")
	if strings.HasPrefix(path, "http://") || strings.HasPrefix(path, "https://") {
		return path
	}
	if !strings.HasPrefix(path, "/") {
		path = "/" + path
	}
	return base + path
}

var attributeReplacer = strings.NewReplacer(`"`, `'`, "\n", " ", "\r", " ")

func escapeAttribute(value string) string {
	if !strings.ContainsAny(value, "\"\n\r") {
		return value
	}
	return attributeReplacer.Replace(value)
}
