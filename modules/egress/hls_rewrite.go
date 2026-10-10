package egress

import (
	"encoding/base64"
	"net/url"
	"strings"

	"github.com/babywbx/kiln/modules/mediaurl"
	"github.com/babywbx/kiln/modules/security"
)

type RewriteDecision func(absURL string) bool

type UpstreamSigner func(absURL string) string

type playlistRewriter struct {
	playlistURL    string
	proxyPrefix    string
	allowedPrivate map[string]struct{}
	shouldRewrite  RewriteDecision
	sign           UpstreamSigner
	base           mediaurl.Base
	baseParsed     bool
	verifiedOrigin string
}

func (r *playlistRewriter) resolve(ref string) (string, error) {
	if !r.baseParsed {
		base, err := mediaurl.ParseBase(r.playlistURL)
		if err != nil {
			return "", err
		}
		r.base = base
		r.baseParsed = true
	}
	return r.base.Resolve(ref)
}

func (r *playlistRewriter) checkHost(abs string) error {
	origin := cacheableOrigin(abs)
	if origin != "" && origin == r.verifiedOrigin {
		return nil
	}
	if err := security.MediaHostOK(abs, r.allowedPrivate); err != nil {
		return err
	}
	if origin != "" {
		r.verifiedOrigin = origin
	}
	return nil
}

func (r *playlistRewriter) writeMappedURL(b *strings.Builder, abs string) error {
	if r.shouldRewrite != nil && !r.shouldRewrite(abs) {
		b.WriteString(abs)
		return nil
	}
	if err := r.checkHost(abs); err != nil {
		return err
	}
	if r.sign == nil {
		b.WriteString(abs)
		return nil
	}
	signature := r.sign(abs)
	if signature == "" {
		b.WriteString(abs)
		return nil
	}
	b.WriteString(r.proxyPrefix)
	appendEncodedUpstream(b, abs)
	b.WriteString("?sig=")
	if isQueryUnescaped(signature) {
		b.WriteString(signature)
	} else {
		b.WriteString(url.QueryEscape(signature))
	}
	return nil
}

func (r *playlistRewriter) writeTagURI(b *strings.Builder, tag string) error {
	const key = `URI="`
	idx := strings.Index(tag, key)
	if idx < 0 {
		b.WriteString(tag)
		return nil
	}
	start := idx + len(key)
	end := strings.IndexByte(tag[start:], '"')
	if end < 0 {
		b.WriteString(tag)
		return nil
	}
	uri := tag[start : start+end]
	abs, err := r.resolve(uri)
	if err != nil {
		return err
	}
	b.WriteString(tag[:start])
	if err := r.writeMappedURL(b, abs); err != nil {
		return err
	}
	b.WriteString(tag[start+end:])
	return nil
}

func RewritePlaylist(
	playlist, playlistURL, proxyPrefix string,
	allowedPrivate map[string]struct{},
	shouldRewrite RewriteDecision,
	sign UpstreamSigner,
) (string, error) {
	rw := playlistRewriter{
		playlistURL:    playlistURL,
		proxyPrefix:    proxyPrefix,
		allowedPrivate: allowedPrivate,
		shouldRewrite:  shouldRewrite,
		sign:           sign,
	}
	var b strings.Builder
	b.Grow(len(playlist) + len(playlist)/2 + 64)

	for rest := playlist; ; {
		line, after, hasNL := strings.Cut(rest, "\n")
		trim := strings.TrimSpace(line)
		switch {
		case trim == "":
			b.WriteString(line)
		case trim[0] == '#':
			if strings.Contains(trim, `URI="`) {
				if err := rw.writeTagURI(&b, trim); err != nil {
					return "", err
				}
			} else {
				b.WriteString(line)
			}
		default:
			abs, err := rw.resolve(trim)
			if err != nil {
				return "", err
			}
			if err := rw.writeMappedURL(&b, abs); err != nil {
				return "", err
			}
		}
		if !hasNL {
			break
		}
		b.WriteByte('\n')
		rest = after
	}
	return b.String(), nil
}

func EncodeUpstream(absolute string) string {
	ext := mediaExtension(absolute)
	encLen := base64.RawURLEncoding.EncodedLen(len(absolute))
	var b strings.Builder
	b.Grow(encLen + len(ext))
	appendBase64RawURL(&b, absolute, encLen)
	b.WriteString(ext)
	return b.String()
}

func appendEncodedUpstream(b *strings.Builder, absolute string) {
	appendBase64RawURL(b, absolute, base64.RawURLEncoding.EncodedLen(len(absolute)))
	b.WriteString(mediaExtension(absolute))
}

func appendBase64RawURL(b *strings.Builder, s string, encLen int) {
	var stackBuf [256]byte
	if encLen <= len(stackBuf) {
		b.Write(base64.RawURLEncoding.AppendEncode(stackBuf[:0], []byte(s)))
		return
	}
	b.Write(base64.RawURLEncoding.AppendEncode(make([]byte, 0, encLen), []byte(s)))
}

func DecodeUpstream(encoded string) (string, error) {
	if dot := strings.LastIndexByte(encoded, '.'); dot >= 0 {
		encoded = encoded[:dot]
	}
	absolute, err := base64.RawURLEncoding.DecodeString(encoded)
	return string(absolute), err
}

func cacheableOrigin(abs string) string {
	var schemeLen int
	if strings.HasPrefix(abs, "https://") {
		schemeLen = len("https://")
	} else if strings.HasPrefix(abs, "http://") {
		schemeLen = len("http://")
	} else {
		return ""
	}
	end := len(abs)
	for i := schemeLen; i < len(abs); i++ {
		c := abs[i]
		if c == '/' || c == '?' || c == '#' {
			end = i
			break
		}
		if c == '@' || c == '%' || c == '\\' {
			return ""
		}
	}
	if end == schemeLen {
		return ""
	}
	return abs[:end]
}

func isQueryUnescaped(s string) bool {
	for i := 0; i < len(s); i++ {
		c := s[i]
		if (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') ||
			c == '-' || c == '_' || c == '.' || c == '~' {
			continue
		}
		return false
	}
	return true
}

func mediaExtension(absolute string) string {
	path := absolute
	if cut := strings.IndexAny(path, "?#"); cut >= 0 {
		path = path[:cut]
	}
	dot := strings.LastIndexByte(path, '.')
	if dot < 0 || strings.IndexByte(path[dot:], '/') >= 0 {
		return ""
	}
	switch ext := strings.ToLower(path[dot:]); ext {
	case ".m3u8", ".ts", ".m4s", ".mp4", ".m4a", ".m4v", ".aac", ".vtt", ".webvtt", ".key", ".cmfv", ".cmfa":
		return ext
	default:
		return ""
	}
}
