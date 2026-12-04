package authpolicy

import (
	"encoding/json"
	"fmt"

	qcrypto "github.com/splendor-protocol/splendor-quantum-blockchain/core/crypto"
	"github.com/splendor-protocol/splendor-quantum-blockchain/core/types"
)

const recordVersion = 1

// The module's reserved storage address holds one record per caller, indexed
// by the raw SQ address as a 32-byte storage slot.
var storageAddress = qcrypto.Address(qcrypto.Hash32([]byte("splendor:auth-policy:v1")))

type StorageReader func(qcrypto.Address, [32]byte) ([]byte, error)
type StorageWriter func(qcrypto.Address, [32]byte, []byte) error

// Load chooses a committed or execution-overlay state view via read.
func Load(read StorageReader, caller qcrypto.Address) (*types.AuthPolicyRecord, error) {
	raw, err := read(storageAddress, caller)
	if err != nil {
		return nil, fmt.Errorf("auth policy: read enrollment: %w", err)
	}
	if raw == nil {
		return nil, nil
	}
	var record types.AuthPolicyRecord
	if err := json.Unmarshal(raw, &record); err != nil {
		return nil, fmt.Errorf("auth policy: decode enrollment: %w", err)
	}
	if err := validateRecord(&record); err != nil {
		return nil, err
	}
	return &record, nil
}

func Store(write StorageWriter, caller qcrypto.Address, record *types.AuthPolicyRecord) error {
	if err := validateRecord(record); err != nil {
		return err
	}
	raw, err := json.Marshal(record)
	if err != nil {
		return fmt.Errorf("auth policy: encode enrollment: %w", err)
	}
	return write(storageAddress, caller, raw)
}

func validateRecord(record *types.AuthPolicyRecord) error {
	if record == nil || record.Version != recordVersion || record.PolicyID != types.AuthPolicyID || record.Epoch == 0 {
		return fmt.Errorf("auth policy: unsupported enrolled policy")
	}
	if len(record.MLDSAKey) != qcrypto.PublicKeySize || len(record.SLHKey) != qcrypto.SLHPublicKeySize {
		return fmt.Errorf("auth policy: invalid enrolled key length")
	}
	return nil
}

// EnrollmentRecord checks proof of possession against the primary key
// authenticated by the outer transaction verifier.
func EnrollmentRecord(chainID string, genesisHash [32]byte, caller qcrypto.Address, nonce uint64, primary []byte, params types.AuthPolicyEnrollmentParams) (*types.AuthPolicyRecord, error) {
	digest, err := EnrollmentDigest(chainID, genesisHash, caller, nonce, primary, params.SLHPubKey)
	if err != nil {
		return nil, err
	}
	pk, err := qcrypto.SLHPublicKeyFromBytes(params.SLHPubKey)
	if err != nil {
		return nil, err
	}
	if !qcrypto.VerifySLH(pk, digest[:], []byte(EnrollmentContext), params.SLHPoP) {
		return nil, fmt.Errorf("auth policy: invalid SLH proof of possession")
	}
	return &types.AuthPolicyRecord{
		Version: recordVersion, PolicyID: types.AuthPolicyID, Epoch: 1,
		MLDSAKey: append([]byte(nil), primary...), SLHKey: append([]byte(nil), params.SLHPubKey...),
	}, nil
}

func VerifyAdmission(record *types.AuthPolicyRecord, chainID string, genesisHash [32]byte, caller qcrypto.Address, nonce, height uint64, action string, target qcrypto.Address, proof types.AuthPolicyAdmissionProof) error {
	if record == nil {
		return fmt.Errorf("auth policy: validator has no enrolled policy")
	}
	if err := validateRecord(record); err != nil {
		return err
	}
	if proof.Epoch != record.Epoch {
		return fmt.Errorf("auth policy: stale proof epoch")
	}
	if proof.ExpiryHeight == 0 || height > proof.ExpiryHeight {
		return fmt.Errorf("auth policy: admission proof expired")
	}
	digest, err := AdmissionDigest(chainID, genesisHash, caller, proof.Epoch, nonce, action, target, proof.ExpiryHeight)
	if err != nil {
		return err
	}
	primary, err := qcrypto.PublicKeyFromBytes(record.MLDSAKey)
	if err != nil {
		return err
	}
	if !qcrypto.Verify(primary, digest[:], []byte(AdmissionContext), proof.SigMLDSA) {
		return fmt.Errorf("auth policy: invalid ML-DSA admission signature")
	}
	secondary, err := qcrypto.SLHPublicKeyFromBytes(record.SLHKey)
	if err != nil {
		return err
	}
	if !qcrypto.VerifySLH(secondary, digest[:], []byte(AdmissionContext), proof.SigSLH) {
		return fmt.Errorf("auth policy: invalid SLH-DSA admission signature")
	}
	return nil
}
