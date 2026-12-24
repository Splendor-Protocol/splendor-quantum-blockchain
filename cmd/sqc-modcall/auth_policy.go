package main

import (
	"bytes"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"math/big"
	"os"
	"strconv"
	"time"

	"github.com/splendor-protocol/splendor-quantum-blockchain/core/authpolicy"
	qcrypto "github.com/splendor-protocol/splendor-quantum-blockchain/core/crypto"
	"github.com/splendor-protocol/splendor-quantum-blockchain/core/types"
	"github.com/splendor-protocol/splendor-quantum-blockchain/vm"
)

func cmdAuthPolicyKeygen(args []string, out io.Writer) error {
	fs := flag.NewFlagSet("auth-policy-keygen", flag.ContinueOnError)
	path := fs.String("slh-key-file", "", "path for a new raw devnet SLH private key (mode 0600)")
	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return nil
		}
		return err
	}
	if fs.NArg() != 0 || *path == "" {
		return errors.New("specify --slh-key-file and no positional arguments")
	}
	pub, priv, err := qcrypto.GenerateSLHKeypair()
	if err != nil {
		return err
	}
	key := priv.Bytes()
	defer clear(key)
	if len(key) != qcrypto.SLHPrivateKeySize {
		return errors.New("failed to encode the SLH private key")
	}
	file, err := os.OpenFile(*path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return fmt.Errorf("create SLH key file: %w", err)
	}
	_, writeErr := file.Write(key)
	if writeErr == nil {
		writeErr = file.Sync()
	}
	if err := errors.Join(writeErr, file.Close()); err != nil {
		return fmt.Errorf("write SLH key file: %w", errors.Join(err, os.Remove(*path)))
	}
	_, err = fmt.Fprintln(out, base64.StdEncoding.EncodeToString(pub.Bytes()))
	return err
}

func cmdAuthPolicyPubkey(args []string, out io.Writer) error {
	fs := flag.NewFlagSet("auth-policy-pubkey", flag.ContinueOnError)
	path := fs.String("slh-key-file", "", "path to the existing raw devnet SLH private key")
	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return nil
		}
		return err
	}
	if fs.NArg() != 0 || *path == "" {
		return errors.New("specify --slh-key-file and no positional arguments")
	}
	key, err := loadSLHKey(*path)
	if err != nil {
		return err
	}
	_, err = fmt.Fprintln(out, base64.StdEncoding.EncodeToString(key.Public().Bytes()))
	return err
}

func loadSLHKey(path string) (*qcrypto.SLHPrivateKey, error) {
	file, err := os.Open(path)
	if err != nil {
		return nil, fmt.Errorf("open SLH key file: %w", err)
	}
	defer func() { _ = file.Close() }()
	info, err := file.Stat()
	if err != nil {
		return nil, fmt.Errorf("stat SLH key file: %w", err)
	}
	if !info.Mode().IsRegular() || info.Size() != qcrypto.SLHPrivateKeySize {
		return nil, fmt.Errorf("SLH key file must contain %d raw bytes", qcrypto.SLHPrivateKeySize)
	}
	if qcrypto.KeyFilePermissionsEnforced() && info.Mode().Perm()&0o077 != 0 {
		return nil, fmt.Errorf("SLH key file %s must be private (run chmod 600)", path)
	}
	key, err := io.ReadAll(io.LimitReader(file, qcrypto.SLHPrivateKeySize+1))
	defer clear(key)
	if err != nil {
		return nil, fmt.Errorf("read SLH key file: %w", err)
	}
	return qcrypto.SLHPrivateKeyFromBytes(key)
}

type authPolicyRequest struct {
	chainID, genesisHex, nonce, action, target, epoch, expiry, expectedCaller string
}

type authPolicyIntent struct {
	chainID, action      string
	genesis              [32]byte
	nonce, epoch, expiry uint64
	target               qcrypto.Address
	expectedCaller       qcrypto.Address
}

