package proxyegress

import (
	"cmp"
	"context"
	"crypto/tls"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"golang.org/x/net/proxy"
)

const Direct = "direct"

type PlaylistPolicy string

const (
	PolicyRewrite     PlaylistPolicy = "rewrite"
	PolicyPassthrough PlaylistPolicy = "passthrough"
	PolicyAuto        PlaylistPolicy = "auto"
)

type Profile struct {
	ID       string
	Name     string
	URL      string
	Disabled bool
}

type RuleKind string

const (
	KindHostSuffix RuleKind = "host_suffix"
	KindHostExact  RuleKind = "host_exact"
	KindHostRegex  RuleKind = "host_regex"
	KindChannel    RuleKind = "channel_id"
	KindURLRegex   RuleKind = "url_regex"
)

type Rule struct {
	ID       string
	Priority int
	Kind     RuleKind
	Pattern  string
	ProxyID  string
	Disabled bool
}

type Config struct {
	Default         string
	PlaylistPolicy  PlaylistPolicy
	Profiles        []Profile
	Rules           []Rule
	DockerProxyHost string
	TrustProxyDNS   bool
}

type Decision struct {
	ProxyID  string
	ProxyURL *url.URL
	Rewrite  bool
	Reason   string
	// ProxyResolves hands DNS to the proxy; Kiln then cannot pin the address.
	ProxyResolves bool
}

type compiledRule struct {
	kind      RuleKind
	pattern   string
	lowerHost string
	dotSuffix string
	regex     *regexp.Regexp
	proxyID   string
	reason    string
}

type routerSnapshot struct {
	generation uint64
	cfg        Config
	profiles   map[string]*url.URL
	rules      []compiledRule
	transports map[string]*http.Transport
}

type Router struct {
	reloadMu sync.Mutex
	snap     atomic.Pointer[routerSnapshot]
}

func NewRouter(cfg Config) (*Router, error) {
	r := &Router{}
	if err := r.Reload(cfg); err != nil {
		return nil, err
	}
	return r, nil
}

func (r *Router) Reload(cfg Config) error {
	if cfg.Default == "" {
		cfg.Default = Direct
	}
	if cfg.PlaylistPolicy == "" {
		cfg.PlaylistPolicy = PolicyRewrite
	}
	if cfg.DockerProxyHost == "" {
		cfg.DockerProxyHost = "host.docker.internal"
	}
	switch cfg.PlaylistPolicy {
	case PolicyRewrite, PolicyPassthrough, PolicyAuto:
	default:
		return fmt.Errorf("invalid playlist policy %q", cfg.PlaylistPolicy)
	}
	profs := make(map[string]*url.URL, len(cfg.Profiles))
	for _, p := range cfg.Profiles {
		if p.Disabled {
			continue
		}
		if p.ID == "" || p.URL == "" {
			return fmt.Errorf("proxy requires id and url")
		}
		u, err := url.Parse(p.URL)
		if err != nil {
			return fmt.Errorf("proxy %q url: %w", p.ID, err)
		}
		if u.Host == "" {
			return fmt.Errorf("proxy %q url requires a host", p.ID)
		}
		switch strings.ToLower(u.Scheme) {
		case "http", "https", "socks5", "socks5h":
		default:
			return fmt.Errorf("proxy %q unsupported scheme %q", p.ID, u.Scheme)
		}
		profs[p.ID] = u
	}
	if cfg.Default != Direct {
		if _, ok := profs[cfg.Default]; !ok {
			return fmt.Errorf("egress.default references unknown proxy %q", cfg.Default)
		}
	}
	rules := append([]Rule(nil), cfg.Rules...)
	regexByRule := make([]*regexp.Regexp, len(rules))
	for i := range rules {
		rule := &rules[i]
		if rule.Disabled {
			continue
		}
		if rule.Kind == "" {
			rule.Kind = KindHostSuffix
		}
		if rule.Pattern == "" {
			return fmt.Errorf("egress rule %q requires a pattern", rule.ID)
		}
		if rule.ProxyID == "" {
			return fmt.Errorf("egress rule %q requires a proxy", rule.ID)
		}
		if rule.ProxyID != Direct {
			if _, ok := profs[rule.ProxyID]; !ok {
				return fmt.Errorf("egress rule %q references unknown or disabled proxy %q", rule.ID, rule.ProxyID)
			}
		}
		switch rule.Kind {
		case KindHostSuffix, KindHostExact, KindChannel:
		case KindHostRegex, KindURLRegex:
			re, err := regexp.Compile(rule.Pattern)
			if err != nil {
				return fmt.Errorf("egress rule %q pattern: %w", rule.ID, err)
			}
			regexByRule[i] = re
		default:
			return fmt.Errorf("egress rule %q has invalid kind %q", rule.ID, rule.Kind)
		}
	}
	type indexedRule struct {
		rule Rule
		re   *regexp.Regexp
	}
	indexed := make([]indexedRule, len(rules))
	for i, rule := range rules {
		indexed[i] = indexedRule{rule: rule, re: regexByRule[i]}
	}
	slices.SortStableFunc(indexed, func(a, b indexedRule) int {
		return cmp.Compare(a.rule.Priority, b.rule.Priority)
	})
	compiled := make([]compiledRule, 0, len(indexed))
	for _, item := range indexed {
		rule := item.rule
		if rule.Disabled {
			continue
		}
		if rule.Pattern == "" && rule.Kind != KindChannel {
			continue
		}
		kind := rule.Kind
		if kind == "" {
			kind = KindHostSuffix
		}
		proxyID := rule.ProxyID
		if proxyID == "" {
			proxyID = Direct
		}
		cr := compiledRule{
			kind:    kind,
			pattern: rule.Pattern,
			regex:   item.re,
			proxyID: proxyID,
			reason:  string(kind) + ":" + rule.Pattern,
		}
		switch kind {
		case KindHostExact:
			cr.lowerHost = strings.ToLower(rule.Pattern)
		case KindHostSuffix:
			trimmed := strings.ToLower(strings.TrimSpace(strings.TrimPrefix(rule.Pattern, ".")))
			if trimmed == "" {
				continue
			}
			cr.lowerHost = trimmed
			cr.dotSuffix = "." + trimmed
		}
		compiled = append(compiled, cr)
	}

	transports := make(map[string]*http.Transport, len(profs)+1)
	directClient, err := buildClient(nil, 0)
	if err != nil {
		return err
	}
	transports[Direct] = directClient.Transport.(*http.Transport)
	for id, proxyURL := range profs {
		client, buildErr := buildClient(proxyURL, 0)
		if buildErr != nil {
			return buildErr
		}
		transports[id] = client.Transport.(*http.Transport)
	}

	r.reloadMu.Lock()
	old := r.snap.Load()
	var gen uint64 = 1
	if old != nil {
		gen = old.generation + 1
	}
	r.snap.Store(&routerSnapshot{
		generation: gen,
		cfg:        cfg,
		profiles:   profs,
		rules:      compiled,
		transports: transports,
	})
	r.reloadMu.Unlock()

	if old != nil {
		for _, tr := range old.transports {
			tr.CloseIdleConnections()
		}
	}
	return nil
}

