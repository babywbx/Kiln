package pull

import (
	"context"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/babywbx/kiln/modules/apperr"
	"github.com/babywbx/kiln/modules/observe"
	"github.com/babywbx/kiln/modules/proxyegress"
	"github.com/babywbx/kiln/modules/security"
)

type Client struct {
	router        *proxyegress.Router
	observe       *observe.Service
	allowed       map[string]struct{}
	maxPlaylist   int64
	stall         time.Duration
	pinned        http.RoundTripper
	defaultClient *http.Client
	upgradeClient *http.Client
}

var pullScratchPool = sync.Pool{
	New: func() any {
		b := make([]byte, 32<<10)
		return &b
	},
}

const (
	errorBodyDrainLimit   = 2048
	errorBodyDrainTimeout = 100 * time.Millisecond
)

type Options struct {
	Observe      *observe.Service
	Allowed      map[string]struct{}
	MaxPlaylist  int64
	ProxyURL     string
	Router       *proxyegress.Router
	StallTimeout time.Duration
}

func New(opt Options) *Client {
	if opt.StallTimeout <= 0 {
		opt.StallTimeout = 30 * time.Second
	}
	if opt.MaxPlaylist <= 0 {
		opt.MaxPlaylist = 8 << 20
	}
	tr := &http.Transport{
		Proxy:           nil,
		TLSClientConfig: proxyegress.UpstreamTLSConfig(),
		DialContext: (&net.Dialer{
			Timeout:   10 * time.Second,
			KeepAlive: 30 * time.Second,
		}).DialContext,
		ForceAttemptHTTP2:     true,
		MaxIdleConns:          100,
		MaxIdleConnsPerHost:   proxyegress.UpstreamIdleConnsPerHost(),
		IdleConnTimeout:       90 * time.Second,
		TLSHandshakeTimeout:   10 * time.Second,
		ExpectContinueTimeout: 1 * time.Second,
		ResponseHeaderTimeout: 20 * time.Second,
	}
	if opt.ProxyURL != "" && opt.Router == nil {
		if u, err := url.Parse(opt.ProxyURL); err == nil {
			tr.Proxy = http.ProxyURL(u)
		}
	}
	client := &Client{
		router:      opt.Router,
		observe:     opt.Observe,
		allowed:     opt.Allowed,
		maxPlaylist: opt.MaxPlaylist,
		stall:       opt.StallTimeout,
		pinned:      proxyegress.NewPinnedTransport(tr, opt.Router, "", opt.Allowed),
	}
	client.defaultClient = client.buildPinnedClient(nil, nil, false, false)
	client.upgradeClient = client.buildPinnedClient(nil, nil, false, true)
	return client
}

type Result struct {
	Body          io.ReadCloser
	Header        http.Header
	StatusCode    int
	ContentLength int64
	ContentType   string
	FinalURL      string
	ProxyID       string
	ProxyReason   string
}

type Request struct {
	URL                      string
	UserAgent                string
	Headers                  map[string]string
	ForwardHeaders           http.Header
	HeaderOrigin             string
	ChannelID                string
	StopRedirect             bool
	PreserveMediaErrors      bool
	UpgradeInsecureRedirects bool
}

func (c *Client) Get(ctx context.Context, req Request) (Result, error) {
	return c.Do(ctx, http.MethodGet, req)
}

