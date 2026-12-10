package sqpl

import (
	"bytes"
	"crypto/x509"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	qcrypto "github.com/splendor-protocol/splendor-quantum-blockchain/core/crypto"
)

func relayRequest(h http.Handler, method, path, mediaType, ip string, wire []byte, chunked bool) *httptest.ResponseRecorder {
	r := httptest.NewRequest(method, path, bytes.NewReader(wire))
	r.Header.Set("Content-Type", mediaType)
	r.Header.Set("X-Forwarded-For", "192.0.2.5")
	r.RemoteAddr = ip + ":54321"
	if chunked {
		r.ContentLength = -1
	}
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	return w
}

func TestRelayLimitsAndGatewayFailures(t *testing.T) {
	serverCert, roots := testCertificate(t, "gateway.example", x509.ExtKeyUsageServerAuth)
	clientCert, clientRoots := testCertificate(t, testRelayName, x509.ExtKeyUsageClientAuth)
	for _, tc := range []struct {
		name, method, path, media string
		size                      int
		chunked                   bool
		upstream                  int
		want                      int
	}{
		{"non_post", "GET", RelayPath, RequestContentType, 10, false, 0, 405},
		{"other_path", "POST", "/elsewhere", RequestContentType, 10, false, 0, 404},
		{"outer_query", "POST", RelayPath + "?target=other", RequestContentType, 10, false, 0, 404},
		{"wrong_media_type", "POST", RelayPath, "application/json", 10, false, 0, 415},
		{"empty_envelope", "POST", RelayPath, RequestContentType, 0, false, 0, 400},
		{"advertised_size_limit", "POST", RelayPath, RequestContentType, 257, false, 0, 413},
		{"streamed_size_limit", "POST", RelayPath, RequestContentType, 257, true, 0, 413},
		{"gateway_redirect", "POST", RelayPath, RequestContentType, 10, false, 307, 502},
		{"gateway_over_quota", "POST", RelayPath, RequestContentType, 10, false, 429, 429},
		{"gateway_bad_request", "POST", RelayPath, RequestContentType, 10, false, 400, 400},
		{"gateway_response_too_large", "POST", RelayPath, RequestContentType, 10, false, 200, 502},
		{"gateway_timeout", "POST", RelayPath, RequestContentType, 10, false, 504, 504},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var calls atomic.Int32
			upstream := testTLSServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				calls.Add(1)
				if tc.upstream == http.StatusGatewayTimeout {
					_, _ = io.Copy(io.Discard, r.Body)
					<-r.Context().Done()
					return
				}
				w.Header().Set("Location", "/other")
				w.Header().Set("Content-Type", ResponseContentType)
				w.WriteHeader(tc.upstream)
				_, _ = io.WriteString(w, strings.Repeat("x", 257))
			}), serverCert, clientRoots)
			limits := DefaultLimits()
			limits.RequestBytes = 256
			limits.ResponseBytes = 256
			if tc.upstream == http.StatusGatewayTimeout {
				limits.Timeout = 150 * time.Millisecond
			}
			h, err := NewRelay(RelayConfig{GatewayURL: upstream.URL + GatewayPath, GatewayRoots: roots,
				Certificate: clientCert, MaxClientIPs: 1, Limits: limits})
			h = must(t, h, err)
			w := relayRequest(h, tc.method, tc.path, tc.media, testClientIP, bytes.Repeat([]byte{1}, tc.size), tc.chunked)
			if w.Code != tc.want || w.Body.Len() != 0 || w.Header().Get("Cache-Control") != "no-store" || w.Header().Get("Location") != "" {
				t.Fatalf("relay result = %d %v %q, want status %d and no upstream details", w.Code, w.Header(), w.Body, tc.want)
			}
			if tc.upstream == 0 && calls.Load() != 0 || tc.upstream != 0 && calls.Load() != 1 {
				t.Fatalf("upstream requests = %d", calls.Load())
			}
		})
	}
}

func TestRelayClientQuotaUsesSocketPeer(t *testing.T) {
	serverCert, roots := testCertificate(t, "gateway.example", x509.ExtKeyUsageServerAuth)
	clientCert, clientRoots := testCertificate(t, testRelayName, x509.ExtKeyUsageClientAuth)
	upstream := testTLSServer(t, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		writeEnvelope(w, []byte("opaque"))
	}), serverCert, clientRoots)
	limits := DefaultLimits()
	limits.Requests = 1
	h, err := NewRelay(RelayConfig{GatewayURL: upstream.URL + GatewayPath, GatewayRoots: roots,
		Certificate: clientCert, MaxClientIPs: 2, Limits: limits})
	h = must(t, h, err)
	for _, tc := range []struct {
		peer, claimed string
		status        int
	}{
		{testClientIP, "192.0.2.8", 200}, {testClientIP, "192.0.2.9", 429},
		{"203.0.113.43", "192.0.2.8", 200}, {"203.0.113.44", "192.0.2.10", 429},
	} {
		r := httptest.NewRequest(http.MethodPost, RelayPath, strings.NewReader("opaque"))
		r.Header.Set("Content-Type", RequestContentType)
		r.Header.Set("X-Forwarded-For", tc.claimed)
		r.RemoteAddr = tc.peer + ":54321"
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		if w.Code != tc.status {
			t.Fatalf("relay status = %d, want %d", w.Code, tc.status)
		}
	}
}

