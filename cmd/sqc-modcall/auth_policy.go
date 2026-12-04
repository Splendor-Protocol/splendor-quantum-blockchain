package main

import (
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
	if err := errors.Join(writeErr, file.Close()); err != nil {
		return fmt.Errorf("write SLH key file: %w", errors.Join(err, os.Remove(*path)))
	}
	_, err = fmt.Fprintln(out, base64.StdEncoding.EncodeToString(pub.Bytes()))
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

func cmdSignAuthPolicy(args []string, out io.Writer) error {
	fs := flag.NewFlagSet("sign-auth-policy", flag.ContinueOnError)
	wallet := fs.String("wallet", "", "path to the primary ML-DSA wallet")
	passFile := fs.String("pass-file", "", "path to the primary wallet password file")
	slhFile := fs.String("slh-key-file", "", "path to the raw devnet SLH private key")
	chainID := fs.String("chain-id", "", "trusted chain ID")
	genesisHex := fs.String("genesis-hash", "", "trusted block-0 hash as 64 hex characters")
	nonceText := fs.String("nonce", "", "next account nonce as an unsigned decimal integer")
	action := fs.String("action", "", "enroll, approve or revoke")
	targetText := fs.String("target", "", "target SQ address for approve or revoke")
	epochText := fs.String("epoch", "", "active policy epoch for approve or revoke")
	expiryText := fs.String("expiry-height", "", "last valid block height for approve or revoke, inclusive")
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
	if err := types.ValidateChainID(*chainID); err != nil {
		return fmt.Errorf("--chain-id: %w", err)
	}
	var genesis [32]byte
	if len(*genesisHex) != hex.EncodedLen(len(genesis)) {
		return errors.New("--genesis-hash must be a nonzero 32-byte hash encoded as 64 hexadecimal characters")
	}
	if _, err := hex.Decode(genesis[:], []byte(*genesisHex)); err != nil || genesis == ([32]byte{}) {
		return errors.New("--genesis-hash must be a nonzero 32-byte hash encoded as 64 hexadecimal characters")
	}
	nonce, err := strconv.ParseUint(*nonceText, 10, 64)
	if err != nil {
		return errors.New("--nonce must be an unsigned decimal integer")
	}
	fee, ok := new(big.Int).SetString(*feeText, 10)
	if !ok || fee.Sign() < 0 {
		return errors.New("--fee must be a nonnegative decimal integer")
	}
	if *timestamp <= 0 {
		return errors.New("--timestamp must be a positive Unix timestamp")
	}
	var target qcrypto.Address
	var epoch, expiry uint64
	switch *action {
	case "enroll":
		if *targetText != "" || *epochText != "" || *expiryText != "" {
			return errors.New("--target, --epoch and --expiry-height are for approve or revoke")
		}
	case "approve", "revoke":
		target, err = qcrypto.AddressFromString(*targetText)
		if err != nil {
			return fmt.Errorf("--target must be an SQ address: %w", err)
		}
		epoch, err = strconv.ParseUint(*epochText, 10, 64)
		if err != nil || epoch == 0 {
			return errors.New("--epoch must be a positive decimal integer")
		}
		expiry, err = strconv.ParseUint(*expiryText, 10, 64)
		if err != nil || expiry == 0 {
			return errors.New("--expiry-height must be a positive decimal integer")
		}
	default:
		return errors.New("--action must be enroll, approve or revoke")
	}
	if *slhFile == "" {
		return errors.New("--slh-key-file is required")
	}
	pub, primary, err := loadWallet(flags{"wallet": *wallet, "pass-file": *passFile})
	if err != nil {
		return err
	}
	defer primary.Zeroize()
	secondary, err := loadSLHKey(*slhFile)
	if err != nil {
		return err
	}

	caller := qcrypto.DeriveAddress(pub)
	module := "auth_policy"
	var params any
	if *action == "enroll" {
		slhPub := secondary.Public().Bytes()
		digest, err := authpolicy.EnrollmentDigest(*chainID, genesis, caller, nonce, pub.Bytes(), slhPub)
		if err != nil {
			return err
		}
		pop, err := qcrypto.SignSLH(secondary, digest[:], []byte(authpolicy.EnrollmentContext))
		if err != nil {
			return err
		}
		params = types.AuthPolicyEnrollmentParams{SLHPubKey: slhPub, SLHPoP: pop}
	} else {
		module = "validators"
		digest, err := authpolicy.AdmissionDigest(*chainID, genesis, caller, epoch, nonce, *action, target, expiry)
		if err != nil {
			return err
		}
		context := []byte(authpolicy.AdmissionContext)
		mldsaSig, err := qcrypto.Sign(primary, digest[:], context)
		if err != nil {
			return err
		}
		slhSig, err := qcrypto.SignSLH(secondary, digest[:], context)
		if err != nil {
			return err
		}
		params = types.ValidatorAdmissionParams{Address: target.String(), Proof: types.AuthPolicyAdmissionProof{
			Epoch: epoch, ExpiryHeight: expiry, SigMLDSA: mldsaSig, SigSLH: slhSig,
		}}
	}

	paramsJSON, err := json.Marshal(params)
	if err != nil {
		return err
	}
	calldata, err := moduleEnvelope(module, *action, string(paramsJSON))
	if err != nil {
		return err
	}
	if len(calldata) > types.MaxTxDataBytes {
		return fmt.Errorf("auth policy calldata exceeds %d bytes", types.MaxTxDataBytes)
	}
	tx := types.NewCall(caller, vm.ModuleRouterAddress, calldata, big.NewInt(0), fee, nonce, *timestamp)
	tx.ChainID = *chainID
	if err := tx.Sign(primary, nonce == 0 || *includeKey); err != nil {
		return err
	}
	return json.NewEncoder(out).Encode(tx)
}
