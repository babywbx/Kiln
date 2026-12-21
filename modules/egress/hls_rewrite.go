package egress

import (
	"bytes"
	"encoding/base64"
	"net/url"
	"strings"

	"github.com/babywbx/kiln/modules/mediaurl"
	"github.com/babywbx/kiln/modules/security"
)

type RewriteDecision func(absURL string) bool

type UpstreamSigner func(absURL string) string

type UpstreamSignerAppend func(dst []byte, absURL string) []byte

type playlistRewriter struct {
	playlistURL      string
	proxyPrefix      string
	localQuerySuffix string
	allowedPrivate   map[string]struct{}
	shouldRewrite    RewriteDecision
	sign             UpstreamSigner
	signAppend       UpstreamSignerAppend
	base             mediaurl.Base
	baseParsed       bool
	verifiedOrigin   string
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
	if r.localQuerySuffix != "" {
		b.WriteString(r.localQuerySuffix)
	}
	return nil
}

func (r *playlistRewriter) appendMappedURLBytes(dst []byte, abs string) ([]byte, error) {
	if r.shouldRewrite != nil && !r.shouldRewrite(abs) {
		return append(dst, abs...), nil
	}
	if err := r.checkHost(abs); err != nil {
		return nil, err
	}
	if r.signAppend != nil {
		var sigBuf [128]byte
		sigBytes := r.signAppend(sigBuf[:0], abs)
		if len(sigBytes) == 0 {
			return append(dst, abs...), nil
		}
		dst = append(dst, r.proxyPrefix...)
		dst = base64.RawURLEncoding.AppendEncode(dst, []byte(abs))
		dst = append(dst, mediaExtension(abs)...)
		dst = append(dst, "?sig="...)
		dst = append(dst, sigBytes...)
		if r.localQuerySuffix != "" {
			dst = append(dst, r.localQuerySuffix...)
		}
		return dst, nil
	}
	if r.sign == nil {
		return append(dst, abs...), nil
	}
	signature := r.sign(abs)
	if signature == "" {
		return append(dst, abs...), nil
	}
	dst = append(dst, r.proxyPrefix...)
	dst = base64.RawURLEncoding.AppendEncode(dst, []byte(abs))
	dst = append(dst, mediaExtension(abs)...)
	dst = append(dst, "?sig="...)
	if isQueryUnescaped(signature) {
		dst = append(dst, signature...)
	} else {
		dst = append(dst, url.QueryEscape(signature)...)
	}
	if r.localQuerySuffix != "" {
		dst = append(dst, r.localQuerySuffix...)
	}
	return dst, nil
}

func (r *playlistRewriter) appendTagURIBytes(dst, tag []byte) ([]byte, error) {
	const key = `URI="`
	idx := bytes.Index(tag, []byte(key))
	if idx < 0 {
		return append(dst, tag...), nil
	}
	start := idx + len(key)
	end := bytes.IndexByte(tag[start:], '"')
	if end < 0 {
		return append(dst, tag...), nil
	}
	abs, err := r.resolve(string(tag[start : start+end]))
	if err != nil {
		return nil, err
	}
	dst = append(dst, tag[:start]...)
	dst, err = r.appendMappedURLBytes(dst, abs)
	if err != nil {
		return nil, err
	}
	return append(dst, tag[start+end:]...), nil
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

func RewritePlaylistBytes(
	playlist []byte,
	playlistURL, proxyPrefix, localQuerySuffix string,
	allowedPrivate map[string]struct{},
	shouldRewrite RewriteDecision,
	sign UpstreamSigner,
) ([]byte, error) {
	return rewritePlaylistBytesInternal(playlist, playlistURL, proxyPrefix, localQuerySuffix, allowedPrivate, shouldRewrite, sign, nil)
}

func RewritePlaylistBytesAppend(
	playlist []byte,
	playlistURL, proxyPrefix, localQuerySuffix string,
	allowedPrivate map[string]struct{},
	shouldRewrite RewriteDecision,
	signAppend UpstreamSignerAppend,
) ([]byte, error) {
	return rewritePlaylistBytesInternal(playlist, playlistURL, proxyPrefix, localQuerySuffix, allowedPrivate, shouldRewrite, nil, signAppend)
}

func rewritePlaylistBytesInternal(
	playlist []byte,
	playlistURL, proxyPrefix, localQuerySuffix string,
	allowedPrivate map[string]struct{},
	shouldRewrite RewriteDecision,
	sign UpstreamSigner,
	signAppend UpstreamSignerAppend,
) ([]byte, error) {
	if !strings.HasPrefix(proxyPrefix, "/") || strings.HasPrefix(proxyPrefix, "//") {
		localQuerySuffix = ""
	}
	rw := playlistRewriter{
		playlistURL:      playlistURL,
		proxyPrefix:      proxyPrefix,
		localQuerySuffix: localQuerySuffix,
		allowedPrivate:   allowedPrivate,
		shouldRewrite:    shouldRewrite,
		sign:             sign,
		signAppend:       signAppend,
	}
	out := make([]byte, 0, len(playlist)+len(playlist)/2+64)
	for rest := playlist; ; {
		line, after, hasNL := bytes.Cut(rest, []byte{'\n'})
		trim := bytes.TrimSpace(line)
		var err error
		switch {
		case len(trim) == 0:
			out = append(out, line...)
		case trim[0] == '#':
			if bytes.Contains(trim, []byte(`URI="`)) {
				out, err = rw.appendTagURIBytes(out, trim)
				if err != nil {
					return nil, err
				}
			} else {
				out = append(out, line...)
			}
		default:
			abs, resolveErr := rw.resolve(string(trim))
			if resolveErr != nil {
				return nil, resolveErr
			}
			out, err = rw.appendMappedURLBytes(out, abs)
			if err != nil {
				return nil, err
			}
		}
		if !hasNL {
			break
		}
		out = append(out, '\n')
		rest = after
	}
	return out, nil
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
	encoded, _, _ = strings.CutLast(encoded, ".")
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
