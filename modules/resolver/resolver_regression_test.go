package resolver

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/babywbx/kiln/modules/config"
)

func newTestService(t *testing.T, profile config.ResolverProfile) *Service {
	t.Helper()
	if profile.ID == "" {
		profile.ID = "edge"
	}
	if profile.TimeoutMS == 0 {
		profile.TimeoutMS = 5000
	}
	svc := New(Options{
		Profiles:     []config.ResolverProfile{profile},
		AllowedHosts: map[string]struct{}{"127.0.0.1": {}},
	})
	t.Cleanup(svc.Close)
	return svc
}

func TestSharedSourceRequestSurvivesLeaderCancel(t *testing.T) {
	t.Parallel()
	release := make(chan struct{})
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		hits.Add(1)
		<-release
		_, _ = w.Write([]byte(`{"source_url":"https://cdn.example.com/live.mpd","ttl_sec":60}`))
	}))
	defer srv.Close()

	svc := newTestService(t, config.ResolverProfile{SourceURL: srv.URL})
	q := SourceQuery{
		Channel:       config.Channel{ID: "channel-news", Ingress: "dash", Resolver: "edge"},
		BaseSourceURL: "https://origin.example.com/live.mpd",
	}

	leaderCtx, cancelLeader := context.WithCancel(context.Background())
	leaderErr := make(chan error, 1)
	go func() {
		_, err := svc.ResolveSource(leaderCtx, q)
		leaderErr <- err
	}()
	deadline := time.Now().Add(5 * time.Second)
	for hits.Load() == 0 {
		if time.Now().After(deadline) {
			t.Fatal("resolver request never started")
		}
		time.Sleep(time.Millisecond)
	}

	followerRes := make(chan error, 1)
	go func() {
		res, err := svc.ResolveSource(context.Background(), q)
		if err == nil && res.SourceURL != "https://cdn.example.com/live.mpd" {
			err = io.ErrUnexpectedEOF
		}
		followerRes <- err
	}()

	time.Sleep(20 * time.Millisecond)
	cancelLeader()
	if err := <-leaderErr; err == nil {
		t.Fatal("leader should observe its own cancellation")
	}
	close(release)
	if err := <-followerRes; err != nil {
		t.Fatalf("follower failed after leader cancel: %v", err)
	}
}

func TestResolverRefusesCrossOriginRedirect(t *testing.T) {
	t.Parallel()
	var leaked atomic.Bool
	other := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		if r.Header.Get("X-Resolver-Auth") != "" || strings.Contains(string(body), "upstream-session") {
			leaked.Store(true)
		}
		_, _ = w.Write([]byte(`{"source_url":"https://cdn.example.com/live.mpd"}`))
	}))
	defer other.Close()
	origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, other.URL, http.StatusTemporaryRedirect)
	}))
	defer origin.Close()

	svc := New(Options{
		Profiles: []config.ResolverProfile{{
			ID:        "edge",
			SourceURL: origin.URL,
			Headers:   map[string]string{"X-Resolver-Auth": "s3cret"},
			TimeoutMS: 5000,
		}},
		AllowedHosts: map[string]struct{}{"127.0.0.1": {}},
	})
	defer svc.Close()

	_, err := svc.ResolveSource(context.Background(), SourceQuery{
		Channel:       config.Channel{ID: "channel-news", Ingress: "dash", Resolver: "edge"},
		BaseSourceURL: "https://origin.example.com/live.mpd",
		BaseHeaders:   map[string]string{"Cookie": "upstream-session=abc"},
	})
	if err == nil || !strings.Contains(err.Error(), "another origin") {
		t.Fatalf("cross-origin redirect should be refused, got %v", err)
	}
	if leaked.Load() {
		t.Fatal("resolver credentials reached another origin")
	}
}

