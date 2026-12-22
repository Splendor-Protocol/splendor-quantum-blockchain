package main

import (
	"bytes"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/splendor-protocol/splendor-quantum-blockchain/core/authpolicy"
	qcrypto "github.com/splendor-protocol/splendor-quantum-blockchain/core/crypto"
	"github.com/splendor-protocol/splendor-quantum-blockchain/core/forks"
	"github.com/splendor-protocol/splendor-quantum-blockchain/core/types"
)

func TestAuthPolicyStatus(t *testing.T) {
	const chainID = "auth-policy-test"
	genesis := strings.Repeat("01", 32)
	enrolled, unenrolled := qcrypto.Address{1}, qcrypto.Address{2}
	record := types.AuthPolicyRecord{
		Version: 1, PolicyID: types.AuthPolicyID, Epoch: 1,
		MLDSAKey: make([]byte, qcrypto.PublicKeySize),
		SLHKey:   bytes.Repeat([]byte{3}, qcrypto.SLHPublicKeySize),
	}
	var storagePrefix, enrolledValue string
	err := authpolicy.Store(func(contract qcrypto.Address, _ [32]byte, raw []byte) error {
		storagePrefix = "/contract/" + contract.String() + "/storage/"
		enrolledValue = hex.EncodeToString(raw)
		return nil
	}, enrolled, &record)
	if err != nil {
		t.Fatal(err)
	}
	enrolledPath := storagePrefix + hex.EncodeToString(enrolled[:])
	unenrolledPath := storagePrefix + hex.EncodeToString(unenrolled[:])

	for _, tc := range []struct {
		name, wantError string
		changeStatus    func(status *authPolicyNodeStatus, second bool)
		storageValue    map[string]string
	}{
		{name: "mixed enrollment"},
		{
			name: "wrong genesis", wantError: "chain identity mismatch",
			changeStatus: func(s *authPolicyNodeStatus, _ bool) { s.GenesisHash = strings.Repeat("02", 32) },
		},
		{
			name: "incomplete roster", wantError: "complete voting set",
			changeStatus: func(s *authPolicyNodeStatus, _ bool) { s.VotingSet = s.VotingSet[:1] },
		},
		{
			name: "roster changed", wantError: "changed during the check",
			changeStatus: func(s *authPolicyNodeStatus, second bool) {
				if second {
					s.VotingSet[1] = (qcrypto.Address{3}).String()
				}
			},
		},
		{
			name: "schedule changed", wantError: "changed during the check",
			changeStatus: func(s *authPolicyNodeStatus, second bool) {
				if second {
					s.Forks[forks.AuthPolicyAdmissionV1] = 40
				}
			},
		},
		{name: "missing storage field", wantError: "missing its value", storageValue: map[string]string{}},
		{name: "bad record", wantError: "decode enrollment", storageValue: map[string]string{"value": "abcd"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var mu sync.Mutex
			var requests []string
			var statusCalls uint64
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				mu.Lock()
				defer mu.Unlock()
				requests = append(requests, r.Method+" "+r.URL.Path)
				var result any
				switch r.URL.Path {
				case "/status":
					size := 2
					status := authPolicyNodeStatus{
						ChainID: chainID, GenesisHash: genesis, Height: 20 + statusCalls,
						VotingSet: []string{enrolled.String(), unenrolled.String()}, ValidatorSetSize: &size,
						Forks: forks.Schedule{forks.AuthPolicyEnrollV1: 10},
					}
					if tc.changeStatus != nil {
						tc.changeStatus(&status, statusCalls > 0)
					}
					statusCalls++
					result = status
				case enrolledPath:
					result = map[string]string{"value": enrolledValue}
					if tc.storageValue != nil {
						result = tc.storageValue
					}
				case unenrolledPath:
					result = map[string]string{"value": ""}
				default:
					http.NotFound(w, r)
					return
				}
				if err := json.NewEncoder(w).Encode(result); err != nil {
					t.Error(err)
				}
			}))
			var out bytes.Buffer
			reportErr := cmdAuthPolicyStatus([]string{
				"--node", server.URL, "--chain-id", chainID, "--genesis-hash", genesis,
			}, &out)
			server.Close()
			mu.Lock()
			defer mu.Unlock()
			if tc.wantError != "" {
				if reportErr == nil || !strings.Contains(reportErr.Error(), tc.wantError) || out.Len() != 0 {
					t.Fatalf("status error = %v, output = %q, want %q with no output", reportErr, &out, tc.wantError)
				}
				if tc.name == "wrong genesis" && !slices.Equal(requests, []string{"GET /status"}) {
					t.Fatalf("wrong chain contacted beyond status: %v", requests)
				}
				return
			}
			if reportErr != nil {
				t.Fatal(reportErr)
			}
			var report struct {
				Height     uint64                  `json:"height"`
				FromHeight uint64                  `json:"from_height"`
				Voters     []authPolicyVoterStatus `json:"voters"`
			}
			if err := json.Unmarshal(out.Bytes(), &report); err != nil {
				t.Fatal(err)
			}
			if report.FromHeight != 20 || report.Height != 21 || len(report.Voters) != 2 {
				t.Fatalf("unexpected report: %+v", report)
			}
			first, second := report.Voters[0], report.Voters[1]
			if !first.Enrolled || first.Address != enrolled.String() || first.PolicyID != record.PolicyID ||
				first.Epoch != record.Epoch || !bytes.Equal(first.SLHPubKey, record.SLHKey) ||
				second.Enrolled || second.Address != unenrolled.String() || len(second.SLHPubKey) != 0 {
				t.Fatalf("unexpected voter records: %+v", report.Voters)
			}
			wantRequests := []string{"GET /status", "GET " + enrolledPath, "GET " + unenrolledPath, "GET /status"}
			if !slices.Equal(requests, wantRequests) {
				t.Fatalf("requests = %v, want %v", requests, wantRequests)
			}
		})
	}
}
