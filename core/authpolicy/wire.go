package authpolicy

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"

	qcrypto "github.com/splendor-protocol/splendor-quantum-blockchain/core/crypto"
	"github.com/splendor-protocol/splendor-quantum-blockchain/core/types"
)

// StrictObject decodes exactly the required, case-sensitive fields of a JSON
// object. Standard struct decoding accepts duplicate and case-folded fields,
// which are ambiguous across clients that sign and check these envelopes.
func StrictObject(data []byte, fields ...string) (map[string]json.RawMessage, error) {
	dec := json.NewDecoder(bytes.NewReader(data))
	open, err := dec.Token()
	if err != nil || open != json.Delim('{') {
		return nil, fmt.Errorf("auth policy: expected a JSON object")
	}
	values := make(map[string]json.RawMessage, len(fields))
	for _, key := range fields {
		values[key] = nil
	}
	for dec.More() {
		token, err := dec.Token()
		if err != nil {
			return nil, fmt.Errorf("auth policy: invalid object key: %w", err)
		}
		key, ok := token.(string)
		if !ok {
			return nil, fmt.Errorf("auth policy: expected a JSON object key")
		}
		raw, allowed := values[key]
		if !allowed {
			return nil, fmt.Errorf("auth policy: unexpected field in JSON object")
		}
		if raw != nil {
			return nil, fmt.Errorf("auth policy: duplicate field %q", key)
		}
		if err := dec.Decode(&raw); err != nil {
			return nil, fmt.Errorf("auth policy: invalid value of %q: %w", key, err)
		}
		values[key] = raw
	}
	if _, err := dec.Token(); err != nil {
		return nil, fmt.Errorf("auth policy: invalid JSON object: %w", err)
	}
	if _, err := dec.Token(); err != io.EOF {
		return nil, fmt.Errorf("auth policy: trailing data after JSON object")
	}
	for _, key := range fields {
		if values[key] == nil {
			return nil, fmt.Errorf("auth policy: missing field %q", key)
		}
	}
	return values, nil
}

func readBase64(raw json.RawMessage, size int, name string) ([]byte, error) {
	var encoded string
	if err := json.Unmarshal(raw, &encoded); err != nil || len(encoded) != base64.StdEncoding.EncodedLen(size) {
		return nil, fmt.Errorf("auth policy: %s must be standard base64 for %d bytes", name, size)
	}
	b, err := base64.StdEncoding.Strict().DecodeString(encoded)
	if err != nil || len(b) != size {
		return nil, fmt.Errorf("auth policy: %s must be standard base64 for %d bytes", name, size)
	}
	return b, nil
}

func ParseEnrollment(data []byte) (types.AuthPolicyEnrollmentParams, error) {
	var p types.AuthPolicyEnrollmentParams
	values, err := StrictObject(data, "slh_pubkey", "slh_pop")
	if err != nil {
		return p, err
	}
	p.SLHPubKey, err = readBase64(values["slh_pubkey"], qcrypto.SLHPublicKeySize, "slh_pubkey")
	if err != nil {
		return p, err
	}
	p.SLHPoP, err = readBase64(values["slh_pop"], qcrypto.SLHSignatureSize, "slh_pop")
	return p, err
}

func ParseAdmission(data []byte) (qcrypto.Address, types.AuthPolicyAdmissionProof, error) {
	var target qcrypto.Address
	var proof types.AuthPolicyAdmissionProof
	values, err := StrictObject(data, "address", "proof")
	if err != nil {
		return target, proof, err
	}
	var address string
	if err := json.Unmarshal(values["address"], &address); err != nil {
		return target, proof, fmt.Errorf("auth policy: invalid address: %w", err)
	}
	target, err = qcrypto.AddressFromString(address)
	if err != nil {
		return target, proof, fmt.Errorf("auth policy: invalid address: %w", err)
	}
	values, err = StrictObject(values["proof"], "epoch", "expiry_height", "sig_mldsa", "sig_slh")
	if err != nil {
		return target, proof, err
	}
	if err := json.Unmarshal(values["epoch"], &proof.Epoch); err != nil || proof.Epoch == 0 {
		return target, proof, fmt.Errorf("auth policy: epoch must be a nonzero unsigned JSON integer")
	}
	if err := json.Unmarshal(values["expiry_height"], &proof.ExpiryHeight); err != nil || proof.ExpiryHeight == 0 {
		return target, proof, fmt.Errorf("auth policy: expiry_height must be a nonzero unsigned JSON integer")
	}
	proof.SigMLDSA, err = readBase64(values["sig_mldsa"], qcrypto.SignatureSize, "sig_mldsa")
	if err != nil {
		return target, proof, err
	}
	proof.SigSLH, err = readBase64(values["sig_slh"], qcrypto.SLHSignatureSize, "sig_slh")
	return target, proof, err
}
