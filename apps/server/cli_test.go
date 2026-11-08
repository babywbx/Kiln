package main

import (
	"context"
	"crypto/tls"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"
)

func TestRunRequiresExplicitConfig(t *testing.T) {
	t.Chdir(t.TempDir())

	if code := run(nil); code != 2 {
		t.Fatalf("run without -config returned %d, want 2", code)
	}
}

func TestRunAllowsVersionWithoutConfig(t *testing.T) {
	t.Parallel()
	if code := run([]string{"-version"}); code != 0 {
		t.Fatalf("run -version returned %d, want 0", code)
	}
}

func TestRunAllowsHelpWithoutConfig(t *testing.T) {
	t.Parallel()
	if code := run([]string{"-h"}); code != 0 {
		t.Fatalf("run -h returned %d, want 0", code)
	}
}

func TestRunAllowsHealthcheckWithoutConfig(t *testing.T) {
	t.Parallel()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusNoContent)
	}))
	t.Cleanup(server.Close)

	if code := run([]string{"-healthcheck", server.URL}); code != 0 {
		t.Fatalf("run -healthcheck returned %d, want 0", code)
	}
}

func TestLocalHealthcheck(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name   string
		tls    bool
		status int
		wantOK bool
	}{
		{"plain", false, 200, true},
		{"self-signed", true, 204, true},
		{"unavailable", false, 503, false},
		{"TLS failure status", true, 500, false},
		{"redirect", true, 302, false},
		{"plain redirect", false, 301, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			var requests atomic.Int32
			s := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				requests.Add(1)
				if r.URL.Path != "/healthz" || r.Method != http.MethodGet || (r.TLS != nil) != tc.tls {
					t.Errorf("unexpected probe: %s %s, TLS=%v", r.Method, r.URL.Path, r.TLS != nil)
				}
				w.Header().Set("Location", "/elsewhere")
				w.WriteHeader(tc.status)
			}))
			if tc.tls {
				s.StartTLS()
			} else {
				s.Start()
			}
			defer s.Close()
			ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
			defer cancel()
			err := probeLocalHealth(ctx, s.Listener.Addr().(*net.TCPAddr).Port)
			if (err == nil) != tc.wantOK || requests.Load() != 1 {
				t.Fatalf("err=%v, requests=%d, want success=%v and one request", err, requests.Load(), tc.wantOK)
			}
			if tc.tls && tc.wantOK && run([]string{"-healthcheck", s.URL + "/healthz"}) == 0 {
				t.Fatal("explicit HTTPS URL accepted a self-signed certificate")
			}
		})
	}
}

func TestLocalHealthcheckRespectsDeadline(t *testing.T) {
	t.Parallel()
	s := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		<-r.Context().Done()
	}))
	defer s.Close()
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Millisecond)
	defer cancel()
	err := probeLocalHealth(ctx, s.Listener.Addr().(*net.TCPAddr).Port)
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("probe error = %v, want deadline exceeded", err)
	}
}

func TestLocalHealthcheckDoesNotDowngradeOnTLSFailure(t *testing.T) {
	t.Parallel()
	var connections atomic.Int32
	s := httptest.NewUnstartedServer(http.NotFoundHandler())
	s.Config.ConnState = func(_ net.Conn, state http.ConnState) {
		if state == http.StateNew {
			connections.Add(1)
		}
	}
	s.TLS = &tls.Config{ClientAuth: tls.RequireAnyClientCert}
	s.StartTLS()
	defer s.Close()
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
	defer cancel()
	err := probeLocalHealth(ctx, s.Listener.Addr().(*net.TCPAddr).Port)
	if err == nil || connections.Load() != 1 {
		t.Fatalf("expected one failed TLS handshake, got err=%v, connections=%d", err, connections.Load())
	}
}