func (r *authPolicyRequest) flags(fs *flag.FlagSet) {
	fs.StringVar(&r.chainID, "chain-id", "", "trusted chain ID")
	fs.StringVar(&r.genesisHex, "genesis-hash", "", "trusted block-0 hash as 64 hex characters")
	fs.StringVar(&r.nonce, "nonce", "", "next account nonce as an unsigned decimal integer")
	fs.StringVar(&r.action, "action", "", "enroll, approve or revoke")
	fs.StringVar(&r.target, "target", "", "target SQ address for approve or revoke")
	fs.StringVar(&r.epoch, "epoch", "", "active policy epoch for approve or revoke")
	fs.StringVar(&r.expiry, "expiry-height", "", "last valid block height for approve or revoke, inclusive")
	fs.StringVar(&r.expectedCaller, "expected-caller", "", "trusted SQ address of the primary validator")
}

func (r authPolicyRequest) parse() (authPolicyIntent, error) {
	a := authPolicyIntent{chainID: r.chainID, action: r.action}
	if err := types.ValidateChainID(r.chainID); err != nil {
		return a, fmt.Errorf("--chain-id: %w", err)
	}
	if len(r.genesisHex) != hex.EncodedLen(len(a.genesis)) {
		return a, errors.New("--genesis-hash must be a nonzero 32-byte hash encoded as 64 hex characters")
	}
	if _, err := hex.Decode(a.genesis[:], []byte(r.genesisHex)); err != nil || a.genesis == ([32]byte{}) {
		return a, errors.New("--genesis-hash must be a nonzero 32-byte hash encoded as 64 hexadecimal characters")
	}
	var err error
	a.nonce, err = strconv.ParseUint(r.nonce, 10, 64)
	if err != nil {
		return a, errors.New("--nonce must be an unsigned decimal integer")
	}
	if r.expectedCaller != "" {
		a.expectedCaller, err = qcrypto.AddressFromString(r.expectedCaller)
		if err != nil || a.expectedCaller.IsZero() {
			return a, errors.New("--expected-caller must be a nonzero SQ address")
		}
	}
	switch r.action {
	case "enroll":
		if r.target != "" || r.epoch != "" || r.expiry != "" {
			return a, errors.New("--target, --epoch and --expiry-height are for approve or revoke")
		}
	case "approve", "revoke":
		a.target, err = qcrypto.AddressFromString(r.target)
		if err != nil {
			return a, fmt.Errorf("--target must be an SQ address: %w", err)
		}
		a.epoch, err = strconv.ParseUint(r.epoch, 10, 64)
		if err != nil || a.epoch == 0 {
			return a, errors.New("--epoch must be a positive decimal integer")
		}
		a.expiry, err = strconv.ParseUint(r.expiry, 10, 64)
		if err != nil || a.expiry == 0 {
			return a, errors.New("--expiry-height must be a positive decimal integer")
		}
	default:
		return a, errors.New("--action must be enroll, approve or revoke")
	}
	return a, nil
}

func (a authPolicyIntent) checkCaller(primary *qcrypto.PublicKey) error {
	if caller := qcrypto.DeriveAddress(primary); !a.expectedCaller.IsZero() && caller != a.expectedCaller {
		return fmt.Errorf("primary key derives %s, expected caller %s", caller, a.expectedCaller)
	}
	return nil
}

func (a authPolicyIntent) digest(primary *qcrypto.PublicKey, slhPublic []byte) ([32]byte, []byte, error) {
	caller := qcrypto.DeriveAddress(primary)
	if a.action == "enroll" {
		digest, err := authpolicy.EnrollmentDigest(a.chainID, a.genesis, caller, a.nonce, primary.Bytes(), slhPublic)
		return digest, []byte(authpolicy.EnrollmentContext), err
	}
	digest, err := authpolicy.AdmissionDigest(a.chainID, a.genesis, caller, a.epoch, a.nonce, a.action, a.target, a.expiry)
	return digest, []byte(authpolicy.AdmissionContext), err
}

