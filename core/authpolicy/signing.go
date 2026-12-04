// Package authpolicy implements the versioned dual-signature policy.
package authpolicy

import (
	"encoding/binary"
	"fmt"

	qcrypto "github.com/splendor-protocol/splendor-quantum-blockchain/core/crypto"
	"github.com/splendor-protocol/splendor-quantum-blockchain/core/types"
)

const (
	EnrollmentContext = "SPLENDOR-QC-AUTH-ENROLL-v1"
	AdmissionContext  = "SPLENDOR-QC-AUTH-ADMISSION-v1"

	enrollmentDomain = "sqc:auth:enroll:v1"
	admissionDomain  = "sqc:auth:admission:v1"
)

type encoder []byte

func (e encoder) string(s string) encoder {
	// Every encoded string is either a fixed protocol label or a chain ID
	// validated below, so the byte length always fits in uint16.
	return append(binary.BigEndian.AppendUint16(e, uint16(len(s))), s...)
}

func (e encoder) uint64(n uint64) encoder {
	return binary.BigEndian.AppendUint64(e, n)
}

func signingPrefix(domain, chainID string, genesisHash [32]byte, caller qcrypto.Address) (encoder, error) {
	if err := types.ValidateChainID(chainID); err != nil {
		return nil, fmt.Errorf("auth policy: %w", err)
	}
	if genesisHash == ([32]byte{}) || caller.IsZero() {
		return nil, fmt.Errorf("auth policy: genesis hash and caller are required")
	}
	e := encoder(nil).string(domain).string(chainID)
	e = append(e, genesisHash[:]...)
	e = append(e, caller[:]...)
	return e.string(types.AuthPolicyID), nil
}

// EnrollmentBytes returns the canonical enrollment proof preimage.
func EnrollmentBytes(chainID string, genesisHash [32]byte, caller qcrypto.Address, nonce uint64, mldsaKey, slhKey []byte) ([]byte, error) {
	if len(mldsaKey) != qcrypto.PublicKeySize || len(slhKey) != qcrypto.SLHPublicKeySize {
		return nil, fmt.Errorf("auth policy: invalid enrollment public key length")
	}
	e, err := signingPrefix(enrollmentDomain, chainID, genesisHash, caller)
	if err != nil {
		return nil, err
	}
	e = append(e.uint64(nonce), mldsaKey...)
	return append(e, slhKey...), nil
}

func EnrollmentDigest(chainID string, genesisHash [32]byte, caller qcrypto.Address, nonce uint64, mldsaKey, slhKey []byte) ([32]byte, error) {
	b, err := EnrollmentBytes(chainID, genesisHash, caller, nonce, mldsaKey, slhKey)
	if err != nil {
		return [32]byte{}, err
	}
	return qcrypto.Hash32(b), nil
}

// AdmissionBytes returns the canonical approve or revoke proof preimage.
func AdmissionBytes(chainID string, genesisHash [32]byte, caller qcrypto.Address, epoch, nonce uint64, action string, target qcrypto.Address, expiryHeight uint64) ([]byte, error) {
	if action != "approve" && action != "revoke" {
		return nil, fmt.Errorf("auth policy: unknown validator admission action %q", action)
	}
	if epoch == 0 || expiryHeight == 0 {
		return nil, fmt.Errorf("auth policy: epoch and expiry height must be nonzero")
	}
	e, err := signingPrefix(admissionDomain, chainID, genesisHash, caller)
	if err != nil {
		return nil, err
	}
	e = append(e.uint64(epoch).uint64(nonce).string(action), target[:]...)
	return e.uint64(expiryHeight), nil
}

func AdmissionDigest(chainID string, genesisHash [32]byte, caller qcrypto.Address, epoch, nonce uint64, action string, target qcrypto.Address, expiryHeight uint64) ([32]byte, error) {
	b, err := AdmissionBytes(chainID, genesisHash, caller, epoch, nonce, action, target, expiryHeight)
	if err != nil {
		return [32]byte{}, err
	}
	return qcrypto.Hash32(b), nil
}
