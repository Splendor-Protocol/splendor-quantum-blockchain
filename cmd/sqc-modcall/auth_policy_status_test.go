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
		flags           []string
		wantReport      bool
	}{
		{name: "mixed enrollment"},
		{
			name:  "required operator and agreed schedule",
			flags: []string{"--require-enrolled", enrolled.String(), "--require-quorum", "--expect-admission-height", "40"},
			changeStatus: func(s *authPolicyNodeStatus, _ bool) {
				s.Forks[forks.AuthPolicyAdmissionV1] = 40
			},
		},
		{
			name: "required operator has not enrolled", wantError: "has no enrolled policy", wantReport: true,
			flags: []string{"--require-enrolled", enrolled.String(), "--require-enrolled", unenrolled.String()},
		},
		{
			name: "required operator is not a voter", wantError: "outside the current voting set", wantReport: true,
			flags: []string{"--require-enrolled", (qcrypto.Address{3}).String()},
		},
		{
			name: "expected schedule is missing", wantError: "is unscheduled", wantReport: true,
			flags: []string{"--expect-admission-height", "40"},
		},
		{
			name: "expected schedule disagrees", wantError: "scheduled at 41, expected 40", wantReport: true,
			flags: []string{"--expect-admission-height", "40"},
			changeStatus: func(s *authPolicyNodeStatus, _ bool) {
				s.Forks[forks.AuthPolicyAdmissionV1] = 41
			},
		},
		{
			name: "missing head quorum", wantError: "does not establish quorum", wantReport: true,
			flags: []string{"--require-quorum"},
			changeStatus: func(s *authPolicyNodeStatus, _ bool) {
				s.HeadQCVotes = 1
			},
		},
		{
			name: "certificate absent", wantError: "does not establish quorum", wantReport: true,
			flags: []string{"--require-quorum"},
			changeStatus: func(s *authPolicyNodeStatus, _ bool) {
				s.HeadQCValid = false
			},
		},
		{
			name: "zero expected height", wantError: "expected a positive block height",
			flags: []string{"--expect-admission-height", "0"},
		},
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
						Forks:       forks.Schedule{forks.AuthPolicyEnrollV1: 10},
						HeadQCValid: true, HeadQCVotes: 2, HeadQuorum: 2,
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
			reportErr := cmdAuthPolicyStatus(append([]string{
				"--node", server.URL, "--chain-id", chainID, "--genesis-hash", genesis,
			}, tc.flags...), &out)
			server.Close()
			mu.Lock()
			defer mu.Unlock()
			if tc.wantError != "" {
				if reportErr == nil || !strings.Contains(reportErr.Error(), tc.wantError) {
					t.Fatalf("status error = %v, want %q", reportErr, tc.wantError)
				}
				if tc.wantReport && !json.Valid(out.Bytes()) || !tc.wantReport && out.Len() != 0 {
					t.Fatalf("unexpected output %q for wantReport=%t", &out, tc.wantReport)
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