func (c *Client) Do(ctx context.Context, method string, req Request) (result Result, resultErr error) {
	ctx, trace := startRequestTrace(ctx, method)
	defer func() {
		trace.finish(result.StatusCode, resultErr)
	}()
	ctx, abandon := context.WithCancel(ctx)
	defer func() {
		if resultErr != nil {
			abandon()
		}
	}()
	httpReq, reqErr := http.NewRequestWithContext(proxyegress.WithChannelID(ctx, req.ChannelID), method, req.URL, nil)
	if reqErr != nil {
		if err := security.MediaHostOK(req.URL, c.allowed); err != nil {
			return Result{}, apperr.Wrap(apperr.CodeForbidden, 403, "upstream host not allowed", err)
		}
		if method != http.MethodGet && method != http.MethodHead {
			return Result{}, apperr.New(apperr.CodeInvalid, 400, "unsupported upstream method")
		}
		return Result{}, apperr.Wrap(apperr.CodeInvalid, 400, "bad upstream url", reqErr)
	}
	trace.setHost(httpReq.URL.Hostname())
	if err := security.MediaHostURLOK(httpReq.URL, c.allowed); err != nil {
		return Result{}, apperr.Wrap(apperr.CodeForbidden, 403, "upstream host not allowed", err)
	}
	if method != http.MethodGet && method != http.MethodHead {
		return Result{}, apperr.New(apperr.CodeInvalid, 400, "unsupported upstream method")
	}
	if req.UserAgent != "" {
		httpReq.Header.Set("User-Agent", req.UserAgent)
	}
	for name, values := range req.ForwardHeaders {
		for _, value := range values {
			if name != "" && value != "" {
				httpReq.Header.Add(name, value)
			}
		}
	}
	var originURL *url.URL
	if req.HeaderOrigin != "" {
		if parsedOrigin, err := url.Parse(req.HeaderOrigin); err == nil {
			originURL = parsedOrigin
		}
	}
	if originURL != nil && len(req.Headers) > 0 && sameOriginURL(httpReq.URL, originURL) {
		for k, v := range req.Headers {
			if k != "" && v != "" {
				httpReq.Header.Set(k, v)
			}
		}
	}
	injectRequestTrace(ctx, httpReq.Header)

	proxyID := proxyegress.Direct
	reason := "fallback"
	if c.router != nil {
		d := c.router.ResolveURL(httpReq.URL, req.URL, req.ChannelID)
		proxyID, reason = d.ProxyID, d.Reason
	}
	client := c.pinnedClient(originURL, req.Headers, req.StopRedirect, req.UpgradeInsecureRedirects)

	resp, err := client.Do(httpReq)
	if err != nil {
		return Result{}, apperr.Wrap(apperr.CodeUpstream, 502, "upstream request failed", err)
	}
	resp.Body = newStallGuard(resp.Body, c.observe, c.stall, abandon)
	if resp.StatusCode >= 400 {
		drainErrorBody(resp.Body, resp.ContentLength)
		if req.PreserveMediaErrors && (resp.StatusCode == http.StatusNotFound ||
			resp.StatusCode == http.StatusGone ||
			resp.StatusCode == http.StatusRequestedRangeNotSatisfiable) {
			header := make(http.Header)
			if resp.StatusCode == http.StatusRequestedRangeNotSatisfiable {
				if contentRange := resp.Header.Get("Content-Range"); contentRange != "" {
					header.Set("Content-Range", contentRange)
				}
			}
			return Result{
				Body: http.NoBody, Header: header, StatusCode: resp.StatusCode, ContentLength: -1,
				FinalURL: resp.Request.URL.String(), ProxyID: proxyID, ProxyReason: reason,
			}, nil
		}
		return Result{}, apperr.NewUpstreamStatus(resp.StatusCode, fmt.Sprintf("upstream status %d", resp.StatusCode))
	}
	return Result{
		Body:          resp.Body,
		Header:        resp.Header,
		StatusCode:    resp.StatusCode,
		ContentLength: resp.ContentLength,
		ContentType:   resp.Header.Get("Content-Type"),
		FinalURL:      resp.Request.URL.String(),
		ProxyID:       proxyID,
		ProxyReason:   reason,
	}, nil
}

func drainErrorBody(body io.ReadCloser, contentLength int64) {
	if contentLength < 0 || contentLength > errorBodyDrainLimit {
		_ = body.Close()
		return
	}
	done := make(chan struct{})
	timer := time.AfterFunc(errorBodyDrainTimeout, func() {
		_ = body.Close()
		close(done)
	})
	_, _ = io.Copy(io.Discard, body)
	if !timer.Stop() {
		<-done
	}
	_ = body.Close()
}

