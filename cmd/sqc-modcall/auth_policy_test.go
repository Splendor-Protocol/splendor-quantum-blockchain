package main

import (
	"bytes"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/splendor-protocol/splendor-quantum-blockchain/core/authpolicy"
	qcrypto "github.com/splendor-protocol/splendor-quantum-blockchain/core/crypto"
	"github.com/splendor-protocol/splendor-quantum-blockchain/core/types"
	"github.com/splendor-protocol/splendor-quantum-blockchain/vm"
)

func TestSignAuthPolicy(t *testing.T) {
	dir := t.TempDir()
	passPath, walletPath, keyPath := filepath.Join(dir, "pass"), filepath.Join(dir, "wallet"), filepath.Join(dir, "slh")
	pass := []byte("test signer password")
	if err := os.WriteFile(passPath, pass, 0o600); err != nil {
		t.Fatal(err)
	}
	pub, priv := qcrypto.KeypairFromSeed([qcrypto.SeedSize]byte{1})
	if err := qcrypto.SaveWallet(walletPath, pub, priv, pass); err != nil {
		t.Fatal(err)
	}
	var keyOut bytes.Buffer
	if err := cmdAuthPolicyKeygen([]string{"--slh-key-file", keyPath}, &keyOut); err != nil {
		t.Fatal(err)
	}
	if err := cmdAuthPolicyKeygen([]string{"--slh-key-file", keyPath}, &keyOut); err == nil {
		t.Fatal("overwrote the SLH key file")
	}
	var exported bytes.Buffer
	if err := cmdAuthPolicyPubkey([]string{"--slh-key-file", keyPath}, &exported); err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(exported.Bytes(), keyOut.Bytes()) {
		t.Fatal("existing key exported a different public key")
	}
	publicBytes, err := base64.StdEncoding.DecodeString(strings.TrimSpace(keyOut.String()))
	if err != nil {
		t.Fatal(err)
	}
	slhPub, err := qcrypto.SLHPublicKeyFromBytes(publicBytes)
	if err != nil {
		t.Fatal(err)
	}
	expectedSLH := base64.StdEncoding.EncodeToString(publicBytes)
	otherPublicBytes := bytes.Clone(publicBytes)
	otherPublicBytes[0] ^= 1
	otherSLH := base64.StdEncoding.EncodeToString(otherPublicBytes)

	chainID := "auth-policy-cli-test"
	genesis := [32]byte{0xa1}
	caller := qcrypto.DeriveAddress(pub)
	target := qcrypto.Address{0xb2}
	for _, action := range []string{"enroll", "approve", "revoke"} {
		t.Run(action, func(t *testing.T) {
			intent := []string{
				"--chain-id", chainID, "--genesis-hash", hex.EncodeToString(genesis[:]),
				"--action", action, "--expected-caller", caller.String(),
			}
			if action == "enroll" {
				intent = append(intent, "--nonce", "0")
			} else {
				intent = append(intent, "--nonce", "1", "--target", target.String(), "--epoch", "1", "--expiry-height", "042")
			}

			secondaryArgs := append([]string{
				"--slh-key-file", keyPath, "--primary-public-key", base64.StdEncoding.EncodeToString(pub.Bytes()),
			}, intent...)
			var proof bytes.Buffer
			if err := cmdSignAuthPolicySecondary(secondaryArgs, &proof); err != nil {
				t.Fatal(err)
			}
			proofPath := filepath.Join(t.TempDir(), "public-proof.json")
			if err := os.WriteFile(proofPath, proof.Bytes(), 0o600); err != nil {
				t.Fatal(err)
			}
			primaryArgs := append([]string{
				"--wallet", walletPath, "--pass-file", passPath, "--timestamp", "1700000000", "--fee", "1234",
			}, intent...)
			if action == "enroll" {
				for _, signing := range []struct {
					name string
					run  func([]string, io.Writer) error
					args []string
				}{
					{"secondary signer", cmdSignAuthPolicySecondary, secondaryArgs},
					{"primary signer", cmdSignAuthPolicy, append(slices.Clone(primaryArgs), "--slh-key-file", keyPath)},
				} {
					t.Run(signing.name+" checks caller", func(t *testing.T) {
						args := append(slices.Clone(signing.args), "--expected-caller", target.String())
						var rejected bytes.Buffer
						err := signing.run(args, &rejected)
						if err == nil || !strings.Contains(err.Error(), "expected caller") || rejected.Len() != 0 {
							t.Fatalf("expected caller mismatch without a signature, got %v and %d bytes", err, rejected.Len())
						}
					})
				}
			}
			var direct, out bytes.Buffer
			if err := cmdSignAuthPolicy(append(primaryArgs, "--slh-key-file", keyPath), &direct); err != nil {
				t.Fatal(err)
			}
			detachedArgs := append(append([]string{}, primaryArgs...), "--slh-proof-file", proofPath)
			for _, tc := range []struct {
				name, expectedKey, wantError string
			}{
				{"missing pin", "", "requires --expected-slh-public-key"},
				{"wrong pin", otherSLH, "does not match --expected-slh-public-key"},
			} {
				t.Run(tc.name, func(t *testing.T) {
					args := append([]string{}, detachedArgs...)
					if tc.expectedKey != "" {
						args = append(args, "--expected-slh-public-key", tc.expectedKey)
					}
					var rejected bytes.Buffer
					err := cmdSignAuthPolicy(args, &rejected)
					if err == nil || !strings.Contains(err.Error(), tc.wantError) || rejected.Len() != 0 {
						t.Fatalf("unexpected result: error=%v, signed output bytes=%d", err, rejected.Len())
					}
				})
			}
			detachedArgs = append(detachedArgs, "--expected-slh-public-key", expectedSLH)
			if err := cmdSignAuthPolicy(detachedArgs, &out); err != nil {
				t.Fatal(err)
			}
			if err := cmdSignAuthPolicy(append(detachedArgs, "--nonce", "2"), &bytes.Buffer{}); err == nil {
				t.Fatal("accepted a secondary proof for another nonce")
			}
			var tx types.Transaction
			if err := json.Unmarshal(out.Bytes(), &tx); err != nil {
				t.Fatal(err)
			}
			if tx.From != caller || tx.To != vm.ModuleRouterAddress || tx.ChainID != chainID || tx.Type != types.TxCall ||
				tx.Amount.Sign() != 0 || tx.Fee.Int64() != 1234 || tx.Timestamp != 1700000000 {
				t.Fatalf("wrong signed transaction fields: from=%s to=%s chain=%s type=%v", tx.From, tx.To, tx.ChainID, tx.Type)
			}
			if err := tx.VerifySignature(pub.Bytes()); err != nil {
				t.Fatal(err)
			}
			var env struct {
				Module string          `json:"module"`
				Action string          `json:"action"`
				Params json.RawMessage `json:"params"`
			}
			if err := json.Unmarshal(tx.Data, &env); err != nil {
				t.Fatal(err)
			}
			if env.Action != action {
				t.Fatalf("action = %q, want %q", env.Action, action)
			}
			if action == "enroll" {
				if env.Module != "auth_policy" || tx.Nonce != 0 || !bytes.Equal(tx.PublicKey, pub.Bytes()) {
					t.Fatal("enrollment must include the first-use key")
				}
				params, err := authpolicy.ParseEnrollment(env.Params)
				if err != nil {
					t.Fatal(err)
				}
				digest, err := authpolicy.EnrollmentDigest(chainID, genesis, caller, tx.Nonce, pub.Bytes(), params.SLHPubKey)
				if err != nil || !bytes.Equal(params.SLHPubKey, publicBytes) || !qcrypto.VerifySLH(slhPub, digest[:], []byte(authpolicy.EnrollmentContext), params.SLHPoP) {
					t.Fatalf("invalid enrollment proof: %v", err)
				}
				return
			}
			if env.Module != "validators" || tx.Nonce != 1 || len(tx.PublicKey) != 0 {
				t.Fatal("wrong admission envelope or nonce")
			}
			parsedTarget, admissionProof, err := authpolicy.ParseAdmission(env.Params)
			if err != nil {
				t.Fatal(err)
			}
			if parsedTarget != target || admissionProof.Epoch != 1 || admissionProof.ExpiryHeight != 42 {
				t.Fatal("wrong admission proof fields")
			}
			digest, err := authpolicy.AdmissionDigest(chainID, genesis, caller, 1, tx.Nonce, action, target, 42)
			ctx := []byte(authpolicy.AdmissionContext)
			if err != nil || !qcrypto.Verify(pub, digest[:], ctx, admissionProof.SigMLDSA) || !qcrypto.VerifySLH(slhPub, digest[:], ctx, admissionProof.SigSLH) {
				t.Fatalf("invalid dual admission proof: %v", err)
			}
		})
	}
}

func TestReadAuthPolicySecondaryProof(t *testing.T) {
	path := filepath.Join(t.TempDir(), "proof.json")
	for _, tc := range []struct {
		name, body, wantError string
	}{
		{"duplicate field", `{"slh_pubkey":"","slh_signature":"","slh_signature":""}`, "duplicate field"},
		{"wrong case", `{"slh_pubkey":"","SLH_SIGNATURE":""}`, "unexpected field"},
		{"missing field", `{"slh_pubkey":""}`, "missing field"},
		{"wrong lengths", `{"slh_pubkey":"AQ==","slh_signature":"AQ=="}`, "wrong public key or signature length"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if err := os.WriteFile(path, []byte(tc.body), 0o600); err != nil {
				t.Fatal(err)
			}
			if _, err := readAuthPolicySecondaryProof(path); err == nil || !strings.Contains(err.Error(), tc.wantError) {
				t.Fatalf("proof error = %v, want %q", err, tc.wantError)
			}
		})
	}
}
