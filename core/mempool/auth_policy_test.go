package mempool

import (
	"encoding/json"
	"math/big"
	"strings"
	"testing"

	qcrypto "github.com/splendor-protocol/splendor-quantum-blockchain/core/crypto"
	"github.com/splendor-protocol/splendor-quantum-blockchain/core/forks"
	"github.com/splendor-protocol/splendor-quantum-blockchain/core/types"
	"github.com/splendor-protocol/splendor-quantum-blockchain/vm"
)

type changingPolicySchedule struct{ reads int }

func (c *changingPolicySchedule) Forks() forks.Schedule {
	schedule := forks.Schedule{
		forks.ModuleRevertV1: 1, forks.ValidatorsV1: 1, forks.ValidatorsAdmissionV1: 1, forks.AuthPolicyEnrollV1: 2,
	}
	c.reads++
	if c.reads > 1 {
		schedule[forks.AuthPolicyAdmissionV1] = 3
	}
	return schedule
}

func (c *changingPolicySchedule) GenesisHash() ([32]byte, bool) { return [32]byte{1}, true }

func (c *changingPolicySchedule) SetAdmissionRules(*vm.ModuleContext) error { return nil }

func TestAuthPolicyAdmissionRechecksActivationAtPoolInsert(t *testing.T) {
	m, sdb, from, key := fundedMempool(t)
	t.Cleanup(func() {
		if err := sdb.Close(); err != nil {
			t.Errorf("close state: %v", err)
		}
	})
	if _, err := sdb.CommitWithHeight(2); err != nil {
		t.Fatal(err)
	}
	m.SetAuthPolicyChain(&changingPolicySchedule{})
	params, err := json.Marshal(map[string]string{"address": (qcrypto.Address{2}).String()})
	if err != nil {
		t.Fatal(err)
	}
	calldata, err := json.Marshal(vm.ModuleCall{Module: "validators", Action: "approve", Params: params})
	if err != nil {
		t.Fatal(err)
	}
	tx := types.NewCall(from, vm.ModuleRouterAddress, calldata, big.NewInt(0), big.NewInt(MinFee), 0, 1_700_000_000)
	if err := tx.Sign(key, true); err != nil {
		t.Fatal(err)
	}
	if err := m.Add(tx); err == nil || !strings.Contains(err.Error(), "changed during auth policy validation") || m.Size() != 0 {
		t.Fatalf("activation changed while admitting a legacy call: error=%v pool size=%d", err, m.Size())
	}
	if err := m.Add(tx); err == nil || !strings.Contains(err.Error(), "proof") || m.Size() != 0 {
		t.Fatalf("retry admitted a proofless approval: error=%v pool size=%d", err, m.Size())
	}
}
