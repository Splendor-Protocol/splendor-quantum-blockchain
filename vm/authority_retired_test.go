package vm

import (
	"strings"
	"testing"

	qcrypto "github.com/splendor-protocol/splendor-quantum-blockchain/core/crypto"
	"github.com/splendor-protocol/splendor-quantum-blockchain/core/types"
)

// Above a validator authority amendment's checkpoint the executor names the
// retired genesis validator in the module context. That address may not
// register (even as the block producer), approve, revoke, or be approved,
// and the refusals are soft (failed receipts), like every other admission
// refusal. Only the replacement set approves or revokes there; an approval
// lets a key register but grants no vote (voters are the pinned record).
func TestRetiredGenesisValidatorHoldsNoAdmissionPower(t *testing.T) {
	sdb := newAdmissionState(t)
	sched := admissionForks(1)
	retired, retiredPK := fundedValidator(t, sdb)
	other, otherPK := fundedValidator(t, sdb)

	// Historical rules: the genesis validator self-registers as producer.
	if err := register(t, sdb, ctxProduced(retired, retired, 1, 10, sched), retiredPK); err != nil {
		t.Fatalf("below the checkpoint the producer registers itself: %v", err)
	}

	above := func(caller sealedCall, nonce uint64) ModuleContext {
		c := ctxProduced(caller.addr, caller.producer, nonce, 41, sched)
		c.RetiredValidator = retired
		c.Admitters = []qcrypto.Address{other} // the replacement set
		return c
	}
	approveData := moduleData(t, "validators", "approve", map[string]string{"address": other.String()})
	err := DispatchModuleCall(sdb, above(sealedCall{retired, retired}, 2), approveData, &types.Receipt{})
	if err == nil || IsHardModuleError(err) || !strings.Contains(err.Error(), "retired") {
		t.Fatalf("retired key approving above the checkpoint = %v, want a soft refusal", err)
	}
	if ok, _ := NewStakingContract(sdb, DeployStaking(nil)).IsApproved(other); ok {
		t.Fatal("the retired key's approval landed")
	}
	revokeData := moduleData(t, "validators", "revoke", map[string]string{"address": other.String()})
	if err := DispatchModuleCall(sdb, above(sealedCall{retired, retired}, 3), revokeData, &types.Receipt{}); err == nil {
		t.Fatal("the retired key revoked above the checkpoint")
	}
	if err := register(t, sdb, above(sealedCall{retired, retired}, 4), retiredPK); err == nil {
		t.Fatal("the retired key registered above the checkpoint")
	}

	// Fixed set: a replacement validator approves without being registered;
	// a registered validator outside the set cannot.
	third, thirdPK := fundedValidator(t, sdb)
	approveThird := moduleData(t, "validators", "approve", map[string]string{"address": third.String()})
	if err := DispatchModuleCall(sdb, above(sealedCall{other, other}, 1), approveThird, &types.Receipt{}); err != nil {
		t.Fatalf("an unregistered replacement validator approves: %v", err)
	}
	if err := register(t, sdb, above(sealedCall{third, other}, 1), thirdPK); err != nil {
		t.Fatalf("an approved key registers: %v", err)
	}
	fourth, _ := fundedValidator(t, sdb)
	approveFourth := moduleData(t, "validators", "approve", map[string]string{"address": fourth.String()})
	if err := DispatchModuleCall(sdb, above(sealedCall{third, other}, 2), approveFourth, &types.Receipt{}); err == nil ||
		!strings.Contains(err.Error(), "only the replacement validators") {
		t.Fatalf("a registered validator outside the set approved: %v", err)
	}
	revokeThird := moduleData(t, "validators", "revoke", map[string]string{"address": third.String()})
	if err := DispatchModuleCall(sdb, above(sealedCall{other, other}, 2), revokeThird, &types.Receipt{}); err != nil {
		t.Fatalf("a replacement validator revokes: %v", err)
	}
	if err := register(t, sdb, above(sealedCall{other, other}, 3), otherPK); err != nil {
		t.Fatalf("replacement producer self-registers above the checkpoint: %v", err)
	}
	approveRetired := moduleData(t, "validators", "approve", map[string]string{"address": retired.String()})
	if err := DispatchModuleCall(sdb, above(sealedCall{other, other}, 4), approveRetired, &types.Receipt{}); err == nil ||
		!strings.Contains(err.Error(), "retired") {
		t.Fatalf("approving the retired key above the checkpoint = %v", err)
	}

	// Without the field (every chain without an amendment, and every height
	// at or below the checkpoint) nothing changes.
	if err := DispatchModuleCall(sdb, ctxProduced(retired, retired, 5, 41, sched), approveData, &types.Receipt{}); err != nil {
		t.Fatalf("historical rule: an active validator approves: %v", err)
	}
}

// sealedCall is a module call by addr inside a block sealed by producer.
type sealedCall struct{ addr, producer qcrypto.Address }
