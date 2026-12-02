package rpc

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/gorilla/mux"
	"github.com/rs/zerolog"
	"github.com/rs/zerolog/log"

	qcrypto "github.com/splendor-protocol/splendor-quantum-blockchain/core/crypto"
	"github.com/splendor-protocol/splendor-quantum-blockchain/core/state"
	"github.com/splendor-protocol/splendor-quantum-blockchain/core/types"
)

type rpcPrivacyEvent struct {
	Method  string `json:"method"`
	Route   string `json:"route"`
	Status  int    `json:"status"`
	Kind    string `json:"kind"`
	Message string `json:"message"`
}

type rpcLogBuffer struct {
	mu     sync.Mutex
	buffer bytes.Buffer
}

func (b *rpcLogBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buffer.Write(p)
}

func (b *rpcLogBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buffer.String()
}

func captureRPCLogs(t *testing.T) *rpcLogBuffer {
	t.Helper()
	var output rpcLogBuffer
	previousLogger := log.Logger
	log.Logger = zerolog.New(&output)
	t.Cleanup(func() { log.Logger = previousLogger })
	return &output
}

func assertRPCPrivacyLogs(t *testing.T, output *rpcLogBuffer, want []rpcPrivacyEvent, sensitive ...string) {
	t.Helper()
	logged := output.String()
	for _, secret := range sensitive {
		if secret != "" && strings.Contains(logged, secret) {
			t.Fatalf("request data %q leaked in logs: %s", secret, logged)
		}
	}
	var got []rpcPrivacyEvent
	decoder := json.NewDecoder(strings.NewReader(logged))
	for {
		var entry rpcPrivacyEvent
		if err := decoder.Decode(&entry); errors.Is(err, io.EOF) {
			break
		} else if err != nil {
			t.Fatal(err)
		}
		got = append(got, entry)
	}
	if !slices.Equal(got, want) {
		t.Fatalf("log fields = %+v, want %+v", got, want)
	}
}

func TestRPCLogsUseRouteTemplates(t *testing.T) {
	sdb, err := state.NewStateDB(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := sdb.Close(); err != nil {
			t.Errorf("close state DB: %v", err)
		}
	})
	address := qcrypto.Address{0x17, 0xfb}
	account := types.NewAccount(address)
	account.Balance.SetInt64(1)
	sdb.SetAccount(account)
	if _, err := sdb.Commit(); err != nil {
		t.Fatal(err)
	}

	core := New(Config{}, sdb, nil, nil, nil, nil)
	txIndex, err := state.NewTxIndexStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := txIndex.Close(); err != nil {
			t.Errorf("close transaction index: %v", err)
		}
	})
	outer := mux.NewRouter()
	guard := NewExecGuard(0.001, 1, 1, 0, true)
	RegisterStateRoutes(outer, sdb, nil, guard)
	RegisterExplorerRoutes(outer, txIndex, sdb, nil, nil, NewWriteAuth("write-token"), guard, nil)
	outer.PathPrefix("/").Handler(core)

	const remoteIP = "203.0.113.23"
	const forwardedIP = "198.51.100.51"
	const secondIP = "198.51.100.52"
	const thirdIP = "198.51.100.53"
	const query = "synthetic-private-query"
	const customMethod = "SYNTHETIC-PRIVATE-METHOD"
	request := func(t *testing.T, method, path, proxyIP string, want int) {
		t.Helper()
		req := httptest.NewRequest(method, path+"?value="+query, nil)
		req.RemoteAddr = remoteIP + ":41230"
		req.Header.Set("X-Forwarded-For", proxyIP)
		rec := httptest.NewRecorder()
		outer.ServeHTTP(rec, req)
		if rec.Code != want {
			t.Fatalf("%s %s returned %d, want %d: %s", method, path, rec.Code, want, rec.Body)
		}
	}

	balancePath := "/balance/" + address.String()
	proofPath := "/state/proof/" + address.String()
	sensitive := []string{address.String(), remoteIP, forwardedIP, secondIP, thirdIP, query, customMethod}
	for _, tc := range []struct {
		name, method, path string
		status             int
		wantMethod, route  string
	}{
		{"successful_balance_read", http.MethodGet, balancePath, http.StatusOK, http.MethodGet, "/balance/{address}"},
		{"unknown_route", http.MethodGet, "/unknown/" + address.String(), http.StatusNotFound, http.MethodGet, "unmatched"},
		{"method_not_allowed", http.MethodPost, balancePath, http.StatusMethodNotAllowed, http.MethodPost, "unmatched"},
		{"custom_method", customMethod, balancePath, http.StatusMethodNotAllowed, "other", "unmatched"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			output := captureRPCLogs(t)
			request(t, tc.method, tc.path, forwardedIP, tc.status)
			assertRPCPrivacyLogs(t, output, []rpcPrivacyEvent{{
				Method: tc.wantMethod, Route: tc.route, Message: "RPC request",
			}}, sensitive...)
		})
	}

	t.Run("rate_limit_with_trusted_proxy", func(t *testing.T) {
		output := captureRPCLogs(t)
		request(t, http.MethodGet, proofPath, forwardedIP, http.StatusOK)
		request(t, http.MethodGet, proofPath, forwardedIP, http.StatusTooManyRequests)
		request(t, http.MethodGet, proofPath, secondIP, http.StatusOK)
		assertRPCPrivacyLogs(t, output, []rpcPrivacyEvent{{
			Route: "/state/proof/{address}", Status: http.StatusTooManyRequests, Message: "RPC execution rejected",
		}}, sensitive...)
	})

	t.Run("concurrency_limit", func(t *testing.T) {
		output := captureRPCLogs(t)
		guard.slots <- struct{}{}
		defer func() { <-guard.slots }()
		request(t, http.MethodGet, proofPath, thirdIP, http.StatusServiceUnavailable)
		assertRPCPrivacyLogs(t, output, []rpcPrivacyEvent{{
			Route: "/state/proof/{address}", Status: http.StatusServiceUnavailable, Message: "RPC execution rejected",
		}}, sensitive...)
	})

	t.Run("explorer_write_auth_rejection", func(t *testing.T) {
		output := captureRPCLogs(t)
		request(t, http.MethodPost, "/peers/announce", forwardedIP, http.StatusUnauthorized)
		assertRPCPrivacyLogs(t, output, []rpcPrivacyEvent{{
			Route: "/peers/announce", Message: "rejected unauthenticated write-plane request",
		}}, sensitive...)
	})

	t.Run("explorer_receipt_error", func(t *testing.T) {
		receiptHash := strings.Repeat("ab", 32)
		output := captureRPCLogs(t)
		request(t, http.MethodGet, "/tx/"+receiptHash+"/receipt", forwardedIP, http.StatusNotFound)
		assertRPCPrivacyLogs(t, output, nil, append(sensitive, receiptHash)...)
	})
}