func (c *Client) GetBytes(ctx context.Context, req Request) ([]byte, string, error) {
	return c.GetBytesLimit(ctx, req, c.maxPlaylist)
}

func (c *Client) GetBytesReserve(ctx context.Context, req Request, reserve func(int64) error) ([]byte, string, error) {
	return c.GetBytesLimitReserve(ctx, req, c.maxPlaylist, reserve)
}

func (c *Client) GetBytesLimit(ctx context.Context, req Request, max int64) ([]byte, string, error) {
	return c.GetBytesLimitReserve(ctx, req, max, nil)
}

func (c *Client) GetBytesLimitReserve(ctx context.Context, req Request, max int64, reserve func(int64) error) ([]byte, string, error) {
	if max <= 0 {
		max = c.maxPlaylist
	}
	res, err := c.Get(ctx, req)
	if err != nil {
		return nil, "", err
	}
	defer res.Body.Close()
	var b []byte
	knownLength := res.ContentLength
	if knownLength >= 0 {
		maxInt := int64(^uint(0) >> 1)
		if knownLength > max || knownLength > maxInt {
			return nil, "", apperr.New(apperr.CodeUpstream, 502, "upstream response too large")
		}
		if reserve != nil && knownLength > 0 {
			if err := reserve(knownLength); err != nil {
				return nil, "", err
			}
		}
		b = make([]byte, 0, int(knownLength))
	} else if max > 0 {
		scratchCap := min(int64(32<<10), max)
		if reserve != nil {
			if err := reserve(scratchCap); err != nil {
				return nil, "", err
			}
		}
		scratchPtr := pullScratchPool.Get().(*[]byte)
		scratchReleased := false
		releaseScratch := func() {
			if !scratchReleased {
				scratchReleased = true
				pullScratchPool.Put(scratchPtr)
			}
		}
		defer releaseScratch()
		scratch := (*scratchPtr)[:0:int(scratchCap)]
		for {
			if int64(len(scratch)) == max {
				done, readErr := confirmBodyEnd(res.Body, "upstream response too large")
				if readErr != nil {
					return nil, "", readErr
				}
				if done {
					out := make([]byte, len(scratch))
					copy(out, scratch)
					releaseScratch()
					if reserve != nil && len(out) > 0 {
						if err := reserve(int64(len(out))); err != nil {
							return nil, "", err
						}
					}
					return out, res.FinalURL, nil
				}
				continue
			}
			if len(scratch) == cap(scratch) {
				next := min(scratchCap*2, max)
				if next <= scratchCap {
					return nil, "", apperr.New(apperr.CodeUpstream, 502, "upstream response too large")
				}
				if reserve != nil {
					if next > int64(^uint64(0)>>1)-scratchCap {
						return nil, "", apperr.New(apperr.CodeUpstream, 502, "upstream response too large")
					}
					if err := reserve(scratchCap + next); err != nil {
						return nil, "", err
					}
				}
				b = make([]byte, len(scratch), next)
				copy(b, scratch)
				releaseScratch()
				if reserve != nil {
					if err := reserve(next); err != nil {
						return nil, "", err
					}
				}
				break
			}
			n, readErr := res.Body.Read(scratch[len(scratch):cap(scratch)])
			scratch = scratch[:len(scratch)+n]
			if readErr == io.EOF {
				out := make([]byte, len(scratch))
				copy(out, scratch)
				releaseScratch()
				if reserve != nil && len(out) > 0 {
					if err := reserve(int64(len(out))); err != nil {
						return nil, "", err
					}
				}
				return out, res.FinalURL, nil
			}
			if readErr != nil {
				return nil, "", apperr.Wrap(apperr.CodeUpstream, 502, "read upstream body failed", readErr)
			}
		}
	}
	for {
		if knownLength >= 0 && int64(len(b)) == knownLength {
			done, readErr := confirmBodyEnd(res.Body, "upstream response exceeds content length")
			if readErr != nil {
				return nil, "", readErr
			}
			if done {
				return b, res.FinalURL, nil
			}
			continue
		}
		if int64(len(b)) == max {
			done, readErr := confirmBodyEnd(res.Body, "upstream response too large")
			if readErr != nil {
				return nil, "", readErr
			}
			if done {
				return b, res.FinalURL, nil
			}
			continue
		}
		if len(b) == cap(b) {
			oldCapacity := int64(cap(b))
			next := oldCapacity * 2
			if next < 32<<10 {
				next = 32 << 10
			}
			if next > max {
				next = max
			}
			if next <= oldCapacity {
				return nil, "", apperr.New(apperr.CodeUpstream, 502, "upstream response too large")
			}
			if reserve != nil {
				if next > int64(^uint64(0)>>1)-oldCapacity {
					return nil, "", apperr.New(apperr.CodeUpstream, 502, "upstream response too large")
				}
				if err := reserve(oldCapacity + next); err != nil {
					return nil, "", err
				}
			}
			grown := make([]byte, len(b), next)
			copy(grown, b)
			b = grown
			if reserve != nil {
				if err := reserve(next); err != nil {
					return nil, "", err
				}
			}
		}
		n, readErr := res.Body.Read(b[len(b):cap(b)])
		b = b[:len(b)+n]
		if int64(len(b)) > max {
			return nil, "", apperr.New(apperr.CodeUpstream, 502, "upstream response too large")
		}
		if readErr == io.EOF {
			return b, res.FinalURL, nil
		}
		if readErr != nil {
			return nil, "", apperr.Wrap(apperr.CodeUpstream, 502, "read upstream body failed", readErr)
		}
	}
}

