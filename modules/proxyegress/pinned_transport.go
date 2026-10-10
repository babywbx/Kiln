package proxyegress

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/babywbx/kiln/modules/security"
)

// NewTrustedProxyTransport pins like NewPinnedTransport, except that a proxy
// configured on base resolves the destination itself. Direct requests, which
// have no proxy to delegate to, are still resolved and pinned locally.
func NewTrustedProxyTransport(
	base *http.Transport,
	allowedPrivate map[string]struct{},
) http.RoundTripper {
	transport, _ := newPinnedTransport(base, nil, "", allowedPrivate, security.PinPublicProbeURL).(*pinnedTransport)
	transport.trustProxyDNS = true
	return transport
}

func NewPinnedTransport(
	base *http.Transport,
	router *Router,
	channelID string,
	allowedPrivate map[string]struct{},
) http.RoundTripper {
	return newPinnedTransport(base, router, channelID, allowedPrivate, security.PinPublicProbeURL)
}

const (
	maxTransportRebuilds = 4
	maxPinnedTransports  = 256
)

var ErrUnpinnableProxyTarget = errors.New("plain HTTP target cannot be securely pinned through an HTTP proxy")

type channelIDContextKey struct{}

func WithChannelID(ctx context.Context, channelID string) context.Context {
	if channelID == "" {
		return ctx
	}
	return context.WithValue(ctx, channelIDContextKey{}, channelID)
}

type destinationPinner func(context.Context, string, map[string]struct{}) (*url.URL, error)

func newPinnedTransport(
	base *http.Transport,
	router *Router,
	channelID string,
	allowedPrivate map[string]struct{},
	pin destinationPinner,
) http.RoundTripper {
	return &pinnedTransport{
		base:           base,
		router:         router,
		channelID:      channelID,
		allowedPrivate: allowedPrivate,
		pin:            pin,
		transports:     map[pinnedTransportKey]pinnedTransportEntry{},
	}
}

type pinnedTransport struct {
	base           *http.Transport
	router         *Router
	channelID      string
	allowedPrivate map[string]struct{}
	pin            destinationPinner
	trustProxyDNS  bool
	mu             sync.RWMutex
	generation     uint64
	transports     map[pinnedTransportKey]pinnedTransportEntry
}

type pinnedTransportKey struct {
	base              *http.Transport
	scheme            string
	authority         string
	serverName        string
	proxy             string
	proxyViaTransport bool
	proxyResolves     bool
}

type pinnedTransportEntry struct {
	pinnedHost string
	transport  *http.Transport
}

func (t *pinnedTransport) CloseIdleConnections() {
	t.mu.RLock()
	defer t.mu.RUnlock()
	for _, entry := range t.transports {
		entry.transport.CloseIdleConnections()
	}
}

func (t *pinnedTransport) RoundTrip(request *http.Request) (*http.Response, error) {
	originalURL := request.URL.String()
	var pinnedURL *url.URL

	channelID := t.channelID
	if channelID == "" {
		if contextual, ok := request.Context().Value(channelIDContextKey{}).(string); ok {
			channelID = contextual
		}
	}
	for attempt := 0; attempt < maxTransportRebuilds; attempt++ {
		base := t.base
		generation := uint64(0)
		var selectedProxy *url.URL
		proxyResolves := false
		if t.router != nil {
			decision, selected, selectedGeneration, err := t.router.transportForRequest(request.URL, originalURL, channelID)
			if err != nil {
				return nil, err
			}
			selectedProxy = decision.ProxyURL
			proxyResolves = decision.ProxyResolves
			base = selected
			generation = selectedGeneration
		}
		if base == nil {
			return nil, fmt.Errorf("pinned transport requires a base transport or router")
		}
		proxyViaTransport := false
		if base.Proxy != nil {
			proxyURL, err := base.Proxy(request)
			if err != nil {
				return nil, err
			}
			selectedProxy = proxyURL
			proxyViaTransport = proxyURL != nil
		}
		proxyResolves = proxyResolves || (t.trustProxyDNS && selectedProxy != nil)
		proxyKey := ""
		if selectedProxy != nil {
			proxyKey = selectedProxy.String()
		}
		if !proxyResolves && proxyViaTransport && strings.EqualFold(request.URL.Scheme, "http") &&
			(strings.EqualFold(selectedProxy.Scheme, "http") || strings.EqualFold(selectedProxy.Scheme, "https")) {
			return nil, ErrUnpinnableProxyTarget
		}
		serverName := request.URL.Hostname()
		dialHost := serverName
		if proxyResolves {
			if err := security.MediaHostURLOK(request.URL, t.allowedPrivate); err != nil {
				return nil, err
			}
		} else {
			if pinnedURL == nil {
				resolved, err := t.pin(request.Context(), originalURL, t.allowedPrivate)
				if err != nil {
					return nil, err
				}
				pinnedURL = resolved
			}
			dialHost = pinnedURL.Hostname()
		}
		key := pinnedTransportKey{
			base:              base,
			scheme:            request.URL.Scheme,
			authority:         request.URL.Host,
			serverName:        serverName,
			proxy:             proxyKey,
			proxyViaTransport: proxyViaTransport,
			proxyResolves:     proxyResolves,
		}
		transport := t.transport(key, dialHost, generation)
		if transport == nil {
			continue
		}
		pinnedRequest := request
		if !proxyResolves {
			shallow := *request
			shallow.URL = pinnedURL
			shallow.Host = request.URL.Host
			pinnedRequest = &shallow
		}
		response, err := transport.RoundTrip(pinnedRequest)
		if response != nil {
			response.Request = request
		}
		return response, err
	}
	return nil, fmt.Errorf("pinned transport invalidated by concurrent router reloads")
}

