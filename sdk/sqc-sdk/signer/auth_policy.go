package signer

import (
	"encoding/hex"
	"fmt"
	"strconv"

	"github.com/splendor-protocol/splendor-quantum-blockchain/core/authpolicy"
	qcrypto "github.com/splendor-protocol/splendor-quantum-blockchain/core/crypto"
)

// AuthPolicyDigestParams uses decimal strings for all uint64 inputs so a
// JavaScript client can supply the exact nonce, epoch and expiry height.
type AuthPolicyDigestParams struct {
	Action      string `json:"action"`
	ChainID     string `json:"chain_id"`
	GenesisHash string `json:"genesis_hash"`
	Caller      string `json:"caller"`
	Nonce       string `json:"nonce"`
	MLDSAKey    []byte `json:"mldsa_pubkey,omitempty"`
	SLHKey      []byte `json:"slh_pubkey,omitempty"`
	Target      string `json:"target,omitempty"`
	Epoch       string `json:"epoch,omitempty"`
	Expiry      string `json:"expiry_height,omitempty"`
}

// AuthPolicyDigest returns the canonical proof digest in hex.
func AuthPolicyDigest(p AuthPolicyDigestParams) (string, error) {
	var genesis [32]byte
	if len(p.GenesisHash) != hex.EncodedLen(len(genesis)) {
		return "", fmt.Errorf("auth policy: expected a 32-byte genesis hash in hex")
	}
	if _, err := hex.Decode(genesis[:], []byte(p.GenesisHash)); err != nil {
		return "", fmt.Errorf("auth policy: invalid genesis hash")
	}
	caller, err := qcrypto.AddressFromString(p.Caller)
	if err != nil {
		return "", fmt.Errorf("auth policy: invalid caller address")
	}
	nonce, err := strconv.ParseUint(p.Nonce, 10, 64)
	if err != nil {
		return "", fmt.Errorf("auth policy: invalid nonce")
	}
	var digest [32]byte
	if p.Action == "enroll" {
		if p.Target != "" || p.Epoch != "" || p.Expiry != "" {
			return "", fmt.Errorf("auth policy: unexpected enrollment fields")
		}
		digest, err = authpolicy.EnrollmentDigest(p.ChainID, genesis, caller, nonce, p.MLDSAKey, p.SLHKey)
	} else {
		if len(p.MLDSAKey) != 0 || len(p.SLHKey) != 0 {
			return "", fmt.Errorf("auth policy: unexpected admission fields")
		}
		target, targetErr := qcrypto.AddressFromString(p.Target)
		epoch, epochErr := strconv.ParseUint(p.Epoch, 10, 64)
		expiry, expiryErr := strconv.ParseUint(p.Expiry, 10, 64)
		if targetErr != nil || epochErr != nil || expiryErr != nil {
			return "", fmt.Errorf("auth policy: invalid admission target, epoch or expiry")
		}
		digest, err = authpolicy.AdmissionDigest(p.ChainID, genesis, caller, epoch, nonce, p.Action, target, expiry)
	}
	if err != nil {
		return "", err
	}
	return hex.EncodeToString(digest[:]), nil
}