func confirmBodyEnd(body io.Reader, overflowMessage string) (bool, error) {
	var extra [1]byte
	n, err := body.Read(extra[:])
	if n > 0 {
		return false, apperr.New(apperr.CodeUpstream, 502, overflowMessage)
	}
	if err == io.EOF {
		return true, nil
	}
	if err != nil {
		return false, apperr.Wrap(apperr.CodeUpstream, 502, "read upstream body failed", err)
	}
	return false, nil
}

func (c *Client) Router() *proxyegress.Router { return c.router }

func (c *Client) ExplicitlyAllowsURL(rawURL string) bool {
	u, err := url.Parse(rawURL)
	if err != nil {
		return false
	}
	host := strings.ToLower(strings.TrimSuffix(u.Hostname(), "."))
	_, ok := c.allowed[host]
	return host != "" && ok
}

func (c *Client) PinURL(ctx context.Context, rawURL string) (*url.URL, error) {
	return security.PinPublicProbeURL(ctx, rawURL, c.allowed)
}

func (c *Client) UpgradeInsecureURL(u *url.URL) bool {
	return upgradeInsecureURL(u, c.allowed)
}

func (c *Client) pinnedClient(
	originURL *url.URL,
	customHeaders map[string]string,
	stopRedirect bool,
	upgradeInsecure bool,
) *http.Client {
	if originURL == nil && len(customHeaders) == 0 && !stopRedirect {
		if upgradeInsecure && c.upgradeClient != nil {
			return c.upgradeClient
		}
		if !upgradeInsecure && c.defaultClient != nil {
			return c.defaultClient
		}
	}
	return c.buildPinnedClient(originURL, customHeaders, stopRedirect, upgradeInsecure)
}

func (c *Client) buildPinnedClient(
	originURL *url.URL,
	customHeaders map[string]string,
	stopRedirect bool,
	upgradeInsecure bool,
) *http.Client {
	return &http.Client{
		Transport: c.pinned,
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			upgraded := upgradeInsecure && c.UpgradeInsecureURL(req.URL)
			if stopRedirect {
				if upgraded && req.Response != nil {
					if req.Response.Header == nil {
						req.Response.Header = make(http.Header)
					}
					req.Response.Header.Set("Location", req.URL.String())
				}
				return http.ErrUseLastResponse
			}
			if req.Response != nil {
				_ = req.Response.Body.Close()
				req.Response.Body = http.NoBody
			}
			if len(via) >= 8 {
				return fmt.Errorf("too many redirects")
			}
			if !sameOriginURL(req.URL, originURL) {
				for name := range customHeaders {
					req.Header.Del(name)
				}
				req.Header.Del("Referer")
			}
			return nil
		},
	}
}