func TestRelayBrowserPreflight(t *testing.T) {
	const origin = "https://wallet.devnet.example"
	cert, _ := testCertificate(t, testRelayName, x509.ExtKeyUsageClientAuth)
	config := RelayConfig{GatewayURL: "https://gateway.devnet.example" + GatewayPath, Certificate: cert,
		MaxClientIPs: 1, Limits: DefaultLimits()}
	for _, invalid := range []string{"*", "https://*.example", origin + "/path", origin + "?", origin + "#", "null"} {
		config.AllowedOrigins = []string{invalid}
		if _, err := NewRelay(config); err == nil {
			t.Errorf("accepted invalid browser origin %q", invalid)
		}
	}
	for _, tc := range []struct {
		name, origin, path, method, headers string
		configure                           bool
		status                              int
	}{
		{"allowed", origin, RelayPath, "POST", "content-type", true, 204},
		{"disabled", origin, RelayPath, "POST", "content-type", false, 405},
		{"wrong_origin", "https://other.example", RelayPath, "POST", "content-type", true, 403},
		{"wrong_path", origin, GatewayPath, "POST", "content-type", true, 404},
		{"unsupported_method", origin, RelayPath, "GET", "content-type", true, 403},
		{"extra_headers", origin, RelayPath, "POST", "authorization, content-type", true, 403},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := config
			cfg.AllowedOrigins = nil
			if tc.configure {
				cfg.AllowedOrigins = []string{origin}
			}
			h, err := NewRelay(cfg)
			h = must(t, h, err)
			r := httptest.NewRequest(http.MethodOptions, tc.path, nil)
			r.Header.Set("Origin", tc.origin)
			r.Header.Set("Access-Control-Request-Method", tc.method)
			r.Header.Set("Access-Control-Request-Headers", tc.headers)
			w := httptest.NewRecorder()
			h.ServeHTTP(w, r)
			if w.Code != tc.status || w.Header().Get("Cache-Control") != "no-store" || w.Header().Get("Access-Control-Allow-Credentials") != "" {
				t.Fatalf("preflight status = %d, headers = %v", w.Code, w.Header())
			}
			if tc.status == http.StatusNoContent {
				if w.Header().Get("Access-Control-Allow-Origin") != origin || w.Header().Get("Access-Control-Allow-Methods") != "POST" ||
					w.Header().Get("Access-Control-Allow-Headers") != "Content-Type" {
					t.Fatalf("unexpected allowed preflight headers: %v", w.Header())
				}
			} else if w.Header().Get("Access-Control-Allow-Origin") != "" {
				t.Fatalf("denied preflight granted origin: %v", w.Header())
			}
		})
	}
}

func TestGatewayNodeErrors(t *testing.T) {
	key := testKey(t, 4, time.Now().Add(time.Hour))
	clientCert, _ := testCertificate(t, testRelayName, x509.ExtKeyUsageClientAuth)
	for _, tc := range []struct {
		name, body     string
		upstream, want int
	}{
		{"node_redirect_is_not_followed", `{"redirect":true}`, 307, 307},
		{"node_rate_limit", `{"error":"limit"}`, 429, 429},
		{"node_error", `{"error":"busy"}`, 503, 503},
		{"node_timeout", "", 504, 504},
		{"node_response_too_large", strings.Repeat("x", 257), 200, 502},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var calls atomic.Int32
			node := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				calls.Add(1)
				if tc.upstream == http.StatusGatewayTimeout {
					<-r.Context().Done()
					return
				}
				w.Header().Set("Location", "/other")
				w.Header().Set("Retry-After", "52")
				w.Header().Set("Set-Cookie", "private=unused")
				w.WriteHeader(tc.upstream)
				_, _ = io.WriteString(w, tc.body)
			}))
			t.Cleanup(node.Close)
			limits := DefaultLimits()
			limits.ResponseBytes = 256
			if tc.upstream == http.StatusGatewayTimeout {
				limits.Timeout = 150 * time.Millisecond
			}
			h, err := NewGateway(GatewayConfig{RPCOrigin: node.URL, TargetAuthority: testAuthority, RelayName: testRelayName,
				Limits: limits, Keys: []GatewayKey{key}})
			h = must(t, h, err)
			wire, sealer := sealRequest(t, key, http.MethodGet, "https://"+testAuthority+"/nonce/"+(qcrypto.Address{1}).String(), nil, nil)
			w := gatewayRequest(h, clientCert.Leaf, wire)
			if w.Code != http.StatusOK {
				t.Fatalf("outer status = %d", w.Code)
			}
			status, b, header := privateResponse(t, sealer, w.Body.Bytes())
			if status != tc.want || header.Get("Location") != "" || header.Get("Set-Cookie") != "" || calls.Load() != 1 {
				t.Fatalf("inner result = %d %q %v after %d node calls", status, b, header, calls.Load())
			}
			if status == http.StatusTooManyRequests || status == http.StatusServiceUnavailable {
				if header.Get("Retry-After") != "52" {
					t.Fatal("missing node retry hint")
				}
			}
			if tc.want == tc.upstream && tc.body != "" && string(b) != tc.body {
				t.Fatalf("private body = %q, want %q", b, tc.body)
			}
		})
	}
}

