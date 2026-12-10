package sqpl

import (
	"bytes"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/hex"
	"encoding/json"
	"io"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gorilla/mux"
	"github.com/openpcc/bhttp"
	"github.com/openpcc/twoway"
	qcrypto "github.com/splendor-protocol/splendor-quantum-blockchain/core/crypto"
	"github.com/splendor-protocol/splendor-quantum-blockchain/core/mempool"
	"github.com/splendor-protocol/splendor-quantum-blockchain/core/state"
	"github.com/splendor-protocol/splendor-quantum-blockchain/core/types"
	"github.com/splendor-protocol/splendor-quantum-blockchain/rpc"
)

const (
	testAuthority = "rpc.devnet.example"
	testRelayName = "relay.devnet.example"
	testClientIP  = "203.0.113.42"
)

func must[T any](t *testing.T, value T, err error) T {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
	return value
}

func testKey(t *testing.T, id uint8, expiry time.Time) GatewayKey {
	t.Helper()
	key, _, err := GenerateKey(id, expiry)
	if err != nil {
		t.Fatal(err)
	}
	return key
}

func testCertificate(t *testing.T, name string, usage x509.ExtKeyUsage) (tls.Certificate, *x509.CertPool) {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	key = must(t, key, err)
	cert := &x509.Certificate{SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: name},
		DNSNames: []string{name}, IPAddresses: []net.IP{net.IPv4(127, 0, 0, 1), net.IPv6loopback},
		NotBefore: time.Now().Add(-time.Minute), NotAfter: time.Now().Add(time.Hour),
		KeyUsage: x509.KeyUsageDigitalSignature, ExtKeyUsage: []x509.ExtKeyUsage{usage}}
	wire, err := x509.CreateCertificate(rand.Reader, cert, cert, key.Public(), key)
	wire = must(t, wire, err)
	leaf, err := x509.ParseCertificate(wire)
	leaf = must(t, leaf, err)
	roots := x509.NewCertPool()
	roots.AddCert(leaf)
	return tls.Certificate{Certificate: [][]byte{wire}, PrivateKey: key, Leaf: leaf}, roots
}

func testTLSServer(t *testing.T, h http.Handler, cert tls.Certificate, clientRoots *x509.CertPool) *httptest.Server {
	t.Helper()
	s := httptest.NewUnstartedServer(h)
	s.EnableHTTP2 = true
	s.TLS = &tls.Config{MinVersion: tls.VersionTLS13, Certificates: []tls.Certificate{cert}}
	if clientRoots != nil {
		s.TLS.ClientAuth = tls.RequireAndVerifyClientCert
		s.TLS.ClientCAs = clientRoots
	}
	s.StartTLS()
	t.Cleanup(s.Close)
	return s
}

func sealRequest(t *testing.T, key GatewayKey, method, target string, content []byte, headers http.Header) ([]byte, *twoway.RequestSealer) {
	t.Helper()
	k, err := gatewayKEM(key.KEM)
	if err != nil {
		t.Fatal(err)
	}
	private, err := k.Scheme().UnmarshalBinaryPrivateKey(fromHex(t, key.PrivateKey))
	private = must(t, private, err)
	sender, err := twoway.NewRequestSender(gatewaySuite(k), key.ID, private.Public(), nil)
	sender = must(t, sender, err)
	req, err := http.NewRequestWithContext(t.Context(), method, target, bytes.NewReader(content))
	req = must(t, req, err)
	if headers != nil {
		req.Header = headers.Clone()
	}
	msg, err := bhttp.NewKnownLengthRequestEncoder().EncodeRequest(req)
	msg = must(t, msg, err)
	sealer, err := sender.NewRequestSealer(msg, []byte(requestLabel))
	sealer = must(t, sealer, err)
	wire, err := io.ReadAll(sealer)
	return must(t, wire, err), sealer
}

func privateResponse(t *testing.T, sealer *twoway.RequestSealer, wire []byte) (int, []byte, http.Header) {
	t.Helper()
	opener, err := sealer.NewResponseOpener(bytes.NewReader(wire), []byte(responseLabel))
	opener = must(t, opener, err)
	resp, err := new(bhttp.ResponseDecoder).DecodeResponse(t.Context(), opener)
	resp = must(t, resp, err)
	defer func() { _ = resp.Body.Close() }()
	body, err := io.ReadAll(resp.Body)
	if resp.Header.Get("Cache-Control") != "no-store" {
		t.Fatal("private RPC response must be marked no-store")
	}
	return resp.StatusCode, must(t, body, err), resp.Header
}

