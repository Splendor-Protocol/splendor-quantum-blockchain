package types

// AuthPolicyID is the only signing policy supported by the enrollment fork.
const AuthPolicyID = "mldsa65-slh128s-v1"

// AuthPolicyEnrollmentParams is carried by auth_policy.enroll. The byte
// strings use standard base64 on the wire.
type AuthPolicyEnrollmentParams struct {
	SLHPubKey []byte `json:"slh_pubkey"`
	SLHPoP    []byte `json:"slh_pop"`
}

type AuthPolicyAdmissionProof struct {
	Epoch        uint64 `json:"epoch"`
	ExpiryHeight uint64 `json:"expiry_height"`
	SigMLDSA     []byte `json:"sig_mldsa"`
	SigSLH       []byte `json:"sig_slh"`
}

type ValidatorAdmissionParams struct {
	Address string                   `json:"address"`
	Proof   AuthPolicyAdmissionProof `json:"proof"`
}

// AuthPolicyRecord is persisted in the native module's reserved storage.
type AuthPolicyRecord struct {
	Version  uint64 `json:"version"`
	PolicyID string `json:"policy_id"`
	Epoch    uint64 `json:"epoch"`
	MLDSAKey []byte `json:"mldsa_pubkey"`
	SLHKey   []byte `json:"slh_pubkey"`
}
