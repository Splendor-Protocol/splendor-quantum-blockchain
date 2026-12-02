package authpolicy

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"

	qcrypto "github.com/splendor-protocol/splendor-quantum-blockchain/core/crypto"
	"github.com/splendor-protocol/splendor-quantum-blockchain/core/types"
)

func TestAuthPolicyRejectsMalformedFields(t *testing.T) {
	wantTarget := qcrypto.Address{0x34}
	params := types.ValidatorAdmissionParams{
		Address: wantTarget.String(),
		Proof: types.AuthPolicyAdmissionProof{
			Epoch: 1, ExpiryHeight: 10,
			SigMLDSA: make([]byte, qcrypto.SignatureSize), SigSLH: make([]byte, qcrypto.SLHSignatureSize),
		},
	}
	raw, err := json.Marshal(params)
	if err != nil {
		t.Fatal(err)
	}
	data := string(raw)
	if target, proof, err := ParseAdmission(raw); err != nil || target != wantTarget || proof.ExpiryHeight != 10 {
		t.Fatalf("valid wire: %v %v %v", target, proof.ExpiryHeight, err)
	}
	for _, tc := range []struct{ name, old, replacement string }{
		{"duplicate outer field", `"proof":`, `"proof":null,"proof":`},
		{"duplicate proof field", `"epoch":1`, `"epoch":1,"epoch":1`},
		{"duplicate proof field via JSON escape", `"epoch":1`, `"epoch":1,"\u0065poch":1`},
		{"unknown field", `"epoch":1`, `"epoch":1,"profile":"unsupported"`},
		{"wrong case", `"epoch":1`, `"Epoch":1`},
		{"null epoch", `"epoch":1`, `"epoch":null`},
		{"string epoch", `"epoch":1`, `"epoch":"1"`},
		{"fractional epoch", `"epoch":1`, `"epoch":1.0`},
		{"overflow epoch", `"epoch":1`, `"epoch":18446744073709551616`},
		{"negative expiry", `"expiry_height":10`, `"expiry_height":-1`},
		{"zero expiry", `"expiry_height":10`, `"expiry_height":0`},
		{"nonstandard base64", `"sig_slh":"A`, `"sig_slh":"_`},
		{"short signature", `"sig_slh":"A`, `"sig_slh":"`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			mutated := strings.Replace(data, tc.old, tc.replacement, 1)
			if _, _, err := ParseAdmission([]byte(mutated)); err == nil {
				t.Fatal("accepted malformed admission params")
			}
		})
	}
	if _, _, err := ParseAdmission(append(raw, []byte("{}")...)); err == nil {
		t.Fatal("accepted data after the object")
	}

	enrollment, err := json.Marshal(types.AuthPolicyEnrollmentParams{
		SLHPubKey: make([]byte, qcrypto.SLHPublicKeySize), SLHPoP: make([]byte, qcrypto.SLHSignatureSize),
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := ParseEnrollment(enrollment); err != nil {
		t.Fatal(err)
	}
	if _, err := ParseEnrollment([]byte(fmt.Sprintf(`{"slh_pubkey":null,%s`, enrollment[1:]))); err == nil {
		t.Fatal("accepted duplicate enrollment key")
	}
}

type signatureFixture struct {
	params  types.AuthPolicyEnrollmentParams
	record  *types.AuthPolicyRecord
	proof   types.AuthPolicyAdmissionProof
	caller  qcrypto.Address
	target  qcrypto.Address
	genesis [32]byte
}

func newSignatureFixture(t testing.TB) signatureFixture {
	t.Helper()
	pub, primary, err := qcrypto.GenerateKeypair()
	if err != nil {
		t.Fatal(err)
	}
	slhPub, slh, err := qcrypto.GenerateSLHKeypair()
	if err != nil {
		t.Fatal(err)
	}
	f := signatureFixture{
		caller: qcrypto.DeriveAddress(pub), target: qcrypto.Address{0x24}, genesis: [32]byte{0x47},
	}
	digest, err := EnrollmentDigest("devnet-fixture", f.genesis, f.caller, 7, pub.Bytes(), slhPub.Bytes())
	if err != nil {
		t.Fatal(err)
	}
	pop, err := qcrypto.SignSLH(slh, digest[:], []byte(EnrollmentContext))
	if err != nil {
		t.Fatal(err)
	}
	f.params = types.AuthPolicyEnrollmentParams{SLHPubKey: slhPub.Bytes(), SLHPoP: pop}
	f.record, err = EnrollmentRecord("devnet-fixture", f.genesis, f.caller, 7, pub.Bytes(), f.params)
	if err != nil {
		t.Fatal(err)
	}
	digest, err = AdmissionDigest("devnet-fixture", f.genesis, f.caller, 1, 8, "approve", f.target, 100)
	if err != nil {
		t.Fatal(err)
	}
	f.proof = types.AuthPolicyAdmissionProof{Epoch: 1, ExpiryHeight: 100}
	f.proof.SigMLDSA, err = qcrypto.Sign(primary, digest[:], []byte(AdmissionContext))
	if err != nil {
		t.Fatal(err)
	}
	f.proof.SigSLH, err = qcrypto.SignSLH(slh, digest[:], []byte(AdmissionContext))
	if err != nil {
		t.Fatal(err)
	}
	return f
}

func TestAuthPolicySignaturesBindChainCallerAndNonce(t *testing.T) {
	f := newSignatureFixture(t)
	const chain = "devnet-fixture"
	if err := VerifyAdmission(f.record, chain, f.genesis, f.caller, 8, 100, "approve", f.target, f.proof); err != nil {
		t.Fatal(err)
	}
	mutatedPrimary := append([]byte(nil), f.record.MLDSAKey...)
	mutatedPrimary[0] ^= 1
	if _, err := EnrollmentRecord(chain, f.genesis, f.caller, 7, mutatedPrimary, f.params); err == nil {
		t.Fatal("enrollment did not bind the registered primary key")
	}
	for _, tc := range []struct {
		name, chain   string
		genesis       [32]byte
		caller        qcrypto.Address
		enroll, admit uint64
	}{
		{"wrong chain", "other-chain", f.genesis, f.caller, 7, 8},
		{"wrong genesis", chain, [32]byte{0x31}, f.caller, 7, 8},
		{"missing genesis", chain, [32]byte{}, f.caller, 7, 8},
		{"wrong caller", chain, f.genesis, qcrypto.Address{0x91}, 7, 8},
		{"wrong nonce", chain, f.genesis, f.caller, 8, 9},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := EnrollmentRecord(tc.chain, tc.genesis, tc.caller, tc.enroll, f.record.MLDSAKey, f.params); err == nil {
				t.Fatal("enrollment accepted substituted context")
			}
			if err := VerifyAdmission(f.record, tc.chain, tc.genesis, tc.caller, tc.admit, 100, "approve", f.target, f.proof); err == nil {
				t.Fatal("admission accepted substituted context")
			}
		})
	}
}

func BenchmarkAuthPolicyVerification(b *testing.B) {
	f := newSignatureFixture(b)
	b.Run("enrollment", func(b *testing.B) {
		for i := 0; i < b.N; i++ {
			if _, err := EnrollmentRecord("devnet-fixture", f.genesis, f.caller, 7, f.record.MLDSAKey, f.params); err != nil {
				b.Fatal(err)
			}
		}
	})
	b.Run("dual_admission", func(b *testing.B) {
		for i := 0; i < b.N; i++ {
			if err := VerifyAdmission(f.record, "devnet-fixture", f.genesis, f.caller, 8, 100, "approve", f.target, f.proof); err != nil {
				b.Fatal(err)
			}
		}
	})
}
