package security

import (
	"net"
	"net/http"
	"net/netip"
	"strings"
)

var (
	corsAllowWildcard = []string{"*"}
	corsVaryOrigin    = []string{"Origin"}
	corsAllowMethods  = []string{"GET, POST, PUT, DELETE, OPTIONS"}
	corsAllowHeaders  = []string{"Authorization, Content-Type, X-Request-ID"}
	corsMaxAge        = []string{"600"}
)

func ClientIP(r *http.Request) string {
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		return r.RemoteAddr
	}
	return host
}

func IsLocalHealthRequest(r *http.Request) bool {
	if r.URL.Path != "/healthz" && r.URL.Path != "/readyz" {
		return false
	}
	addr, err := netip.ParseAddr(ClientIP(r))
	return err == nil && addr.Zone() == "" && addr.Unmap().IsLoopback()
}

func NormalizePublicHosts(allowed []string) []string {
	if len(allowed) == 0 {
		return nil
	}
	out := make([]string, 0, len(allowed))
	for _, candidate := range allowed {
		candidate = strings.ToLower(strings.TrimSpace(candidate))
		if candidate == "*" {
			return []string{"*"}
		}
		out = append(out, strings.Trim(candidate, "[]"))
	}
	return out
}

func RequestHostAllowedNormalized(r *http.Request, normalized []string) bool {
	if len(normalized) == 0 || normalized[0] == "*" {
		return true
	}
	host := r.Host
	if parsed, _, err := net.SplitHostPort(host); err == nil {
		host = parsed
	}
	host = strings.Trim(host, "[]")
	for _, candidate := range normalized {
		if strings.EqualFold(candidate, host) {
			return true
		}
	}
	return false
}

func RequestHostAllowed(r *http.Request, allowed []string) bool {
	if len(allowed) == 0 {
		return true
	}
	host := r.Host
	if parsed, _, err := net.SplitHostPort(host); err == nil {
		host = parsed
	}
	host = strings.Trim(host, "[]")
	for _, candidate := range allowed {
		candidate = strings.TrimSpace(candidate)
		if candidate == "*" || strings.EqualFold(strings.Trim(candidate, "[]"), host) {
			return true
		}
	}
	return false
}

func ApplyCORS(w http.ResponseWriter, r *http.Request, allowed []string) {
	if len(allowed) == 0 {
		return
	}
	origin := r.Header.Get("Origin")
	if origin == "" {
		return
	}
	matched := false
	for _, candidate := range allowed {
		if candidate == "*" || strings.EqualFold(candidate, origin) {
			matched = true
			if candidate != "*" {
				origin = candidate
			}
			break
		}
	}
	if !matched {
		return
	}
	h := w.Header()
	if len(allowed) == 1 && allowed[0] == "*" {
		h["Access-Control-Allow-Origin"] = corsAllowWildcard
	} else {
		h["Access-Control-Allow-Origin"] = []string{origin}
		h["Vary"] = corsVaryOrigin
	}
	h["Access-Control-Allow-Methods"] = corsAllowMethods
	h["Access-Control-Allow-Headers"] = corsAllowHeaders
	h["Access-Control-Max-Age"] = corsMaxAge
}
