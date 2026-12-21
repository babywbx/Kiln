package resolver

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/babywbx/kiln/modules/config"
	"github.com/babywbx/kiln/modules/packager/mpd"
)

func TestTwoStageSourceAndKeyPipelineWithSingleflight(t *testing.T) {
	t.Parallel()

	var sourceHits atomic.Int32
	var keyHits atomic.Int32

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("X-Resolver-Secret") != "top-secret" {
			http.Error(w, "forbidden", http.StatusForbidden)
			return
		}
		switch r.URL.Path {
		case "/source":
			sourceHits.Add(1)
			time.Sleep(15 * time.Millisecond)
			var req sourceRequestPayload
			if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
				http.Error(w, err.Error(), http.StatusBadRequest)
				return
			}
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{
				"source_url": "https://cdn.example.com/live/channel-news/manifest.mpd?sig=ephemeral",
				"user_agent": "CustomGateway/3.0",
				"headers": {
					"Authorization": "Bearer session-token",
					"X-Remove-Me": null,
					"X-Empty-Allowed": ""
				},
				"ttl_sec": 300,
				"context": {"ticket": "stage1-ticket-99"}
			}`))
		case "/key":
			keyHits.Add(1)
			time.Sleep(15 * time.Millisecond)
			var req keyRequestPayload
			if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
				http.Error(w, err.Error(), http.StatusBadRequest)
				return
			}
			var ctxMap map[string]string
			_ = json.Unmarshal(req.Context, &ctxMap)
			if ctxMap["ticket"] != "stage1-ticket-99" {
				http.Error(w, "missing stage1 context", http.StatusBadRequest)
				return
			}
			if len(req.PSSH) != 1 || req.PSSH[0].Value != "AAAANHBzc2g=" {
				http.Error(w, "missing pssh", http.StatusBadRequest)
				return
			}
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{
				"keys": [
					{"kid": "00112233-4455-6677-8899-aabbccddeeff", "key": "fedcba9876543210fedcba9876543210"}
				],
				"ttl_sec": 600
			}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	now := time.Date(2026, 12, 21, 6, 0, 0, 0, time.UTC)
	var clockMu sync.Mutex
	clockNow := func() time.Time {
		clockMu.Lock()
		defer clockMu.Unlock()
		return now
	}
	advanceClock := func(d time.Duration) {
		clockMu.Lock()
		now = now.Add(d)
		clockMu.Unlock()
	}

	svc := New(Options{
		Profiles: []config.ResolverProfile{{
			ID:        "edge-resolver",
			Name:      "Edge Resolver",
			SourceURL: srv.URL + "/source",
			KeyURL:    srv.URL + "/key",
			Proxy:     "direct",
			Headers:   map[string]string{"X-Resolver-Secret": "top-secret"},
			TimeoutMS: 3000,
		}},
		AllowedHosts: map[string]struct{}{"127.0.0.1": {}},
		Now:          clockNow,
	})
	defer svc.Close()

	ch := config.Channel{
		ID:        "channel-news",
		Title:     "News Channel",
		Ingress:   "dash",
		SourceURL: "https://origin.example.com/channel-news.mpd",
		Resolver:  "edge-resolver",
	}
	baseHeaders := map[string]string{
		"Referer":     "https://origin.example.com/",
		"X-Remove-Me": "legacy",
	}

	const callers = 32
	var wg sync.WaitGroup
	wg.Add(callers)
	results := make([]ResolvedSource, callers)
	errs := make([]error, callers)
	for i := range callers {
		go func(idx int) {
			defer wg.Done()
			results[idx], errs[idx] = svc.ResolveSource(context.Background(), SourceQuery{
				Channel:       ch,
				BaseSourceURL: ch.SourceURL,
				BaseUserAgent: "Kiln/1.2.0",
				BaseHeaders:   baseHeaders,
				Reason:        ReasonStartup,
			})
		}(i)
	}
	wg.Wait()

	for i := range callers {
		if errs[i] != nil {
			t.Fatalf("caller %d error: %v", i, errs[i])
		}
		if results[i].SourceURL != "https://cdn.example.com/live/channel-news/manifest.mpd?sig=ephemeral" {
			t.Fatalf("unexpected source url: %q", results[i].SourceURL)
		}
		if results[i].UserAgent != "CustomGateway/3.0" {
			t.Fatalf("unexpected ua: %q", results[i].UserAgent)
		}
		if results[i].Headers["Authorization"] != "Bearer session-token" {
			t.Fatalf("missing auth header: %#v", results[i].Headers)
		}
		if _, exists := results[i].Headers["X-Remove-Me"]; exists {
			t.Fatalf("null header was not removed: %#v", results[i].Headers)
		}
		if v, exists := results[i].Headers["X-Empty-Allowed"]; !exists || v != "" {
			t.Fatalf("empty string header lost: %#v", results[i].Headers)
		}
		if results[i].Headers["Referer"] != "https://origin.example.com/" {
			t.Fatalf("inherited header lost: %#v", results[i].Headers)
		}
	}
	if got := sourceHits.Load(); got != 1 {
		t.Fatalf("source hits = %d, want 1", got)
	}

	cached, err := svc.ResolveSource(context.Background(), SourceQuery{
		Channel:       ch,
		BaseSourceURL: ch.SourceURL,
		BaseUserAgent: "Kiln/1.2.0",
		BaseHeaders:   baseHeaders,
	})
	if err != nil || !cached.FromCache || sourceHits.Load() != 1 {
		t.Fatalf("expected cache hit, got fromCache=%v hits=%d err=%v", cached.FromCache, sourceHits.Load(), err)
	}

	cooldownHit, err := svc.ResolveSource(context.Background(), SourceQuery{
		Channel:       ch,
		BaseSourceURL: ch.SourceURL,
		BaseUserAgent: "Kiln/1.2.0",
		BaseHeaders:   baseHeaders,
		Reason:        ReasonAuthRejected,
		ForceRefresh:  true,
	})
	if err != nil || !cooldownHit.FromCache || sourceHits.Load() != 1 {
		t.Fatalf("expected auth refresh cooldown hit, hits=%d err=%v", sourceHits.Load(), err)
	}

	advanceClock(3 * time.Second)
	refreshed, err := svc.ResolveSource(context.Background(), SourceQuery{
		Channel:       ch,
		BaseSourceURL: ch.SourceURL,
		BaseUserAgent: "Kiln/1.2.0",
		BaseHeaders:   baseHeaders,
		Reason:        ReasonAuthRejected,
		ForceRefresh:  true,
	})
	if err != nil || refreshed.FromCache || sourceHits.Load() != 2 {
		t.Fatalf("expected forced refresh after cooldown, fromCache=%v hits=%d err=%v", refreshed.FromCache, sourceHits.Load(), err)
	}

	wg.Add(callers)
	keyErrs := make([]error, callers)
	for i := range callers {
		go func(idx int) {
			defer wg.Done()
			res, kErr := svc.ResolveKeys(context.Background(), KeyQuery{
				Channel:   ch,
				SourceURL: refreshed.SourceURL,
				KIDs:      []string{"00112233-4455-6677-8899-AABBCCDDEEFF"},
				Protections: []mpd.ProtectionInfo{{
					SchemeIDURI: "urn:uuid:1077efec-c0b2-4d02-ace3-3c1e52e2fb4b",
					DefaultKID:  "00112233445566778899aabbccddeeff",
					PSSH:        "AAAANHBzc2g=",
				}},
				Context: refreshed.Context,
			})
			if kErr == nil && (len(res.Keys) != 1 || res.Keys[0].Key != "fedcba9876543210fedcba9876543210") {
				t.Errorf("unexpected keys: %+v", res.Keys)
			}
			keyErrs[idx] = kErr
		}(i)
	}
	wg.Wait()
	for i, kErr := range keyErrs {
		if kErr != nil {
			t.Fatalf("key caller %d error: %v", i, kErr)
		}
	}
	if got := keyHits.Load(); got != 1 {
		t.Fatalf("key hits = %d, want 1", got)
	}

	keyCached, err := svc.ResolveKeys(context.Background(), KeyQuery{
		Channel: ch,
		KIDs:    []string{"00112233445566778899aabbccddeeff"},
	})
	if err != nil || !keyCached.FromCache || keyHits.Load() != 1 {
		t.Fatalf("expected key cache hit, fromCache=%v hits=%d err=%v", keyCached.FromCache, keyHits.Load(), err)
	}
}

func TestResolverBlocksLoopbackWithoutAllowedHosts(t *testing.T) {
	t.Parallel()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`{"source_url":"https://cdn.example.com/live.mpd"}`))
	}))
	defer srv.Close()

	svc := New(Options{
		Profiles: []config.ResolverProfile{{
			ID:        "blocked",
			SourceURL: srv.URL,
		}},
	})
	defer svc.Close()

	_, err := svc.ResolveSource(context.Background(), SourceQuery{
		Channel:       config.Channel{ID: "ch1", Ingress: "dash", Resolver: "blocked"},
		BaseSourceURL: "https://origin.example.com/live.mpd",
	})
	if err == nil {
		t.Fatal("expected SSRF block for unallowed 127.0.0.1 resolver target")
	}
}

func TestHotReloadKeysFileOnMissingKID(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	keysPath := filepath.Join(dir, "kiln.keys")
	if err := os.WriteFile(keysPath, []byte("00112233445566778899aabbccddeeff:11111111111111111111111111111111\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	initial, err := config.LoadKeysFile(keysPath)
	if err != nil {
		t.Fatal(err)
	}

	now := time.Now()
	var mu sync.Mutex
	svc := New(Options{
		StaticKeys: initial,
		KeysFile:   keysPath,
		Now: func() time.Time {
			mu.Lock()
			defer mu.Unlock()
			return now
		},
	})
	defer svc.Close()

	updatedContent := "00112233445566778899aabbccddeeff:11111111111111111111111111111111\n" +
		"ffeeddccbbaa99887766554433221100:22222222222222222222222222222222\n"
	if err := os.WriteFile(keysPath, []byte(updatedContent), 0o600); err != nil {
		t.Fatal(err)
	}
	future := time.Now().Add(5 * time.Second)
	if err := os.Chtimes(keysPath, future, future); err != nil {
		t.Fatal(err)
	}
	mu.Lock()
	now = now.Add(2 * time.Second)
	mu.Unlock()

	res, err := svc.ResolveKeys(context.Background(), KeyQuery{
		Channel: config.Channel{ID: "ch1", Ingress: "dash"},
		KIDs:    []string{"ffeeddccbbaa99887766554433221100"},
	})
	if err != nil {
		t.Fatalf("ResolveKeys after keys_file update: %v", err)
	}
	if len(res.Keys) != 1 || res.Keys[0].Key != "22222222222222222222222222222222" {
		t.Fatalf("unexpected keys after hot reload: %+v", res.Keys)
	}
}

func BenchmarkResolveSourceCacheHit(b *testing.B) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`{"source_url":"https://cdn.example.com/live.mpd","ttl_sec":3600}`))
	}))
	defer srv.Close()

	svc := New(Options{
		Profiles: []config.ResolverProfile{{
			ID:        "fast",
			SourceURL: srv.URL,
		}},
		AllowedHosts: map[string]struct{}{"127.0.0.1": {}},
	})
	defer svc.Close()

	ch := config.Channel{ID: "channel-news", Ingress: "dash", Resolver: "fast"}
	q := SourceQuery{Channel: ch, BaseSourceURL: "https://origin.example.com/live.mpd", BaseUserAgent: "Kiln/1.2.0"}
	if _, err := svc.ResolveSource(context.Background(), q); err != nil {
		b.Fatal(err)
	}

	b.ResetTimer()
	b.RunParallel(func(pb *testing.PB) {
		for pb.Next() {
			if _, err := svc.ResolveSource(context.Background(), q); err != nil {
				b.Fatal(err)
			}
		}
	})
}

func BenchmarkResolveKeysCacheHit(b *testing.B) {
	svc := New(Options{
		StaticKeys: []config.KeyPair{{
			KID: "00112233445566778899aabbccddeeff",
			Key: "fedcba9876543210fedcba9876543210",
		}},
	})
	defer svc.Close()

	q := KeyQuery{
		Channel: config.Channel{ID: "channel-news", Ingress: "dash"},
		KIDs:    []string{"00112233445566778899aabbccddeeff"},
	}

	b.ResetTimer()
	b.RunParallel(func(pb *testing.PB) {
		for pb.Next() {
			if _, err := svc.ResolveKeys(context.Background(), q); err != nil {
				b.Fatal(err)
			}
		}
	})
}