// Byte slices use standard Base64 in JSON. The proof file carries only
// public material and is bound to a single authorization intent.
type authPolicySecondaryProof struct {
	PublicKey []byte `json:"slh_pubkey"`
	Signature []byte `json:"slh_signature"`
}

func (a authPolicyIntent) signSecondary(primary *qcrypto.PublicKey, keyPath string) (authPolicySecondaryProof, error) {
	var proof authPolicySecondaryProof
	key, err := loadSLHKey(keyPath)
	if err != nil {
		return proof, err
	}
	proof.PublicKey = key.Public().Bytes()
	digest, context, err := a.digest(primary, proof.PublicKey)
	if err != nil {
		return proof, err
	}
	proof.Signature, err = qcrypto.SignSLH(key, digest[:], context)
	return proof, err
}

func cmdSignAuthPolicySecondary(args []string, out io.Writer) error {
	fs := flag.NewFlagSet("auth-policy-sign-secondary", flag.ContinueOnError)
	keyPath := fs.String("slh-key-file", "", "path to the raw devnet SLH private key")
	publicKey := fs.String("primary-public-key", "", "committed primary ML-DSA public key in standard Base64")
	var request authPolicyRequest
	request.flags(fs)
	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return nil
		}
		return err
	}
	if fs.NArg() != 0 || *keyPath == "" || *publicKey == "" {
		return errors.New("specify --slh-key-file and --primary-public-key with no positional arguments")
	}
	a, err := request.parse()
	if err != nil {
		return err
	}
	keyBytes, err := base64.StdEncoding.DecodeString(*publicKey)
	if err != nil {
		return fmt.Errorf("decode --primary-public-key: %w", err)
	}
	primary, err := qcrypto.PublicKeyFromBytes(keyBytes)
	if err != nil {
		return fmt.Errorf("invalid --primary-public-key: %w", err)
	}
	if err := a.checkCaller(primary); err != nil {
		return err
	}
	proof, err := a.signSecondary(primary, *keyPath)
	if err != nil {
		return err
	}
	return json.NewEncoder(out).Encode(proof)
}

func readAuthPolicySecondaryProof(path string) (authPolicySecondaryProof, error) {
	var proof authPolicySecondaryProof
	file, err := os.Open(path)
	if err != nil {
		return proof, err
	}
	defer func() { _ = file.Close() }()
	const maxProofBytes = 16 << 10
	data, err := io.ReadAll(io.LimitReader(file, maxProofBytes+1))
	if err != nil {
		return proof, err
	}
	if len(data) > maxProofBytes {
		return proof, errors.New("secondary proof file exceeds limit")
	}
	if _, err := authpolicy.StrictObject(data, "slh_pubkey", "slh_signature"); err != nil {
		return proof, fmt.Errorf("decode secondary proof: %w", err)
	}
	if err := json.Unmarshal(data, &proof); err != nil {
		return proof, fmt.Errorf("decode secondary proof: %w", err)
	}
	if len(proof.PublicKey) != qcrypto.SLHPublicKeySize || len(proof.Signature) != qcrypto.SLHSignatureSize {
		return proof, errors.New("secondary proof has the wrong public key or signature length")
	}
	return proof, nil
}