func upgradeInsecureURL(u *url.URL, allowedPrivate map[string]struct{}) bool {
	if u == nil || u.Scheme != "http" {
		return false
	}
	host := strings.ToLower(strings.TrimSuffix(u.Hostname(), "."))
	if host == "" || isLocalOrSpecialHost(host) {
		return false
	}
	if _, explicitlyAllowed := allowedPrivate[host]; explicitlyAllowed {
		return false
	}
	if port := u.Port(); port != "" && port != "80" {
		return false
	}
	u.Scheme = "https"
	u.Host = host
	if strings.Contains(u.Host, ":") {
		u.Host = "[" + u.Host + "]"
	}
	return true
}

func isLocalOrSpecialHost(host string) bool {
	if strings.Contains(host, "%") || host == "localhost" || strings.HasSuffix(host, ".localhost") || strings.HasSuffix(host, ".local") || strings.HasSuffix(host, ".internal") {
		return true
	}
	addr, err := netip.ParseAddr(host)
	if err != nil {
		return false
	}
	return !security.IsPublicAddr(addr)
}

func sameOriginURL(a, b *url.URL) bool {
	if a == nil || b == nil {
		return false
	}
	hostA := a.Hostname()
	hostB := b.Hostname()
	if hostA == "" || hostB == "" {
		return false
	}
	return strings.EqualFold(a.Scheme, b.Scheme) &&
		strings.EqualFold(strings.TrimSuffix(hostA, "."), strings.TrimSuffix(hostB, ".")) &&
		originPort(a) == originPort(b)
}

func originPort(u *url.URL) string {
	if port := u.Port(); port != "" {
		return port
	}
	if strings.EqualFold(u.Scheme, "http") {
		return "80"
	}
	if strings.EqualFold(u.Scheme, "https") {
		return "443"
	}
	return ""
}

type stallGuard struct {
	rc           io.ReadCloser
	obs          *observe.Service
	stall        time.Duration
	started      time.Time
	lastActivity atomic.Int64
	closed       atomic.Bool
	mu           sync.Mutex
	watch        *time.Timer
	abandon      context.CancelFunc
}

func newStallGuard(
	rc io.ReadCloser, obs *observe.Service, stall time.Duration, abandon context.CancelFunc,
) *stallGuard {
	s := &stallGuard{
		rc:      rc,
		obs:     obs,
		stall:   stall,
		started: time.Now(),
		abandon: abandon,
	}
	s.mu.Lock()
	s.watch = time.AfterFunc(stall, s.checkStall)
	s.mu.Unlock()
	return s
}

func (s *stallGuard) checkStall() {
	if s.closed.Load() {
		return
	}
	elapsed := time.Since(s.started) - time.Duration(s.lastActivity.Load())
	rem := s.stall - elapsed
	if rem <= 0 {
		s.abandon()
		return
	}
	s.mu.Lock()
	if !s.closed.Load() && s.watch != nil {
		s.watch.Reset(rem)
	}
	s.mu.Unlock()
}

func (s *stallGuard) Read(p []byte) (int, error) {
	n, err := s.rc.Read(p)
	if n > 0 {
		if s.obs != nil {
			s.obs.AddBytesIn(int64(n))
		}
		s.lastActivity.Store(int64(time.Since(s.started)))
	}
	return n, err
}

func (s *stallGuard) Close() error {
	s.closed.Store(true)
	s.mu.Lock()
	if s.watch != nil {
		s.watch.Stop()
	}
	s.mu.Unlock()
	s.abandon()
	return s.rc.Close()
}