func (r *Router) Config() Config {
	snap := r.snap.Load()
	if snap == nil {
		return Config{}
	}
	return snap.cfg
}

func (r *Router) Resolve(targetURL, channelID string) Decision {
	snap := r.snap.Load()
	if snap == nil {
		return Decision{ProxyID: Direct, Reason: "uninitialized"}
	}
	u, err := url.Parse(targetURL)
	if err != nil || u.Host == "" {
		return Decision{ProxyID: Direct, Reason: "invalid-url", Rewrite: snap.cfg.PlaylistPolicy == PolicyRewrite}
	}
	return snap.resolveParsed(u, targetURL, channelID)
}

func (r *Router) ResolveURL(u *url.URL, rawURL, channelID string) Decision {
	snap := r.snap.Load()
	if snap == nil {
		return Decision{ProxyID: Direct, Reason: "uninitialized"}
	}
	if u == nil || u.Host == "" {
		return Decision{ProxyID: Direct, Reason: "invalid-url", Rewrite: snap.cfg.PlaylistPolicy == PolicyRewrite}
	}
	return snap.resolveParsed(u, rawURL, channelID)
}

func (s *routerSnapshot) resolveParsed(u *url.URL, rawURL, channelID string) Decision {
	host := strings.ToLower(u.Hostname())
	proxyID := s.cfg.Default
	reason := "default"

	for i := range s.rules {
		rule := &s.rules[i]
		match := false
		switch rule.kind {
		case KindHostExact:
			match = host == rule.lowerHost
		case KindHostSuffix:
			match = host != "" && (host == rule.lowerHost || strings.HasSuffix(host, rule.dotSuffix))
		case KindHostRegex:
			match = rule.regex != nil && rule.regex.MatchString(host)
		case KindChannel:
			match = channelID != "" && channelID == rule.pattern
		case KindURLRegex:
			if rule.regex != nil {
				if rawURL == "" {
					rawURL = u.String()
				}
				match = rule.regex.MatchString(rawURL)
			}
		}
		if !match {
			continue
		}
		proxyID = rule.proxyID
		reason = rule.reason
		break
	}

	d := Decision{ProxyID: proxyID, Reason: reason}
	if proxyID != Direct {
		if proxyURL, ok := s.profiles[proxyID]; ok {
			d.ProxyURL = proxyURL
		} else {
			d.ProxyID = Direct
			d.Reason = reason + "|missing-profile"
		}
	}
	d.ProxyResolves = s.cfg.TrustProxyDNS && d.ProxyURL != nil
	switch s.cfg.PlaylistPolicy {
	case PolicyPassthrough:
		d.Rewrite = false
	case PolicyAuto:
		d.Rewrite = d.ProxyID != Direct
	default:
		d.Rewrite = true
	}
	return d
}

func (r *Router) ClientFor(d Decision, timeout time.Duration) (*http.Client, error) {
	return r.ClientForChannel(d.ProxyID, "", timeout)
}