func (t *pinnedTransport) transport(key pinnedTransportKey, pinnedHost string, generation uint64) *http.Transport {
	t.mu.RLock()
	if generation == t.generation {
		if entry, ok := t.transports[key]; ok && entry.pinnedHost == pinnedHost {
			tr := entry.transport
			t.mu.RUnlock()
			return tr
		}
	} else if generation < t.generation {
		t.mu.RUnlock()
		return nil
	}
	t.mu.RUnlock()

	t.mu.Lock()
	defer t.mu.Unlock()
	if generation < t.generation {
		return nil
	}
	if generation > t.generation {
		for _, entry := range t.transports {
			entry.transport.CloseIdleConnections()
		}
		clear(t.transports)
		t.generation = generation
	}
	if entry, ok := t.transports[key]; ok {
		if entry.pinnedHost == pinnedHost {
			return entry.transport
		}
		entry.transport.CloseIdleConnections()
	}
	if len(t.transports) >= maxPinnedTransports {
		for _, entry := range t.transports {
			entry.transport.CloseIdleConnections()
		}
		clear(t.transports)
	}
	transport := key.base.Clone()
	if key.proxyViaTransport {
		proxyURL, err := url.Parse(key.proxy)
		if err != nil {
			return nil
		}
		transport.Proxy = http.ProxyURL(proxyURL)
	} else if key.proxy == "" {
		transport.Proxy = nil
	}
	if key.scheme == "https" && transport.TLSClientConfig == nil {
		transport.TLSClientConfig = UpstreamTLSConfig()
	}
	if transport.TLSClientConfig != nil {
		transport.TLSClientConfig.ServerName = ""
		if key.scheme == "https" {
			transport.TLSClientConfig.ServerName = key.serverName
		}
	}
	if key.scheme == "https" && key.proxyViaTransport {
		proxyURL, err := url.Parse(key.proxy)
		if err != nil {
			return nil
		}
		if strings.EqualFold(proxyURL.Scheme, "https") &&
			transport.DialTLSContext == nil && transport.DialTLS == nil { //nolint:staticcheck // Preserve the legacy hook.
			proxyTLS := transport.TLSClientConfig.Clone()
			proxyTLS.ServerName = proxyURL.Hostname()
			transport.DialTLSContext = pinnedProxyTLSDialer(
				transport.DialContext, proxyTLS, transport.TLSHandshakeTimeout,
			)
		}
	}
	t.transports[key] = pinnedTransportEntry{pinnedHost: pinnedHost, transport: transport}
	return transport
}

func pinnedProxyTLSDialer(
	dial func(context.Context, string, string) (net.Conn, error),
	config *tls.Config,
	timeout time.Duration,
) func(context.Context, string, string) (net.Conn, error) {
	if dial == nil {
		dial = (&net.Dialer{}).DialContext
	}
	return func(ctx context.Context, network, address string) (net.Conn, error) {
		connection, err := dial(ctx, network, address)
		if err != nil {
			return nil, err
		}
		handshakeCtx := ctx
		cancel := func() {}
		if timeout > 0 {
			handshakeCtx, cancel = context.WithTimeout(ctx, timeout)
		}
		defer cancel()
		tlsConnection := tls.Client(connection, config.Clone())
		if err := tlsConnection.HandshakeContext(handshakeCtx); err != nil {
			_ = connection.Close()
			return nil, err
		}
		return tlsConnection, nil
	}
}
