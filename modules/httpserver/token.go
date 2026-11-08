//go:build !lite

package httpserver

import (
	"net/http"
	"net/url"
	"strings"

	"github.com/babywbx/kiln/modules/auth"
)

func extractPlayToken(r *http.Request) string {
	if raw := r.URL.RawQuery; raw != "" && strings.Contains(raw, "token") {
		if token, ok := rawQueryParam(raw, "token"); ok && token != "" {
			return token
		}
	}
	if values := r.Header["Authorization"]; len(values) > 0 {
		return auth.BearerToken(values[0])
	}
	return ""
}

func rawQueryHasParam(rawQuery, key string) bool {
	if rawQuery == "" || !strings.Contains(rawQuery, key) {
		return false
	}
	_, ok := rawQueryParam(rawQuery, key)
	return ok
}

func rawQueryParam(rawQuery, key string) (string, bool) {
	for rawQuery != "" {
		var part string
		part, rawQuery, _ = strings.Cut(rawQuery, "&")
		if part == "" {
			continue
		}
		k, v, _ := strings.Cut(part, "=")
		if strings.IndexByte(k, '%') >= 0 || strings.IndexByte(k, '+') >= 0 {
			var err error
			k, err = url.QueryUnescape(k)
			if err != nil {
				continue
			}
		}
		if k != key {
			continue
		}
		if strings.IndexByte(v, '%') >= 0 || strings.IndexByte(v, '+') >= 0 {
			unescaped, err := url.QueryUnescape(v)
			if err != nil {
				continue
			}
			return unescaped, true
		}
		return v, true
	}
	return "", false
}
