package rpc

import (
	"bytes"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/gorilla/mux"

	qcrypto "github.com/splendor-protocol/splendor-quantum-blockchain/core/crypto"
	"github.com/splendor-protocol/splendor-quantum-blockchain/network"
)

func sealedIdentity(t *testing.T) *network.NodeIdentity {
	t.Helper()
	pub, priv, err := qcrypto.GenerateKeypair()
	if err != nil {
		t.Fatal(err)
	}
	id, err := network.NewNodeIdentity(pub, priv)
	if err != nil {
		t.Fatal(err)
	}
	return id
}

// One source must not occupy every decrypt slot. A second request from the
// same IP is shed; a different IP still reaches the decrypt path.
func TestSealedPerSourceCapShedsSameIP(t *testing.T) {
	identity := sealedIdentity(t)
	entered := make(chan struct{}, 1)
	release := make(chan struct{})
	router := mux.NewRouter()
	RegisterP2PRoutes(router, P2PConfig{
		Identity:     identity,
		Token:        "write-secret",
		MaxInFlight:  8,
		MaxPerSource: 1,
		HandleBlock: func([]byte) error {
			entered <- struct{}{}
			<-release
			return nil
		},
	})
	output := captureRPCLogs(t)
	const sourceIP = "203.0.113.98"
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		r.RemoteAddr = sourceIP + ":41230"
		router.ServeHTTP(w, r)
	}))
	defer srv.Close()
	releaseHandler := sync.OnceFunc(func() { close(release) })
	defer releaseHandler()

	cache := network.NewIdentityCache()
	pub, _ := identity.SigningKeys()
	if err := cache.Pin(srv.URL, pub.Bytes()); err != nil {
		t.Fatal(err)
	}
	first := make(chan error, 1)
	go func() {
		first <- cache.SendSealed(srv.URL, "write-secret", network.KindBlock, []byte(`{}`))
	}()
	select {
	case <-entered:
	case <-time.After(5 * time.Second):
		t.Fatal("first sealed request never reached handler")
	}

	err := cache.SendSealed(srv.URL, "write-secret", network.KindBlock, []byte(`{}`))
	if err == nil {
		t.Fatal("second request from the same source was accepted")
	}
	if !strings.Contains(err.Error(), "503") {
		t.Fatalf("expected 503 shed, got %v", err)
	}

	// A different RemoteAddr must not be blamed on the per-source cap.
	const otherIP = "203.0.113.99"
	other := httptest.NewRequest(http.MethodPost, network.PathSealed, bytes.NewReader([]byte("nope")))
	other.RemoteAddr = otherIP + ":9"
	other.ContentLength = 4
	rec := httptest.NewRecorder()
	router.ServeHTTP(rec, other)
	if rec.Code == http.StatusServiceUnavailable && strings.Contains(rec.Body.String(), "this source") {
		t.Fatalf("other source was shed on per-source cap: %s", rec.Body.String())
	}

	releaseHandler()
	if err := <-first; err != nil {
		t.Fatalf("held request failed: %v", err)
	}
	assertRPCPrivacyLogs(t, output, []rpcPrivacyEvent{{Message: "p2p: sealed request shed, per-source cap"}}, sourceIP, otherIP)
}

func TestSealedOversizeContentLengthRejectedBeforeSlot(t *testing.T) {
	identity := sealedIdentity(t)
	router := mux.NewRouter()
	var handled int
	RegisterP2PRoutes(router, P2PConfig{
		Identity: identity,
		Token:    "t",
		HandleBlock: func([]byte) error {
			handled++
			return nil
		},
	})
	req := httptest.NewRequest(http.MethodPost, network.PathSealed, bytes.NewReader(nil))
	req.ContentLength = maxSealedBody + 1
	rec := httptest.NewRecorder()
	router.ServeHTTP(rec, req)
	if rec.Code != http.StatusRequestEntityTooLarge {
		t.Fatalf("status %d, want 413", rec.Code)
	}
	if handled != 0 {
		t.Fatal("oversize body reached the handler")
	}
}

// The per-source key must honour X-Forwarded-For only behind a trusted proxy,
// matching the tx/x402 rate limiter. Without TrustProxy the header is ignored,
// so a spoofed value cannot mint a fresh source budget per request.
func TestSealedClientKeyHonorsTrustProxy(t *testing.T) {
	req := httptest.NewRequest(http.MethodPost, network.PathSealed, nil)
	req.RemoteAddr = "192.0.2.10:1234"
	req.Header.Set("X-Forwarded-For", "198.51.100.7, 10.0.0.1")

	if got := sealedClientKey(req, false); got != "192.0.2.10" {
		t.Fatalf("trustProxy=false keyed on %q, want the socket address 192.0.2.10", got)
	}
	if got := sealedClientKey(req, true); got != "198.51.100.7" {
		t.Fatalf("trustProxy=true keyed on %q, want the forwarded client 198.51.100.7", got)
	}
}