func (r *Router) ClientForChannel(hintProxyID, channelID string, timeout time.Duration) (*http.Client, error) {
	if timeout <= 0 {
		timeout = 30 * time.Second
	}
	_ = hintProxyID
	rt := &routingTransport{router: r, channelID: channelID}
	return &http.Client{Timeout: timeout, Transport: rt}, nil
}

func (r *Router) ClientForProxy(proxyID string, timeout time.Duration) (*http.Client, error) {
	if timeout <= 0 {
		timeout = 30 * time.Second
	}
	if proxyID == "" {
		proxyID = Direct
	}
	snap := r.snap.Load()
	if snap == nil {
		return nil, fmt.Errorf("router uninitialized")
	}
	if proxyID != Direct {
		if _, ok := snap.profiles[proxyID]; !ok {
			return nil, fmt.Errorf("unknown proxy %q", proxyID)
		}
	}
	transport, ok := snap.transports[proxyID]
	if !ok {
		return nil, fmt.Errorf("unknown proxy %q", proxyID)
	}
	return &http.Client{Timeout: timeout, Transport: transport}, nil
}

type routingTransport struct {
	router    *Router
	channelID string
}

func (t *routingTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	_, transport, _, err := t.router.transportForRequest(req.URL, "", t.channelID)
	if err != nil {
		return nil, err
	}
	return transport.RoundTrip(req)
}

func (r *Router) transportFor(targetURL, channelID string) (Decision, *http.Transport, uint64, error) {
	u, err := url.Parse(targetURL)
	if err != nil {
		u = nil
	}
	return r.transportForRequest(u, targetURL, channelID)
}

func (r *Router) transportForRequest(u *url.URL, rawURL, channelID string) (Decision, *http.Transport, uint64, error) {
	snap := r.snap.Load()
	if snap == nil {
		return Decision{}, nil, 0, fmt.Errorf("router uninitialized")
	}
	var decision Decision
	if u == nil || u.Host == "" {
		decision = Decision{ProxyID: Direct, Reason: "invalid-url", Rewrite: snap.cfg.PlaylistPolicy == PolicyRewrite}
	} else {
		decision = snap.resolveParsed(u, rawURL, channelID)
	}
	key := decision.ProxyID
	if key == "" {
		key = Direct
	}
	transport, ok := snap.transports[key]
	if !ok {
		return Decision{}, nil, 0, fmt.Errorf("unknown proxy %q", key)
	}
	return decision, transport, snap.generation, nil
}

func buildClient(proxyURL *url.URL, dialTimeout time.Duration) (*http.Client, error) {
	if dialTimeout <= 0 {
		dialTimeout = 10 * time.Second
	}
	tr := &http.Transport{
		Proxy: nil,
		DialContext: (&net.Dialer{
			Timeout:   dialTimeout,
			KeepAlive: 30 * time.Second,
		}).DialContext,
		ForceAttemptHTTP2:     true,
		MaxIdleConns:          64,
		MaxIdleConnsPerHost:   upstreamIdleConnsPerHost,
		IdleConnTimeout:       90 * time.Second,
		TLSHandshakeTimeout:   12 * time.Second,
		ResponseHeaderTimeout: 25 * time.Second,
		ExpectContinueTimeout: 1 * time.Second,
		TLSClientConfig:       UpstreamTLSConfig(),
	}
	if proxyURL != nil {
		compatTLSForProxy(tr)
		scheme := strings.ToLower(proxyURL.Scheme)
		switch scheme {
		case "http", "https":
			tr.Proxy = http.ProxyURL(proxyURL)
		case "socks5", "socks5h":
			u := *proxyURL
			if scheme == "socks5h" {
				u.Scheme = "socks5"
			}
			d, err := proxy.FromURL(&u, proxy.Direct)
			if err != nil {
				return nil, err
			}
			contextDialer, ok := d.(proxy.ContextDialer)
			if !ok {
				return nil, fmt.Errorf("SOCKS proxy dialer does not support context")
			}
			tr.DialContext = func(ctx context.Context, network, addr string) (net.Conn, error) {
				dialContext, cancel := context.WithTimeout(ctx, dialTimeout)
				defer cancel()
				return contextDialer.DialContext(dialContext, network, addr)
			}
			tr.Proxy = nil
		default:
			return nil, fmt.Errorf("unsupported proxy scheme %s", scheme)
		}
	}
	return &http.Client{Transport: tr}, nil
}

func compatTLSForProxy(tr *http.Transport) {
	tr.ForceAttemptHTTP2 = false
	tr.TLSNextProto = map[string]func(authority string, c *tls.Conn) http.RoundTripper{}
	tr.TLSClientConfig = UpstreamTLSConfig()
}

func (r *Router) ShouldRewriteURL(abs, channelID string) bool {
	snap := r.snap.Load()
	if snap == nil {
		return true
	}
	switch snap.cfg.PlaylistPolicy {
	case PolicyPassthrough:
		return false
	case PolicyAuto:
		return r.Resolve(abs, channelID).Rewrite
	default:
		return true
	}
}