func TestRPCLogRouteWithoutTemplate(t *testing.T) {
	t.Run("no_route_context", func(t *testing.T) {
		req := httptest.NewRequest(http.MethodGet, "/private-path", nil)
		if got := rpcLogRoute(req); got != "unmatched" {
			t.Fatalf("route label = %q, want unmatched", got)
		}
	})
	t.Run("matched_route_without_path_template", func(t *testing.T) {
		router := mux.NewRouter()
		router.MatcherFunc(func(*http.Request, *mux.RouteMatch) bool { return true }).
			HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if got := rpcLogRoute(r); got != "unmatched" {
					t.Errorf("route label = %q, want unmatched", got)
				}
				w.WriteHeader(http.StatusNoContent)
			})
		rec := httptest.NewRecorder()
		router.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/private-path", nil))
		if rec.Code != http.StatusNoContent {
			t.Fatalf("matched without a path returned %d, want 204", rec.Code)
		}
	})
}

func TestRPCLogMethod(t *testing.T) {
	for _, method := range []string{
		http.MethodGet, http.MethodHead, http.MethodPost, http.MethodPut,
		http.MethodPatch, http.MethodDelete, http.MethodConnect, http.MethodOptions, http.MethodTrace,
	} {
		t.Run(method, func(t *testing.T) {
			if got := rpcLogMethod(method); got != method {
				t.Fatalf("method label = %q, want %q", got, method)
			}
		})
	}
	for _, method := range []string{"", "SYNTHETIC-PRIVATE-METHOD"} {
		if got := rpcLogMethod(method); got != "other" {
			t.Errorf("method label for %q = %q, want other", method, got)
		}
	}
}

func TestRPCSubmitLogsOmitTransactionDetails(t *testing.T) {
	server, stateDB := relayServer(t, nil)
	tx := fundedTransfer(t, stateDB, 0)
	body, err := json.Marshal(tx)
	if err != nil {
		t.Fatal(err)
	}
	const peerIP = "203.0.113.150"
	const forwardedIP = "198.51.100.150"
	const query = "synthetic-private-submit-query"
	req := httptest.NewRequest(http.MethodPost, "/tx/submit?value="+query, bytes.NewReader(body))
	req.RemoteAddr = peerIP + ":41230"
	req.Header.Set("X-Forwarded-For", forwardedIP)
	rec := httptest.NewRecorder()
	output := captureRPCLogs(t)
	server.ServeHTTP(rec, req)
	if rec.Code != http.StatusAccepted {
		t.Fatalf("submit returned %d: %s", rec.Code, rec.Body)
	}
	assertRPCPrivacyLogs(t, output, []rpcPrivacyEvent{
		{Method: http.MethodPost, Route: "/tx/submit", Message: "RPC request"},
		{Message: "tx added to mempool"},
	}, tx.From.String(), tx.To.String(), peerIP, forwardedIP, query, `"nonce"`, `"fee"`)
}