func postEnvelope(t *testing.T, client *http.Client, dest string, wire []byte, headers http.Header) (int, []byte, http.Header) {
	t.Helper()
	req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, dest, bytes.NewReader(wire))
	req = must(t, req, err)
	if headers != nil {
		req.Header = headers.Clone()
	}
	req.Header.Set("Content-Type", RequestContentType)
	resp, err := client.Do(req)
	resp = must(t, resp, err)
	defer func() { _ = resp.Body.Close() }()
	body, err := io.ReadAll(resp.Body)
	if resp.Header.Get("Cache-Control") != "no-store" {
		t.Fatal("outer response must be marked no-store")
	}
	return resp.StatusCode, must(t, body, err), resp.Header
}

func assertStripped(t *testing.T, entries http.Header) {
	t.Helper()
	for _, key := range []string{"Forwarded", "X-Forwarded-For", "X-Real-IP", "Cookie", "Authorization", "Proxy-Authorization", "Traceparent", "X-Request-ID", "Baggage", "User-Agent", "Referer", "Origin"} {
		if len(entries.Values(key)) != 0 {
			t.Errorf("upstream received client header %s", key)
		}
	}
}

func TestRelayGatewayNodeRoundTrip(t *testing.T) {
	key := testKey(t, 12, time.Now().Add(time.Hour))
	stateDB, err := state.NewStateDB(t.TempDir())
	stateDB = must(t, stateDB, err)
	t.Cleanup(func() { _ = stateDB.Close() })
	txIndex, err := state.NewTxIndexStore(t.TempDir())
	txIndex = must(t, txIndex, err)
	t.Cleanup(func() { _ = txIndex.Close() })
	pool := mempool.New(100, stateDB)
	public, private, err := qcrypto.GenerateKeypair()
	if err != nil {
		t.Fatal(err)
	}
	from := qcrypto.DeriveAddress(public)
	account := types.NewAccount(from)
	account.Balance.SetUint64(1_000_000_000_000_000_000)
	stateDB.SetAccount(account)
	if _, err := stateDB.Commit(); err != nil {
		t.Fatal(err)
	}
	tx := types.NewTransfer(from, qcrypto.Address{0x42}, big.NewInt(9_007_199_254_740_993), big.NewInt(int64(mempool.MinFee)), 0, time.Now().Unix())
	if err := tx.Sign(private, true); err != nil {
		t.Fatal(err)
	}
	signed, err := json.MarshalIndent(tx, "", "  ")
	signed = must(t, signed, err)
	wantHash, err := tx.FullHash()
	wantHash = must(t, wantHash, err)
	baseRPC := rpc.New(rpc.Config{}, stateDB, nil, pool, nil, nil)
	router := mux.NewRouter()
	rpc.RegisterExplorerRoutes(router, txIndex, stateDB, nil, nil, nil, nil, nil)
	router.PathPrefix("/").Handler(baseRPC)
	type upstreamCall struct {
		path   string
		header http.Header
		body   []byte
	}
	calls := make(chan upstreamCall, 10)
	node := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, err := io.ReadAll(r.Body)
		if err != nil {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		calls <- upstreamCall{r.URL.RequestURI(), r.Header.Clone(), b}
		r.Body = io.NopCloser(bytes.NewReader(b))
		router.ServeHTTP(w, r)
	}))
	t.Cleanup(node.Close)
	replay, err := OpenReplayStore(filepath.Join(t.TempDir(), "replay"), 8)
	replay = must(t, replay, err)
	t.Cleanup(func() { _ = replay.Close() })
	gatewayHandler, err := NewGateway(GatewayConfig{RPCOrigin: node.URL, TargetAuthority: testAuthority, RelayName: testRelayName,
		Limits: DefaultLimits(), Keys: []GatewayKey{key}, Replay: replay})
	gatewayHandler = must(t, gatewayHandler, err)
	serverCert, serverRoots := testCertificate(t, "gateway.devnet.example", x509.ExtKeyUsageServerAuth)
	clientCert, clientRoots := testCertificate(t, testRelayName, x509.ExtKeyUsageClientAuth)
	type gatewayCall struct {
		path   string
		peer   string
		header http.Header
		wire   []byte
	}
	gatewayCalls := make(chan gatewayCall, 10)
	gatewayHTTP := testTLSServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, err := io.ReadAll(r.Body)
		if err != nil {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		gatewayCalls <- gatewayCall{r.URL.RequestURI(), r.RemoteAddr, r.Header.Clone(), b}
		r.Body = io.NopCloser(bytes.NewReader(b))
		gatewayHandler.ServeHTTP(w, r)
	}), serverCert, clientRoots)
	const browserOrigin = "https://wallet.devnet.example"
	relayHandler, err := NewRelay(RelayConfig{GatewayURL: gatewayHTTP.URL + GatewayPath, GatewayRoots: serverRoots,
		Certificate: clientCert, MaxClientIPs: 16, Limits: DefaultLimits(), AllowedOrigins: []string{browserOrigin}})
	relayHandler = must(t, relayHandler, err)
	relayHTTP := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		r.RemoteAddr = testClientIP + ":51300"
		relayHandler.ServeHTTP(w, r)
	}))
	t.Cleanup(relayHTTP.Close)
	identityHeaders := http.Header{
		"Forwarded": {"for=" + testClientIP}, "X-Forwarded-For": {testClientIP}, "X-Real-Ip": {testClientIP},
		"Cookie": {"session=synthetic"}, "Authorization": {"Bearer synthetic"}, "Proxy-Authorization": {"Basic synthetic"},
		"Traceparent": {"synthetic-trace"}, "X-Request-Id": {"synthetic-request"}, "Baggage": {"synthetic-baggage"},
		"User-Agent": {"synthetic-agent"}, "Referer": {"https://client.example"}, "Origin": {browserOrigin},
	}
	throughRelay := func(t *testing.T, wire []byte, sealer *twoway.RequestSealer) (int, []byte) {
		t.Helper()
		status, cipher, headers := postEnvelope(t, relayHTTP.Client(), relayHTTP.URL+RelayPath, wire, identityHeaders)
		if status != http.StatusOK || headers.Get("Content-Type") != ResponseContentType || headers.Get("Access-Control-Allow-Origin") != browserOrigin {
			t.Fatalf("outer response = %d %v", status, headers)
		}
		select {
		case got := <-gatewayCalls:
			assertStripped(t, got.header)
			if got.path != GatewayPath || strings.Contains(got.peer, testClientIP) || !bytes.Equal(got.wire, wire) || bytes.Contains(got.wire, []byte(from.String())) {
				t.Fatal("relay forwarded client data or changed the envelope")
			}
		default:
			t.Fatal("request missed the fixed gateway")
		}
		status, body, _ := privateResponse(t, sealer, cipher)
		return status, body
	}
	assertNode := func(t *testing.T, path string, want []byte) {
		t.Helper()
		select {
		case got := <-calls:
			assertStripped(t, got.header)
			if got.path != path || !bytes.Equal(got.body, want) {
				t.Fatal("gateway changed the RPC route or signed body")
			}
		default:
			t.Fatal("request missed the fixed node")
		}
	}
	compareRead := func(t *testing.T, path, innerPath string) []byte {
		t.Helper()
		wire, sealer := sealRequest(t, key, http.MethodGet, "https://"+testAuthority+innerPath, nil, identityHeaders)
		status, body := throughRelay(t, wire, sealer)
		direct := httptest.NewRecorder()
		router.ServeHTTP(direct, httptest.NewRequest(http.MethodGet, path, nil))
		if status != http.StatusOK || status != direct.Code || !bytes.Equal(body, direct.Body.Bytes()) {
			t.Fatalf("private response = %d %s, direct = %d %s", status, body, direct.Code, direct.Body)
		}
		assertNode(t, path, nil)
		return body
	}
	t.Run("balance", func(t *testing.T) {
		compareRead(t, "/balance/"+from.String(), "/balance/"+url.QueryEscape(from.String()))
	})
	t.Run("nonce", func(t *testing.T) {
		compareRead(t, "/nonce/"+from.String(), "/nonce/"+from.String())
	})
	t.Run("malformed_submission_preserves_node_error", func(t *testing.T) {
		bad := []byte(`{"amount":`)
		wire, sealer := sealRequest(t, key, http.MethodPost, "https://"+testAuthority+"/tx/submit", bad, identityHeaders)
		status, body := throughRelay(t, wire, sealer)
		direct := httptest.NewRecorder()
		router.ServeHTTP(direct, httptest.NewRequest(http.MethodPost, "/tx/submit", bytes.NewReader(bad)))
		if status != http.StatusBadRequest || status != direct.Code || !bytes.Equal(body, direct.Body.Bytes()) {
			t.Fatalf("private response = %d %s, direct = %d %s", status, body, direct.Code, direct.Body)
		}
		assertNode(t, "/tx/submit", bad)
	})
	t.Run("submit_duplicate_and_canonical_receipt", func(t *testing.T) {
		wire, sealer := sealRequest(t, key, http.MethodPost, "https://"+testAuthority+"/tx/submit", signed, identityHeaders)
		status, body := throughRelay(t, wire, sealer)
		var accepted struct{ Hash string }
		if err := json.Unmarshal(body, &accepted); err != nil {
			t.Fatal(err)
		}
		if status != http.StatusAccepted || accepted.Hash != hex.EncodeToString(wantHash[:]) {
			t.Fatalf("unexpected submit result = %d %s", status, body)
		}
		assertNode(t, "/tx/submit", signed)
		// A client that did not receive the first response cannot safely replay it.
		status, _ = throughRelay(t, wire, sealer)
		if status != http.StatusConflict || len(calls) != 0 {
			t.Fatal("replayed submission reached the node")
		}
		receipt, err := types.NewReceipt(tx, 0, 1, [32]byte{0x12})
		if err := txIndex.StoreReceipt(must(t, receipt, err)); err != nil {
			t.Fatal(err)
		}
		path := "/tx/" + accepted.Hash + "/receipt"
		compareRead(t, path, path)
		path += "?amounts=string"
		body = compareRead(t, path, path)
		var precise struct{ Amount, Fee string }
		if err := json.Unmarshal(body, &precise); err != nil {
			t.Fatal(err)
		}
		if precise.Amount != tx.Amount.String() || precise.Fee != tx.Fee.String() {
			t.Fatalf("receipt amount and fee = %+v", precise)
		}
	})
}

