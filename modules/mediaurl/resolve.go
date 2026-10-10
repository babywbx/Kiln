package mediaurl

import (
	"net/url"
	"strings"
)

type Base struct {
	parsed     *url.URL
	rootPrefix string
	dirPrefix  string
	fast       bool
}

func ParseBase(baseURL string) (Base, error) {
	parsed, err := url.Parse(baseURL)
	if err != nil {
		return Base{}, err
	}
	b := Base{parsed: parsed}
	if parsed.Scheme != "" && parsed.Opaque == "" && parsed.User == nil && parsed.Host != "" &&
		parsed.RawPath == "" && isCleanBasePath(parsed.Path) {
		b.rootPrefix = (&url.URL{Scheme: parsed.Scheme, Host: parsed.Host}).String()
		dirPath := "/"
		if slash := strings.LastIndexByte(parsed.Path, '/'); slash >= 0 {
			dirPath = parsed.Path[:slash+1]
		}
		b.dirPrefix = (&url.URL{Scheme: parsed.Scheme, Host: parsed.Host, Path: dirPath}).String()
		b.fast = true
	}
	return b, nil
}

func (b Base) Resolve(ref string) (string, error) {
	if b.fast && ref != "" {
		if isFastAbsoluteHTTP(ref) {
			return ref, nil
		}
		if ref[0] != '?' && ref[0] != '#' {
			if ref[0] == '/' {
				if (len(ref) == 1 || ref[1] != '/') && isFastPathAndTail(ref) {
					return b.rootPrefix + ref, nil
				}
			} else if isFastPathAndTail(ref) {
				return b.dirPrefix + ref, nil
			}
		}
	}
	reference, err := url.Parse(ref)
	if err != nil {
		return "", err
	}
	return b.parsed.ResolveReference(reference).String(), nil
}

func ResolveRef(baseURL, ref string) (string, error) {
	base, err := ParseBase(baseURL)
	if err != nil {
		return "", err
	}
	return base.Resolve(ref)
}

func isCleanBasePath(p string) bool {
	if p == "" {
		return true
	}
	if p[0] != '/' {
		return false
	}
	for i := 0; i < len(p); i++ {
		if p[i] == '/' && i+1 < len(p) && (p[i+1] == '/' || p[i+1] == '.') {
			return false
		}
	}
	return true
}

func isFastAbsoluteHTTP(ref string) bool {
	var rest string
	if strings.HasPrefix(ref, "https://") {
		rest = ref[len("https://"):]
	} else if strings.HasPrefix(ref, "http://") {
		rest = ref[len("http://"):]
	} else {
		return false
	}
	hostEnd := len(rest)
	for i := 0; i < len(rest); i++ {
		if rest[i] == '/' || rest[i] == '?' || rest[i] == '#' {
			hostEnd = i
			break
		}
	}
	if hostEnd == 0 || !isFastHostPort(rest[:hostEnd]) {
		return false
	}
	tail := rest[hostEnd:]
	if tail == "" {
		return true
	}
	if tail[0] == '/' {
		return (len(tail) == 1 || tail[1] != '/') && isFastPathAndTail(tail)
	}
	return isFastQueryAndFragment(tail)
}

func isFastHostPort(hp string) bool {
	colon := -1
	for i := 0; i < len(hp); i++ {
		c := hp[i]
		if c == ':' {
			if colon >= 0 {
				return false
			}
			colon = i
			continue
		}
		if colon >= 0 {
			if c < '0' || c > '9' {
				return false
			}
			continue
		}
		if (c < 'a' || c > 'z') && (c < 'A' || c > 'Z') && (c < '0' || c > '9') && c != '.' && c != '-' {
			return false
		}
	}
	return colon < 0 || colon+1 < len(hp)
}

func isFastPathAndTail(s string) bool {
	i := 0
	for i < len(s) && s[i] != '?' && s[i] != '#' {
		c := s[i]
		switch {
		case c == '.':
			if i == 0 || s[i-1] == '/' {
				return false
			}
		case c == '/':
			if i > 0 && s[i-1] == '/' {
				return false
			}
		case !isSafePathChar(c):
			return false
		}
		i++
	}
	if i == len(s) {
		return true
	}
	return isFastQueryAndFragment(s[i:])
}

func isFastQueryAndFragment(s string) bool {
	i := 0
	if i < len(s) && s[i] == '?' {
		i++
		start := i
		for i < len(s) && s[i] != '#' {
			c := s[i]
			if !isSafePathChar(c) && c != '.' && c != '/' && c != '?' && c != ':' {
				return false
			}
			i++
		}
		if i == start {
			return false
		}
	}
	if i < len(s) && s[i] == '#' {
		i++
		if i == len(s) {
			return false
		}
		for i < len(s) {
			c := s[i]
			if !isSafePathChar(c) && c != '.' && c != '/' && c != '?' && c != ':' {
				return false
			}
			i++
		}
	}
	return i == len(s)
}

func isSafePathChar(c byte) bool {
	if (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') {
		return true
	}
	switch c {
	case '-', '_', '~', '!', '$', '&', '\'', '(', ')', '*', '+', ',', ';', '=', '@':
		return true
	default:
		return false
	}
}
