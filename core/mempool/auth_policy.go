package mempool

import (
	"bytes"
	"encoding/json"
	"fmt"
	"math"

	"github.com/splendor-protocol/splendor-quantum-blockchain/core/state"
	"github.com/splendor-protocol/splendor-quantum-blockchain/core/types"
	"github.com/splendor-protocol/splendor-quantum-blockchain/vm"
)

type authPolicyAdmission struct {
	call    vm.ModuleCall
	context vm.ModuleContext
	state   state.CommittedView
	account *types.Account
}

// authPolicyAdmission runs under the pool lock. Both HTTP and sealed peer
// ingress call Add, so neither can bypass the next-block policy preflight.
func (m *Mempool) authPolicyAdmission(tx *types.Transaction) (*authPolicyAdmission, error) {
	if m.chain == nil || tx.Type != types.TxCall || tx.To != vm.ModuleRouterAddress {
		return nil, nil
	}
	schedule := m.chain.Forks()
	head := m.state.CommittedView()
	if head.Height == math.MaxUint64 {
		return nil, fmt.Errorf("cannot admit a module call past the maximum block height")
	}
	nextHeight := head.Height + 1
	var call vm.ModuleCall
	// Identify the first envelope without treating trailing data as a
	// routing change. Preflight below rejects the trailing data when this
	// is a protected call.
	decoder := json.NewDecoder(bytes.NewReader(tx.Data))
	if err := decoder.Decode(&call); err != nil {
		return nil, nil
	}
	ctx := vm.ModuleContext{Caller: tx.From, Nonce: tx.Nonce, Height: nextHeight, Forks: schedule, ChainID: tx.ChainID}
	// The admission preflight applies the same retired-key rule execution
	// will, so the pool does not admit and relay what the next block refuses.
	if r, ok := m.chain.(retiredValidatorChain); ok {
		ctx.RetiredValidator = r.RetiredValidatorAt(nextHeight)
	}
	if !vm.RequiresAuthPolicy(call, schedule, nextHeight) {
		if vm.IsValidatorAdmissionAction(call) {
			// Recheck the head even when the candidate was initially evaluated
			// under legacy rules. A block may commit during outer verification.
			return &authPolicyAdmission{call: call, context: ctx, state: head}, nil
		}
		return nil, nil
	}
	call, err := vm.PreflightModuleCall(tx.Data, schedule, nextHeight)
	if err != nil {
		return nil, err
	}
	genesisHash, known := m.chain.GenesisHash()
	if !known {
		return nil, fmt.Errorf("auth policy: trusted genesis hash is unavailable")
	}
	account, err := m.state.CommittedAccountView(tx.From)
	if err != nil {
		return nil, err
	}
	if account.Root != head.Root || account.Height != head.Height || account.HeightKnown != head.HeightKnown {
		return nil, fmt.Errorf("chain state changed during auth policy validation")
	}
	ctx.GenesisHash = genesisHash
	return &authPolicyAdmission{call: call, context: ctx, state: head, account: account.Account}, nil
}