func TestGatewayRejectsInvalidRequests(t *testing.T) {
	key := testKey(t, 1, time.Now().Add(time.Hour))
	oldKey := testKey(t, 2, time.Now().Add(time.Hour))
	oldKey.ExpiresAt = time.Now().Add(-time.Hour)
	unknownKey := testKey(t, 3, time.Now().Add(time.Hour))
	var calls atomic.Int32
	node := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		calls.Add(1)
		w.WriteHeader(http.StatusOK)
	}))
	t.Cleanup(node.Close)
	h, err := NewGateway(GatewayConfig{RPCOrigin: node.URL, TargetAuthority: testAuthority, RelayName: testRelayName,
		Limits: DefaultLimits(), Keys: []GatewayKey{key, oldKey}})
	h = must(t, h, err)
	clientCert, _ := testCertificate(t, testRelayName, x509.ExtKeyUsageClientAuth)
	addr := (qcrypto.Address{0x20}).String()
	receipt := "https://" + testAuthority + "/tx/" + strings.Repeat("a", 64) + "/receipt"
	for _, tc := range []struct {
		name, method, target string
		body                 []byte
		status               int
	}{
		{"query", "GET", "https://" + testAuthority + "/balance/" + addr + "?trace=synthetic", nil, 403},
		{"amounts_query_on_balance", "GET", "https://" + testAuthority + "/balance/" + addr + "?amounts=string", nil, 403},
		{"amounts_query_on_submit", "POST", "https://" + testAuthority + "/tx/submit?amounts=string", []byte("{}"), 403},
		{"unapproved_receipt_amounts", "GET", receipt + "?amounts=number", nil, 403},
		{"extra_receipt_query", "GET", receipt + "?amounts=string&trace=synthetic", nil, 403},
		{"duplicate_receipt_query", "GET", receipt + "?amounts=string&amounts=string", nil, 403},
		{"empty_receipt_query", "GET", receipt + "?", nil, 403},
		{"other_authority", "GET", "https://other.example/balance/" + addr, nil, 403},
		{"other_scheme", "GET", "http://" + testAuthority + "/balance/" + addr, nil, 403},
		{"unsupported_route", "GET", "https://" + testAuthority + "/peers", nil, 403},
		{"unsupported_method", "POST", "https://" + testAuthority + "/nonce/" + addr, nil, 403},
		{"malformed_address", "GET", "https://" + testAuthority + "/nonce/SQ:xyz", nil, 403},
		{"malformed_hash", "GET", "https://" + testAuthority + "/tx/abcd/receipt", nil, 403},
		{"encoded_slash", "GET", "https://" + testAuthority + "/balance%2F" + addr, nil, 403},
		{"read_has_body", "GET", "https://" + testAuthority + "/balance/" + addr, []byte("data"), 400},
		{"submit_disabled", "POST", "https://" + testAuthority + "/tx/submit", []byte("{}"), 503},
	} {
		t.Run(tc.name, func(t *testing.T) {
			wire, sealer := sealRequest(t, key, tc.method, tc.target, tc.body, nil)
			rec := gatewayRequest(h, clientCert.Leaf, wire)
			if rec.Code != http.StatusOK {
				t.Fatalf("outer status = %d", rec.Code)
			}
			status, _, _ := privateResponse(t, sealer, rec.Body.Bytes())
			if status != tc.status {
				t.Fatalf("inner status = %d, want %d", status, tc.status)
			}
		})
	}
	wire, _ := sealRequest(t, key, http.MethodGet, "https://"+testAuthority+"/nonce/"+addr, nil, nil)
	t.Run("unauthenticated_relay", func(t *testing.T) {
		if code := gatewayRequest(h, nil, wire).Code; code != http.StatusForbidden {
			t.Fatalf("outer status = %d", code)
		}
	})
	t.Run("wrong_relay_san", func(t *testing.T) {
		other, _ := testCertificate(t, "other.example", x509.ExtKeyUsageClientAuth)
		if code := gatewayRequest(h, other.Leaf, wire).Code; code != http.StatusForbidden {
			t.Fatalf("outer status = %d", code)
		}
	})
	t.Run("replaced_and_unknown_keys", func(t *testing.T) {
		for _, key := range []GatewayKey{oldKey, unknownKey} {
			wire, _ := sealRequest(t, key, http.MethodGet, "https://"+testAuthority+"/nonce/"+addr, nil, nil)
			if code := gatewayRequest(h, clientCert.Leaf, wire).Code; code != http.StatusBadRequest {
				t.Fatalf("outer status = %d for key %d", code, key.ID)
			}
		}
	})
	t.Run("wrong_suite_or_tampered_envelope", func(t *testing.T) {
		wrongSuite := bytes.Clone(wire)
		wrongSuite[6] = 3 // AES-128-GCM is 1. The pilot rejects ChaCha20-Poly1305.
		tampered := bytes.Clone(wire)
		tampered[len(tampered)-1] ^= 1
		for _, bad := range [][]byte{wrongSuite, tampered, wire[:6]} {
			if code := gatewayRequest(h, clientCert.Leaf, bad).Code; code != http.StatusBadRequest {
				t.Fatalf("outer status = %d", code)
			}
		}
	})
	if calls.Load() != 0 {
		t.Fatal("invalid requests reached the node")
	}
	t.Run("replacement_key_still_works", func(t *testing.T) {
		rec := gatewayRequest(h, clientCert.Leaf, wire)
		if rec.Code != http.StatusOK || calls.Load() != 1 {
			t.Fatalf("replacement key returned %d with %d node calls", rec.Code, calls.Load())
		}
	})
}

func gatewayRequest(h http.Handler, cert *x509.Certificate, wire []byte) *httptest.ResponseRecorder {
	req := httptest.NewRequest(http.MethodPost, GatewayPath, bytes.NewReader(wire))
	req.Header.Set("Content-Type", RequestContentType)
	if cert != nil {
		req.TLS = &tls.ConnectionState{VerifiedChains: [][]*x509.Certificate{{cert}}}
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	return rec
}
