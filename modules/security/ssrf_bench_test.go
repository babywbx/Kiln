package security

import (
	"context"
	"net/netip"
	"sync"
	"testing"
	"time"
)

func TestPinPublicProbeURLCacheStillEnforcesCallerAllowlist(t *testing.T) {
	const testHost = "private-cache-check.example"
	defaultDNSPinCache.store(testHost, dnsPinEntry{
		addrs:     []netip.Addr{netip.MustParseAddr("10.20.30.40")},
		expiresAt: time.Now().Add(time.Minute),
	})
	t.Cleanup(func() {
		defaultDNSPinCache.mu.Lock()
		delete(defaultDNSPinCache.entries, testHost)
		defaultDNSPinCache.mu.Unlock()
	})

	if _, err := PinPublicProbeURL(context.Background(), "https://"+testHost+"/live.m3u8", nil); err == nil {
		t.Fatal("expected cached private IP to be rejected when host is not in caller allowlist")
	}

	allowed := map[string]struct{}{testHost: {}}
	pinned, err := PinPublicProbeURL(context.Background(), "https://"+testHost+":8443/live.m3u8", allowed)
	if err != nil {
		t.Fatalf("expected allowlisted host to succeed from cache: %v", err)
	}
	if pinned.Host != "10.20.30.40:8443" {
		t.Fatalf("unexpected pinned host: %s", pinned.Host)
	}
}

func BenchmarkPinPublicProbeURLCacheHit(b *testing.B) {
	const benchHost = "cdn-bench.example.com"
	defaultDNSPinCache.store(benchHost, dnsPinEntry{
		addrs:     []netip.Addr{netip.MustParseAddr("93.184.216.34")},
		expiresAt: time.Now().Add(time.Hour),
	})
	b.Cleanup(func() {
		defaultDNSPinCache.mu.Lock()
		delete(defaultDNSPinCache.entries, benchHost)
		defaultDNSPinCache.mu.Unlock()
	})

	ctx := context.Background()
	rawURL := "https://" + benchHost + "/live/stream/seg-10001.m4s"
	b.ReportAllocs()
	b.ResetTimer()
	b.RunParallel(func(pb *testing.PB) {
		for pb.Next() {
			u, err := PinPublicProbeURL(ctx, rawURL, nil)
			if err != nil || u.Host != "93.184.216.34" {
				b.Fatalf("unexpected result: %v, %v", u, err)
			}
		}
	})
}

func TestPinPublicProbeURLConcurrentSafety(t *testing.T) {
	const host = "concurrent-pin.example.com"
	defaultDNSPinCache.store(host, dnsPinEntry{
		addrs:     []netip.Addr{netip.MustParseAddr("93.184.216.34")},
		expiresAt: time.Now().Add(time.Minute),
	})
	t.Cleanup(func() {
		defaultDNSPinCache.mu.Lock()
		delete(defaultDNSPinCache.entries, host)
		defaultDNSPinCache.mu.Unlock()
	})

	var wg sync.WaitGroup
	for range 64 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for range 100 {
				if _, err := PinPublicProbeURL(context.Background(), "https://"+host+"/index.m3u8", nil); err != nil {
					t.Errorf("pin failed: %v", err)
					return
				}
			}
		}()
	}
	wg.Wait()
}