func TestReloadDiscardsInflightSourceResult(t *testing.T) {
	t.Parallel()
	started := make(chan struct{}, 1)
	release := make(chan struct{})
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		n := hits.Add(1)
		if n == 1 {
			started <- struct{}{}
			<-release
			_, _ = w.Write([]byte(`{"source_url":"https://old.example.com/live.mpd","ttl_sec":3600}`))
			return
		}
		_, _ = w.Write([]byte(`{"source_url":"https://new.example.com/live.mpd","ttl_sec":3600}`))
	}))
	defer srv.Close()

	profile := config.ResolverProfile{ID: "edge", SourceURL: srv.URL, TimeoutMS: 5000}
	svc := newTestService(t, profile)
	q := SourceQuery{
		Channel:       config.Channel{ID: "channel-news", Ingress: "dash", Resolver: "edge"},
		BaseSourceURL: "https://origin.example.com/live.mpd",
	}
	done := make(chan struct{})
	go func() {
		defer close(done)
		_, _ = svc.ResolveSource(context.Background(), q)
	}()
	<-started
	svc.Reload([]config.ResolverProfile{profile}, "", false)
	close(release)
	<-done

	res, err := svc.ResolveSource(context.Background(), q)
	if err != nil {
		t.Fatal(err)
	}
	if res.FromCache || res.SourceURL != "https://new.example.com/live.mpd" {
		t.Fatalf("stale result survived reload: %+v", res)
	}
}

func TestSourceCacheKeyTracksChannelHeaders(t *testing.T) {
	t.Parallel()
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		var req sourceRequestPayload
		_ = json.NewDecoder(r.Body).Decode(&req)
		_, _ = w.Write([]byte(`{"ttl_sec":3600}`))
	}))
	defer srv.Close()

	svc := newTestService(t, config.ResolverProfile{SourceURL: srv.URL})
	q := SourceQuery{
		Channel:       config.Channel{ID: "channel-news", Ingress: "dash", Resolver: "edge"},
		BaseSourceURL: "https://origin.example.com/live.mpd",
		BaseUserAgent: "Player/1",
		BaseHeaders:   map[string]string{"Cookie": "old"},
	}
	if _, err := svc.ResolveSource(context.Background(), q); err != nil {
		t.Fatal(err)
	}
	q.BaseHeaders = map[string]string{"Cookie": "new"}
	res, err := svc.ResolveSource(context.Background(), q)
	if err != nil {
		t.Fatal(err)
	}
	if res.FromCache || res.Headers["Cookie"] != "new" || hits.Load() != 2 {
		t.Fatalf("header change reused stale cache: fromCache=%v headers=%v hits=%d", res.FromCache, res.Headers, hits.Load())
	}
	q.BaseUserAgent = "Player/2"
	res, err = svc.ResolveSource(context.Background(), q)
	if err != nil {
		t.Fatal(err)
	}
	if res.FromCache || res.UserAgent != "Player/2" {
		t.Fatalf("user agent change reused stale cache: %+v", res)
	}
}

func TestKeyResolverCachesOnlyRequestedKIDs(t *testing.T) {
	t.Parallel()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`{"keys_map":{
			"00112233445566778899aabbccddeeff":"fedcba9876543210fedcba9876543210",
			"ffeeddccbbaa99887766554433221100":"deadbeefdeadbeefdeadbeefdeadbeef"
		}}`))
	}))
	defer srv.Close()

	svc := newTestService(t, config.ResolverProfile{KeyURL: srv.URL})
	_, err := svc.ResolveKeys(context.Background(), KeyQuery{
		Channel: config.Channel{ID: "channel-news", Ingress: "dash", Resolver: "edge"},
		KIDs:    []string{"00112233445566778899aabbccddeeff"},
	})
	if err != nil {
		t.Fatal(err)
	}
	for _, pair := range svc.AllKnownKeys() {
		if pair.KID == "ffeeddccbbaa99887766554433221100" {
			t.Fatal("unrequested KID was cached")
		}
	}
}

func TestSourceResolverRejectsOversizedContext(t *testing.T) {
	t.Parallel()
	big := strings.Repeat("a", maxContextBytes)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`{"context":{"blob":"` + big + `"}}`))
	}))
	defer srv.Close()

	svc := newTestService(t, config.ResolverProfile{SourceURL: srv.URL})
	_, err := svc.ResolveSource(context.Background(), SourceQuery{
		Channel:       config.Channel{ID: "channel-news", Ingress: "dash", Resolver: "edge"},
		BaseSourceURL: "https://origin.example.com/live.mpd",
	})
	if err == nil {
		t.Fatal("oversized context should be rejected")
	}
}
