package security

import (
	"context"
	"fmt"
	"net"
	"net/netip"
	"net/url"
	"strings"
)

var fixedSpecialUsePrefixes4 = [...]netip.Prefix{
	netip.MustParsePrefix("0.0.0.0/8"),
	netip.MustParsePrefix("100.64.0.0/10"),
	netip.MustParsePrefix("192.0.0.0/24"),
	netip.MustParsePrefix("192.0.2.0/24"),
	netip.MustParsePrefix("192.31.196.0/24"),
	netip.MustParsePrefix("192.52.193.0/24"),
	netip.MustParsePrefix("192.88.99.0/24"),
	netip.MustParsePrefix("192.175.48.0/24"),
	netip.MustParsePrefix("198.18.0.0/15"),
	netip.MustParsePrefix("198.51.100.0/24"),
	netip.MustParsePrefix("203.0.113.0/24"),
	netip.MustParsePrefix("240.0.0.0/4"),
}

var fixedSpecialUsePrefixes6 = [...]netip.Prefix{
	netip.MustParsePrefix("64:ff9b::/96"),
	netip.MustParsePrefix("64:ff9b:1::/48"),
	netip.MustParsePrefix("100::/64"),
	netip.MustParsePrefix("100:0:0:1::/64"),
	netip.MustParsePrefix("2001::/23"),
	netip.MustParsePrefix("2001:db8::/32"),
	netip.MustParsePrefix("2002::/16"),
	netip.MustParsePrefix("2620:4f:8000::/48"),
	netip.MustParsePrefix("3fff::/20"),
	netip.MustParsePrefix("5f00::/16"),
}

func MediaHostOK(rawURL string, allowedPrivate map[string]struct{}) error {
	u, err := url.Parse(rawURL)
	if err != nil {
		return fmt.Errorf("invalid url")
	}
	return MediaHostURLOK(u, allowedPrivate)
}

func MediaHostURLOK(u *url.URL, allowedPrivate map[string]struct{}) error {
	host, err := validateMediaURL(u)
	if err != nil {
		return err
	}
	_, explicitlyAllowed := allowedPrivate[host]
	if !mediaHostnameAllowed(host, explicitlyAllowed) {
		return fmt.Errorf("host not allowed: %s", host)
	}
	if address, ok := parseHostAddr(host); ok {
		if fixedDestination(address) {
			return fmt.Errorf("host not allowed: %s", host)
		}
		if address.IsLoopback() || address.IsPrivate() {
			if !explicitlyAllowed {
				return fmt.Errorf("private host not allowlisted: %s", host)
			}
		}
	}
	return nil
}

func PublicProbeURL(ctx context.Context, rawURL string, allowedPrivate map[string]struct{}) error {
	_, err := PinPublicProbeURL(ctx, rawURL, allowedPrivate)
	return err
}

// Host is pinned to an IP; callers must keep the original Host header.
func PinPublicProbeURL(ctx context.Context, rawURL string, allowedPrivate map[string]struct{}) (*url.URL, error) {
	u, host, err := parseMediaURL(rawURL)
	if err != nil {
		return nil, fmt.Errorf("invalid public probe url")
	}
	_, explicitlyAllowed := allowedPrivate[host]
	if !mediaHostnameAllowed(host, explicitlyAllowed) {
		return nil, fmt.Errorf("probe target is not public")
	}
	var selected netip.Addr
	if address, ok := parseHostAddr(host); ok {
		if !probeAddrAllowed(address, explicitlyAllowed) {
			return nil, fmt.Errorf("probe target is not public")
		}
		selected = address
	} else {
		addresses, lookupErr := net.DefaultResolver.LookupIPAddr(ctx, host)
		if lookupErr != nil {
			return nil, fmt.Errorf("probe target dns lookup failed: %w", lookupErr)
		}
		if len(addresses) == 0 {
			return nil, fmt.Errorf("probe target dns lookup failed")
		}
		for _, address := range addresses {
			addr, ok := canonicalIP(address.IP)
			if !ok || !probeAddrAllowed(addr, explicitlyAllowed) {
				return nil, fmt.Errorf("probe target resolved to a non-public address")
			}
			if !selected.IsValid() {
				selected = addr
			}
		}
	}
	if !selected.IsValid() {
		return nil, fmt.Errorf("probe target dns lookup failed")
	}
	pinned := *u
	port := u.Port()
	selectedStr := selected.String()
	if port != "" {
		pinned.Host = net.JoinHostPort(selectedStr, port)
	} else if selected.Is6() {
		pinned.Host = "[" + selectedStr + "]"
	} else {
		pinned.Host = selectedStr
	}
	return &pinned, nil
}

func parseMediaURL(rawURL string) (*url.URL, string, error) {
	u, err := url.Parse(rawURL)
	if err != nil {
		return nil, "", fmt.Errorf("invalid url")
	}
	host, err := validateMediaURL(u)
	if err != nil {
		return nil, "", err
	}
	return u, host, nil
}

func validateMediaURL(u *url.URL) (string, error) {
	if u == nil {
		return "", fmt.Errorf("invalid url")
	}
	if u.Scheme != "http" && u.Scheme != "https" {
		return "", fmt.Errorf("scheme not allowed")
	}
	host := strings.ToLower(strings.TrimSuffix(u.Hostname(), "."))
	if host == "" {
		return "", fmt.Errorf("empty host")
	}
	return host, nil
}

func parseHostAddr(host string) (netip.Addr, bool) {
	addr, err := netip.ParseAddr(host)
	if err != nil || addr.Zone() != "" {
		return netip.Addr{}, false
	}
	return addr.Unmap(), true
}

func mediaHostnameAllowed(host string, explicitlyAllowed bool) bool {
	if metadataHost(host) {
		return false
	}
	return explicitlyAllowed || host != "localhost" && !strings.HasSuffix(host, ".localhost") &&
		!strings.HasSuffix(host, ".local") && !strings.HasSuffix(host, ".internal")
}

func probeAddrAllowed(address netip.Addr, explicitlyAllowed bool) bool {
	if !address.IsValid() || fixedDestination(address) {
		return false
	}
	if address.IsLoopback() || address.IsPrivate() {
		return explicitlyAllowed
	}
	return address.IsGlobalUnicast()
}

func IsPublicAddr(addr netip.Addr) bool {
	if !addr.IsValid() || addr.Zone() != "" {
		return false
	}
	return probeAddrAllowed(addr.Unmap(), false)
}

func IsPublicIP(ip net.IP) bool {
	address, ok := canonicalIP(ip)
	return ok && probeAddrAllowed(address, false)
}

func canonicalIP(ip net.IP) (netip.Addr, bool) {
	address, ok := netip.AddrFromSlice(ip)
	if !ok {
		return netip.Addr{}, false
	}
	return address.Unmap(), true
}

func fixedDestination(ip netip.Addr) bool {
	if ip.IsUnspecified() || ip.IsMulticast() || ip.IsLinkLocalUnicast() {
		return true
	}
	if ip.Is4() {
		for _, prefix := range fixedSpecialUsePrefixes4 {
			if prefix.Contains(ip) {
				return true
			}
		}
		return false
	}
	for _, prefix := range fixedSpecialUsePrefixes6 {
		if prefix.Contains(ip) {
			return true
		}
	}
	return false
}

func metadataHost(host string) bool {
	if host == "metadata.google.internal" {
		return true
	}
	if !strings.HasSuffix(host, ".internal") {
		return false
	}
	for part := range strings.SplitSeq(host, ".") {
		if part == "metadata" {
			return true
		}
	}
	return false
}