func TestRPCListenerErrorsOmitRequestDetails(t *testing.T) {
	server := New(Config{}, nil, nil, nil, nil, nil)
	const peerIP = "203.0.113.151"
	const path = "/tx/synthetic-private-receipt"
	const query = "synthetic-private-listener-query"
	for _, tc := range []struct {
		name, diagnostic, event string
	}{
		{"handshake", "http: TLS handshake error from ", "RPC TLS handshake failed"},
		{"panic", "http: panic serving ", "RPC handler panicked"},
		{"http2_panic", "http2: panic serving ", "RPC handler panicked"},
		{"other", "http: listener error: ", "RPC listener reported an error"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			output := captureRPCLogs(t)
			server.httpServer.ErrorLog.Printf("%s%s: %s?value=%s", tc.diagnostic, peerIP, path, query)
			assertRPCPrivacyLogs(t, output, []rpcPrivacyEvent{{Message: tc.event}}, peerIP, path, query)
		})
	}
}

func TestExecGuardLogsWhenProxyIsUntrusted(t *testing.T) {
	guard := NewExecGuard(0.001, 1, 0, 0, false)
	router := mux.NewRouter()
	router.Handle("/state/proof/{address}", guard.Wrap(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusNoContent)
	})).Methods(http.MethodGet)
	output := captureRPCLogs(t)

	address := (qcrypto.Address{0x36}).String()
	const remote = "203.0.113.36:41230"
	const query = "synthetic-untrusted-query"
	for _, tc := range []struct {
		forwarded string
		status    int
	}{
		{"198.51.100.71", http.StatusNoContent},
		{"198.51.100.72", http.StatusTooManyRequests},
	} {
		req := httptest.NewRequest(http.MethodGet, "/state/proof/"+address+"?value="+query, nil)
		req.RemoteAddr = remote
		req.Header.Set("X-Forwarded-For", tc.forwarded)
		rec := httptest.NewRecorder()
		router.ServeHTTP(rec, req)
		if rec.Code != tc.status {
			t.Fatalf("request with forwarded IP %s returned %d, want %d", tc.forwarded, rec.Code, tc.status)
		}
	}
	assertRPCPrivacyLogs(t, output, []rpcPrivacyEvent{{
		Route: "/state/proof/{address}", Status: http.StatusTooManyRequests, Message: "RPC execution rejected",
	}}, address, "203.0.113.36", "198.51.100.71", "198.51.100.72", query)
}

func TestWriteAuthLogScenarios(t *testing.T) {
	const configuredToken = "synthetic-configured-write-token"
	const wrongToken = "synthetic-incorrect-write-token"
	const remoteIP = "203.0.113.81"
	const query = "synthetic-write-query"
	address := (qcrypto.Address{0x81}).String()
	for _, tc := range []struct {
		name, configured, supplied string
		status                     int
	}{
		{"missing_token", configuredToken, "", http.StatusUnauthorized},
		{"incorrect_token", configuredToken, wrongToken, http.StatusUnauthorized},
		{"write_plane_disabled", "", wrongToken, http.StatusServiceUnavailable},
		{"valid_token", configuredToken, configuredToken, http.StatusNoContent},
	} {
		t.Run(tc.name, func(t *testing.T) {
			output := captureRPCLogs(t)
			router := mux.NewRouter()
			router.Handle("/write/{address}", NewWriteAuth(tc.configured).Middleware(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.WriteHeader(http.StatusNoContent)
			}))).Methods(http.MethodPost)
			req := httptest.NewRequest(http.MethodPost, "/write/"+address+"?value="+query, nil)
			req.RemoteAddr = remoteIP + ":41230"
			req.Header.Set("X-Node-Auth", tc.supplied)
			rec := httptest.NewRecorder()
			router.ServeHTTP(rec, req)
			if rec.Code != tc.status {
				t.Fatalf("write auth returned %d, want %d", rec.Code, tc.status)
			}
			var want []rpcPrivacyEvent
			if tc.status == http.StatusUnauthorized {
				want = []rpcPrivacyEvent{{Route: "/write/{address}", Message: "rejected unauthenticated write-plane request"}}
			}
			assertRPCPrivacyLogs(t, output, want, address, remoteIP, query, configuredToken, wrongToken)
		})
	}
}
