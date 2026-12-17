package mempool

import (
	"encoding/json"
	"math/big"
	"strings"
	"testing"

	"github.com/splendor-protocol/splendor-quantum-blockchain/core/forks"
	"github.com/splendor-protocol/splendor-quantum-blockchain/core/types"
	"github.com/splendor-protocol/splendor-quantum-blockchain/vm"
)

type staticPolicyChain struct{}

func (staticPolicyChain) Forks() forks.Schedule {
	return forks.Schedule{forks.ModulesV2: 1}
}

func (staticPolicyChain) GenesisHash() ([32]byte, bool) { return [32]byte{1}, true }

func (staticPolicyChain) SetAdmissionRules(*vm.ModuleContext) error { return nil }

func TestChainBackedMempoolRejectsModuleReadAction(t *testing.T) {
	m, sdb, from, key := fundedMempool(t)
	t.Cleanup(func() { _ = sdb.Close() })
	m.SetAuthPolicyChain(staticPolicyChain{})

	params, err := json.Marshal(map[string]string{"owner": from.String()})
	if err != nil {
		t.Fatal(err)
	}
	calldata, err := json.Marshal(vm.ModuleCall{Module: "qrc20", Action: "balance_of", Params: params})
	if err != nil {
		t.Fatal(err)
	}
	tx := types.NewCall(from, vm.ModuleRouterAddress, calldata, big.NewInt(0), big.NewInt(MinFee), 0, 1_700_000_000)
	if err := tx.Sign(key, true); err != nil {
		t.Fatal(err)
	}
	if err := m.Add(tx); err == nil || !strings.Contains(err.Error(), "read action") {
		t.Fatalf("read action admission: %v", err)
	}
	if m.Size() != 0 {
		t.Fatalf("rejected module call entered the pool (size %d)", m.Size())
	}
}

func TestMempoolWithoutChainStillAdmitsForLegacyCallers(t *testing.T) {
	m, sdb, from, key := fundedMempool(t)
	t.Cleanup(func() { _ = sdb.Close() })

	params, err := json.Marshal(map[string]string{"owner": from.String()})
	if err != nil {
		t.Fatal(err)
	}
	calldata, err := json.Marshal(vm.ModuleCall{Module: "qrc20", Action: "balance_of", Params: params})
	if err != nil {
		t.Fatal(err)
	}
	tx := types.NewCall(from, vm.ModuleRouterAddress, calldata, big.NewInt(0), big.NewInt(MinFee), 0, 1_700_000_000)
	if err := tx.Sign(key, true); err != nil {
		t.Fatal(err)
	}
	if err := m.Add(tx); err != nil {
		t.Fatalf("chainless mempool rejected a call that older embedders admitted: %v", err)
	}
}