func cmdSignAuthPolicy(args []string, out io.Writer) error {
	fs := flag.NewFlagSet("sign-auth-policy", flag.ContinueOnError)
	wallet := fs.String("wallet", "", "path to the primary ML-DSA wallet")
	passFile := fs.String("pass-file", "", "path to the primary wallet password file")
	slhFile := fs.String("slh-key-file", "", "path to the raw devnet SLH private key")
	proofFile := fs.String("slh-proof-file", "", "public proof produced by auth-policy-sign-secondary")
	expectedSLH := fs.String("expected-slh-public-key", "", "trusted secondary SLH public key in standard Base64 (required with --slh-proof-file)")
	var request authPolicyRequest
	request.flags(fs)
	feeText := fs.String("fee", "100000", "transaction fee in smallest units")
	timestamp := fs.Int64("timestamp", time.Now().Unix(), "transaction Unix timestamp in seconds")
	includeKey := fs.Bool("include-public-key", false, "include the primary public key even when nonce is nonzero")
	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return nil
		}
		return err
	}
	if fs.NArg() != 0 {
		return errors.New("sign-auth-policy takes flags only")
	}
	a, err := request.parse()
	if err != nil {
		return err
	}
	fee, ok := new(big.Int).SetString(*feeText, 10)
	if !ok || fee.Sign() < 0 {
		return errors.New("--fee must be a nonnegative decimal integer")
	}
	if *timestamp <= 0 {
		return errors.New("--timestamp must be a positive Unix timestamp")
	}
	if (*slhFile == "") == (*proofFile == "") {
		return errors.New("specify exactly one of --slh-key-file and --slh-proof-file")
	}
	if *proofFile != "" && *expectedSLH == "" {
		return errors.New("--slh-proof-file requires --expected-slh-public-key")
	}
	var expectedKey []byte
	if *expectedSLH != "" {
		expectedKey, err = base64.StdEncoding.DecodeString(*expectedSLH)
		if err != nil || len(expectedKey) != qcrypto.SLHPublicKeySize {
			return fmt.Errorf("--expected-slh-public-key must encode %d bytes in standard Base64", qcrypto.SLHPublicKeySize)
		}
	}
	pub, primary, err := loadWallet(flags{"wallet": *wallet, "pass-file": *passFile})
	if err != nil {
		return err
	}
	defer primary.Zeroize()
	if err := a.checkCaller(pub); err != nil {
		return err
	}
	var proof authPolicySecondaryProof
	if *proofFile != "" {
		proof, err = readAuthPolicySecondaryProof(*proofFile)
	} else {
		proof, err = a.signSecondary(pub, *slhFile)
	}
	if err != nil {
		return err
	}
	if expectedKey != nil && !bytes.Equal(expectedKey, proof.PublicKey) {
		return errors.New("secondary proof public key does not match --expected-slh-public-key")
	}
	digest, context, err := a.digest(pub, proof.PublicKey)
	if err != nil {
		return err
	}
	slhPublicKey, err := qcrypto.SLHPublicKeyFromBytes(proof.PublicKey)
	if err != nil || !qcrypto.VerifySLH(slhPublicKey, digest[:], context, proof.Signature) {
		return errors.New("secondary proof does not authorize this request")
	}

	module := "auth_policy"
	var params any
	if a.action == "enroll" {
		params = types.AuthPolicyEnrollmentParams{SLHPubKey: proof.PublicKey, SLHPoP: proof.Signature}
	} else {
		module = "validators"
		mldsaSig, err := qcrypto.Sign(primary, digest[:], context)
		if err != nil {
			return err
		}
		params = types.ValidatorAdmissionParams{Address: a.target.String(), Proof: types.AuthPolicyAdmissionProof{
			Epoch: a.epoch, ExpiryHeight: a.expiry, SigMLDSA: mldsaSig, SigSLH: proof.Signature,
		}}
	}
	paramsJSON, err := json.Marshal(params)
	if err != nil {
		return err
	}
	calldata, err := moduleEnvelope(module, a.action, string(paramsJSON))
	if err != nil {
		return err
	}
	if len(calldata) > types.MaxTxDataBytes {
		return fmt.Errorf("auth policy calldata exceeds %d bytes", types.MaxTxDataBytes)
	}
	tx := types.NewCall(qcrypto.DeriveAddress(pub), vm.ModuleRouterAddress, calldata, big.NewInt(0), fee, a.nonce, *timestamp)
	tx.ChainID = a.chainID
	if err := tx.Sign(primary, a.nonce == 0 || *includeKey); err != nil {
		return err
	}
	return json.NewEncoder(out).Encode(tx)
}
