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
	member, memberPK := fundedValidator(t, sdb) // the replacement set
	third, thirdPK := fundedValidator(t, sdb)
	fourth, _ := fundedValidator(t, sdb)

	// Historical rules: the genesis validator self-registers as producer.
	if err := register(t, sdb, ctxProduced(retired, retired, 1, 10, sched), retiredPK); err != nil {
		t.Fatalf("below the checkpoint the producer registers itself: %v", err)
	}
	nonce := uint64(1)
	above := func(caller, producer qcrypto.Address) ModuleContext {
		nonce++
		c := ctxProduced(caller, producer, nonce, 41, sched)
		c.RetiredValidator, c.Admitters = retired, []qcrypto.Address{member}
		return c
	}
	call := func(c ModuleContext, action string, target qcrypto.Address) error {
		data := moduleData(t, "validators", action, map[string]string{"address": target.String()})
		return DispatchModuleCall(sdb, c, data, &types.Receipt{})
	}
	refused := func(what string, err error, want string) {
		t.Helper()
		if err == nil || IsHardModuleError(err) || !strings.Contains(err.Error(), want) {
			t.Fatalf("%s = %v, want a soft refusal naming %q", what, err, want)
		}
	}
	refused("retired key approves", call(above(retired, retired), "approve", member), "retired")
	refused("retired key revokes", call(above(retired, retired), "revoke", member), "retired")
	refused("retired key registers", register(t, sdb, above(retired, retired), retiredPK), "retired")
	if ok, _ := NewStakingContract(sdb, DeployStaking(nil)).IsApproved(member); ok {
		t.Fatal("the retired key's approval landed")
	}

	// Fixed set: a replacement validator approves without being registered;
	// a registered validator outside the set cannot.
	if err := call(above(member, member), "approve", third); err != nil {
		t.Fatalf("an unregistered replacement validator approves: %v", err)
	}
	if err := register(t, sdb, above(third, member), thirdPK); err != nil {
		t.Fatalf("an approved key registers: %v", err)
	}
	refused("registered validator outside the set approves", call(above(third, member), "approve", fourth), "only the replacement validators")
	if err := call(above(member, member), "revoke", third); err != nil {
		t.Fatalf("a replacement validator revokes: %v", err)
	}
	if err := register(t, sdb, above(member, member), memberPK); err != nil {
		t.Fatalf("replacement producer self-registers above the checkpoint: %v", err)
	}
	refused("retired key is approved", call(above(member, member), "approve", retired), "retired")

	// Without the fields (every chain without an amendment, and every height
	// at or below the checkpoint) nothing changes.
	if err := call(ctxProduced(retired, retired, 20, 41, sched), "approve", member); err != nil {
		t.Fatalf("historical rule: an active validator approves: %v", err)
	}
}
