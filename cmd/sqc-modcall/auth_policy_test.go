package main

import (
	"bytes"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"os"
	"path/filepath"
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
	publicBytes, err := base64.StdEncoding.DecodeString(strings.TrimSpace(keyOut.String()))
	if err != nil {
		t.Fatal(err)
	}
	slhPub, err := qcrypto.SLHPublicKeyFromBytes(publicBytes)
	if err != nil {
		t.Fatal(err)
	}

	chainID := "auth-policy-cli-test"
	genesis := [32]byte{0xa1}
	caller := qcrypto.DeriveAddress(pub)
	target := qcrypto.Address{0xb2}
	for _, action := range []string{"enroll", "approve", "revoke"} {
		t.Run(action, func(t *testing.T) {
			args := []string{
				"--wallet", walletPath, "--pass-file", passPath, "--slh-key-file", keyPath,
				"--chain-id", chainID, "--genesis-hash", hex.EncodeToString(genesis[:]),
				"--action", action, "--timestamp", "1700000000", "--fee", "1234",
			}
			if action == "enroll" {
				args = append(args, "--nonce", "0")
			} else {
				args = append(args, "--nonce", "1", "--target", target.String(), "--epoch", "1", "--expiry-height", "042")
			}
			var out bytes.Buffer
			if err := cmdSignAuthPolicy(args, &out); err != nil {
				t.Fatal(err)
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
			parsedTarget, proof, err := authpolicy.ParseAdmission(env.Params)
			if err != nil {
				t.Fatal(err)
			}
			if parsedTarget != target || proof.Epoch != 1 || proof.ExpiryHeight != 42 {
				t.Fatal("wrong admission proof fields")
			}
			digest, err := authpolicy.AdmissionDigest(chainID, genesis, caller, 1, tx.Nonce, action, target, 42)
			ctx := []byte(authpolicy.AdmissionContext)
			if err != nil || !qcrypto.Verify(pub, digest[:], ctx, proof.SigMLDSA) || !qcrypto.VerifySLH(slhPub, digest[:], ctx, proof.SigSLH) {
				t.Fatalf("invalid dual admission proof: %v", err)
			}
		})
	}
}
