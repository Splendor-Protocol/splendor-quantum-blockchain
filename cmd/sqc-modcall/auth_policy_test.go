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
	args := []string{
		"--wallet", walletPath, "--pass-file", passPath, "--slh-key-file", keyPath,
		"--chain-id", chainID, "--genesis-hash", hex.EncodeToString(genesis[:]),
		"--action", "enroll", "--timestamp", "1700000000", "--fee", "1234", "--nonce", "0",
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
		tx.Amount.Sign() != 0 || tx.Fee.Int64() != 1234 || tx.Timestamp != 1700000000 || tx.Nonce != 0 || !bytes.Equal(tx.PublicKey, pub.Bytes()) {
		t.Fatal("wrong enrollment transaction fields")
	}
	if err := tx.VerifySignature(pub.Bytes()); err != nil {
		t.Fatal(err)
	}
	var env vm.ModuleCall
	if err := json.Unmarshal(tx.Data, &env); err != nil {
		t.Fatal(err)
	}
	if env.Module != "auth_policy" || env.Action != "enroll" {
		t.Fatal("wrong enrollment envelope")
	}
	params, err := authpolicy.ParseEnrollment(env.Params)
	if err != nil {
		t.Fatal(err)
	}
	digest, err := authpolicy.EnrollmentDigest(chainID, genesis, caller, tx.Nonce, pub.Bytes(), params.SLHPubKey)
	if err != nil || !bytes.Equal(params.SLHPubKey, publicBytes) || !qcrypto.VerifySLH(slhPub, digest[:], []byte(authpolicy.EnrollmentContext), params.SLHPoP) {
		t.Fatalf("invalid enrollment proof: %v", err)
	}
}