func TestGatewayConcurrencyQuotaAndRequestSize(t *testing.T) {
	key := testKey(t, 4, time.Now().Add(time.Hour))
	clientCert, _ := testCertificate(t, testRelayName, x509.ExtKeyUsageClientAuth)
	arrived := make(chan struct{}, 1)
	node := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		arrived <- struct{}{}
		<-r.Context().Done()
	}))
	t.Cleanup(node.Close)
	limits := DefaultLimits()
	limits.Concurrency, limits.Requests, limits.RequestBytes = 1, 3, 2048 // includes the X-Wing encapsulation
	limits.Timeout = 750 * time.Millisecond
	h, err := NewGateway(GatewayConfig{RPCOrigin: node.URL, TargetAuthority: testAuthority, RelayName: testRelayName,
		Limits: limits, Keys: []GatewayKey{key}})
	h = must(t, h, err)
	oversize := gatewayRequest(h, clientCert.Leaf, make([]byte, limits.RequestBytes+1))
	if oversize.Code != http.StatusRequestEntityTooLarge {
		t.Fatalf("oversize envelope status = %d", oversize.Code)
	}
	wire, _ := sealRequest(t, key, http.MethodGet, "https://"+testAuthority+"/nonce/"+(qcrypto.Address{1}).String(), nil, nil)
	first := make(chan *httptest.ResponseRecorder, 1)
	go func() { first <- gatewayRequest(h, clientCert.Leaf, wire) }()
	select {
	case <-arrived:
	case early := <-first:
		t.Fatalf("node call exited before it arrived, status = %d", early.Code)
	case <-time.After(2 * time.Second):
		t.Fatal("node call did not arrive")
	}
	for _, want := range []int{http.StatusServiceUnavailable, http.StatusTooManyRequests} {
		w := gatewayRequest(h, clientCert.Leaf, wire)
		if w.Code != want || w.Header().Get("Retry-After") != "1" {
			t.Fatalf("bound rejection = %d %v, want %d", w.Code, w.Header(), want)
		}
	}
	<-first
}

func TestSubmissionReplaySurvivesRestartAndFailsClosedAtCapacity(t *testing.T) {
	var nodeCalls atomic.Int32
	node := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		nodeCalls.Add(1)
		w.WriteHeader(http.StatusAccepted)
	}))
	t.Cleanup(node.Close)
	key := testKey(t, 1, time.Now().Add(time.Hour))
	clientCert, _ := testCertificate(t, testRelayName, x509.ExtKeyUsageClientAuth)
	dbPath := filepath.Join(t.TempDir(), "replay")
	open := func(t *testing.T) (http.Handler, *ReplayStore) {
		t.Helper()
		replay, err := OpenReplayStore(dbPath, 1)
		replay = must(t, replay, err)
		t.Cleanup(func() { _ = replay.Close() })
		h, err := NewGateway(GatewayConfig{RPCOrigin: node.URL, TargetAuthority: testAuthority, RelayName: testRelayName,
			Limits: DefaultLimits(), Keys: []GatewayKey{key}, Replay: replay})
		return must(t, h, err), replay
	}
	wire, sealer := sealRequest(t, key, http.MethodPost, "https://"+testAuthority+"/tx/submit", []byte("{}"), nil)
	h, replay := open(t)
	call := func(t *testing.T, h http.Handler, request []byte, want int) {
		t.Helper()
		w := gatewayRequest(h, clientCert.Leaf, request)
		if w.Code != http.StatusOK {
			t.Fatalf("outer result = %d", w.Code)
		}
		status, _, _ := privateResponse(t, sealer, w.Body.Bytes())
		if status != want {
			t.Fatalf("inner status = %d, want %d", status, want)
		}
	}
	// Simulate a lost response after the gateway has forwarded the submission.
	// The caller never opens this response and only has the original ciphertext.
	if rec := gatewayRequest(h, clientCert.Leaf, wire); rec.Code != http.StatusOK || nodeCalls.Load() != 1 {
		t.Fatal("first submission did not reach the node")
	}
	if err := replay.Close(); err != nil {
		t.Fatal(err)
	}
	h, _ = open(t)
	call(t, h, wire, http.StatusConflict)
	wire, sealer = sealRequest(t, key, http.MethodPost, "https://"+testAuthority+"/tx/submit", []byte("{}"), nil)
	call(t, h, wire, http.StatusServiceUnavailable)
	if got := nodeCalls.Load(); got != 1 {
		t.Fatalf("node received %d submissions, want 1", got)
	}
}
