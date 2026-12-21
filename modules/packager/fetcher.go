package packager

import (
	"context"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/http"
	"sync/atomic"

	"github.com/babywbx/kiln/modules/pull"
	"github.com/babywbx/kiln/modules/version"
)

type CredUpdater interface {
	UpdateCredentials(sourceURL, userAgent string, headers map[string]string)
}

type pullCreds struct {
	userAgent    string
	headers      map[string]string
	headerOrigin string
}

type PullFetcher struct {
	Client                   *pull.Client
	ChannelID                string
	UserAgent                string
	Headers                  map[string]string
	HeaderOrigin             string
	MaxBytes                 int64
	UpgradeInsecureRedirects bool
	creds                    atomic.Pointer[pullCreds]
}

func (f *PullFetcher) UpdateCredentials(sourceURL, userAgent string, headers map[string]string) {
	f.creds.Store(&pullCreds{
		userAgent:    userAgent,
		headers:      maps.Clone(headers),
		headerOrigin: sourceURL,
	})
}

func (f *PullFetcher) activeCreds() (string, map[string]string, string) {
	if c := f.creds.Load(); c != nil {
		return version.UserAgent(c.userAgent), c.headers, c.headerOrigin
	}
	return version.UserAgent(f.UserAgent), f.Headers, f.HeaderOrigin
}

func (f *PullFetcher) FetchClock(ctx context.Context, url, method string) ([]byte, string, error) {
	if f.Client == nil {
		return nil, "", errors.New("packager: no upstream client")
	}
	ua, hdrs, origin := f.activeCreds()
	res, err := f.Client.Do(ctx, method, pull.Request{
		URL: url, UserAgent: ua, Headers: hdrs,
		HeaderOrigin: origin, ChannelID: f.ChannelID,
		UpgradeInsecureRedirects: f.UpgradeInsecureRedirects,
	})
	if err != nil {
		return nil, "", err
	}
	defer res.Body.Close()
	body, err := io.ReadAll(io.LimitReader(res.Body, 4097))
	if err != nil {
		return nil, "", err
	}
	if len(body) > 4096 {
		return nil, "", fmt.Errorf("clock response too large")
	}
	if method == http.MethodHead {
		body = nil
	}
	return body, res.Header.Get("Date"), nil
}

func (f *PullFetcher) Fetch(ctx context.Context, url string) ([]byte, string, error) {
	if f.Client == nil {
		return nil, "", errors.New("packager: no upstream client")
	}
	ua, hdrs, origin := f.activeCreds()
	return f.Client.GetBytes(ctx, pull.Request{
		URL:                      url,
		UserAgent:                ua,
		Headers:                  hdrs,
		HeaderOrigin:             origin,
		ChannelID:                f.ChannelID,
		UpgradeInsecureRedirects: f.UpgradeInsecureRedirects,
	})
}

func (f *PullFetcher) FetchManifestReserved(ctx context.Context, url string, reserve func(int64) error) ([]byte, string, error) {
	if f.Client == nil {
		return nil, "", errors.New("packager: no upstream client")
	}
	ua, hdrs, origin := f.activeCreds()
	return f.Client.GetBytesReserve(ctx, pull.Request{
		URL:                      url,
		UserAgent:                ua,
		Headers:                  hdrs,
		HeaderOrigin:             origin,
		ChannelID:                f.ChannelID,
		UpgradeInsecureRedirects: f.UpgradeInsecureRedirects,
	}, reserve)
}

func (f *PullFetcher) FetchReserved(ctx context.Context, url string, reserve func(int64) error) ([]byte, string, error) {
	if f.Client == nil {
		return nil, "", errors.New("packager: no upstream client")
	}
	ua, hdrs, origin := f.activeCreds()
	return f.Client.GetBytesLimitReserve(ctx, pull.Request{
		URL:                      url,
		UserAgent:                ua,
		Headers:                  hdrs,
		HeaderOrigin:             origin,
		ChannelID:                f.ChannelID,
		UpgradeInsecureRedirects: f.UpgradeInsecureRedirects,
	}, f.MaxBytes, reserve)
}

func NewPullFetcher(client *pull.Client, maxBytes int64) func(req Request) Fetcher {
	return func(req Request) Fetcher {
		return &PullFetcher{
			Client:                   client,
			ChannelID:                req.ChannelID,
			UserAgent:                req.UserAgent,
			Headers:                  req.Headers,
			HeaderOrigin:             req.SourceURL,
			MaxBytes:                 maxBytes,
			UpgradeInsecureRedirects: req.UpgradeInsecureRedirects,
		}
	}
}
