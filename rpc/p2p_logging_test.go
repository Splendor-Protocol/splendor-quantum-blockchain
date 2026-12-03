package rpc

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/gorilla/mux"
	"github.com/splendor-protocol/splendor-quantum-blockchain/network"
)

func TestSealedP2PRejectionLogsOmitClientData(t *testing.T) {
	const remoteIP = "203.0.113.42"
	const forwardedIP = "198.51.100.42"
	const query = "synthetic-private-p2p-query"
	const invalidToken = "synthetic-invalid-p2p-token"
	identity := sealedIdentity(t)
	for _, tc := range []struct {
		name           string
		wrongRecipient bool
		request        network.SealedRequest
		status         int
		want           rpcPrivacyEvent
	}{
		{
			name: "envelope_open_failure", wrongRecipient: true,
			request: network.SealedRequest{Kind: network.KindBlock},
			status:  http.StatusBadRequest,
			want:    rpcPrivacyEvent{Message: "p2p: envelope failed to open"},
		},
		{
			name:    "invalid_write_token",
			request: network.SealedRequest{Kind: network.KindBlock, Token: invalidToken},
			status:  http.StatusUnauthorized,
			want:    rpcPrivacyEvent{Kind: network.KindBlock, Message: "p2p: sealed request carried an invalid write-plane token"},
		},
		{
			name:    "reply_seal_failure",
			request: network.SealedRequest{Kind: network.KindGetLatest, ReplyKEM: []byte{1}},
			status:  http.StatusBadRequest,
			want:    rpcPrivacyEvent{Message: "p2p: could not seal read reply"},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			recipient := identity
			if tc.wrongRecipient {
				recipient = sealedIdentity(t)
			}
			doc, err := recipient.Document()
			if err != nil {
				t.Fatal(err)
			}
			plain, err := json.Marshal(tc.request)
			if err != nil {
				t.Fatal(err)
			}
			sealed, err := network.SealToKEM(doc.KEMPubKey, plain)
			if err != nil {
				t.Fatal(err)
			}
			wire, err := network.MarshalEnvelope(sealed)
			if err != nil {
				t.Fatal(err)
			}

			router := mux.NewRouter()
			RegisterP2PRoutes(router, P2PConfig{
				Identity: identity, Token: "synthetic-configured-p2p-token", TrustProxy: true,
				ServeLatestBlock: func() ([]byte, error) { return []byte(`{}`), nil },
			})
			output := captureRPCLogs(t)
			req := httptest.NewRequest(http.MethodPost, network.PathSealed+"?value="+query, bytes.NewReader(wire))
			req.RemoteAddr = remoteIP + ":41230"
			req.Header.Set("X-Forwarded-For", forwardedIP)
			rec := httptest.NewRecorder()
			router.ServeHTTP(rec, req)
			if rec.Code != tc.status {
				t.Fatalf("sealed request returned %d, want %d: %s", rec.Code, tc.status, rec.Body)
			}
			assertRPCPrivacyLogs(t, output, []rpcPrivacyEvent{tc.want}, remoteIP, forwardedIP, query, invalidToken)
		})
	}
}
