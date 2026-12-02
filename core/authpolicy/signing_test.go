package authpolicy

import (
	"encoding/hex"
	"encoding/json"
	"os"
	"strconv"
	"testing"

	qcrypto "github.com/splendor-protocol/splendor-quantum-blockchain/core/crypto"
)

// These values are shared with the developer vectors in docs/modules/auth_policy.md.
func TestAuthPolicySigningVectors(t *testing.T) {
	data, err := os.ReadFile("testdata/vectors.json")
	if err != nil {
		t.Fatal(err)
	}
	var f struct {
		ChainID     string `json:"chain_id"`
		GenesisHash string `json:"genesis_hash"`
		Caller      string `json:"caller"`
		Target      string `json:"target"`
		Nonce       string `json:"nonce"`
		Epoch       string `json:"epoch"`
		Expiry      string `json:"expiry_height"`
		Vectors     map[string]struct {
			Size   int    `json:"bytes"`
			Digest string `json:"digest"`
		} `json:"vectors"`
	}
	if err := json.Unmarshal(data, &f); err != nil {
		t.Fatal(err)
	}
	parseNumber := func(s string) uint64 {
		t.Helper()
		n, err := strconv.ParseUint(s, 10, 64)
		if err != nil {
			t.Fatal(err)
		}
		return n
	}
	nonce, epoch, expiry := parseNumber(f.Nonce), parseNumber(f.Epoch), parseNumber(f.Expiry)
	var genesis [32]byte
	if n, err := hex.Decode(genesis[:], []byte(f.GenesisHash)); err != nil || n != len(genesis) {
		t.Fatalf("invalid fixture genesis hash: %v", err)
	}
	caller, err := qcrypto.AddressFromString(f.Caller)
	if err != nil {
		t.Fatal(err)
	}
	target, err := qcrypto.AddressFromString(f.Target)
	if err != nil {
		t.Fatal(err)
	}
	slh := make([]byte, qcrypto.SLHPublicKeySize)
	primary := make([]byte, qcrypto.PublicKeySize)
	for i := range slh {
		slh[i] = byte(i + 96)
	}
	for i := range primary {
		primary[i] = byte(i)
	}
	for _, action := range []string{"enroll", "approve", "revoke"} {
		t.Run(action, func(t *testing.T) {
			want := f.Vectors[action]
			var preimage []byte
			var err error
			if action == "enroll" {
				preimage, err = EnrollmentBytes(f.ChainID, genesis, caller, nonce, primary, slh)
			} else {
				preimage, err = AdmissionBytes(f.ChainID, genesis, caller, epoch, nonce, action, target, expiry)
			}
			if err != nil {
				t.Fatal(err)
			}
			if len(preimage) != want.Size {
				t.Fatalf("preimage has %d bytes, want %d", len(preimage), want.Size)
			}
			digest := qcrypto.Hash32(preimage)
			if got := hex.EncodeToString(digest[:]); got != want.Digest {
				t.Fatalf("digest %s, want %s", got, want.Digest)
			}
		})
	}
}
