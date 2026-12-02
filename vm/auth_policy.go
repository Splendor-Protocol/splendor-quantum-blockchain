package vm

import (
	"encoding/json"
	"fmt"
	"math/big"

	"github.com/splendor-protocol/splendor-quantum-blockchain/core/authpolicy"
	qcrypto "github.com/splendor-protocol/splendor-quantum-blockchain/core/crypto"
	"github.com/splendor-protocol/splendor-quantum-blockchain/core/forks"
	"github.com/splendor-protocol/splendor-quantum-blockchain/core/state"
	"github.com/splendor-protocol/splendor-quantum-blockchain/core/types"
)

// verifiedAuthPolicy carries an already authenticated action to its write
// handler, so execution can reject it before charging a fee or nonce.
type verifiedAuthPolicy struct {
	state        *state.StateDB
	caller       qcrypto.Address
	nonce        uint64
	height       uint64
	calldataHash [32]byte
	enrollment   *types.AuthPolicyRecord
}

// RequiresEnrollmentProof identifies the fork-gated enrollment action.
func RequiresEnrollmentProof(call ModuleCall) bool {
	return call.Module == "auth_policy" && call.Action == "enroll"
}

func parseEnrollmentCall(call ModuleCall, data []byte) (types.AuthPolicyEnrollmentParams, error) {
	if len(data) > types.MaxTxDataBytes {
		return types.AuthPolicyEnrollmentParams{}, fmt.Errorf("auth policy: calldata is %d bytes, maximum %d", len(data), types.MaxTxDataBytes)
	}
	if _, err := authpolicy.StrictObject(data, "module", "action", "params"); err != nil {
		return types.AuthPolicyEnrollmentParams{}, err
	}
	return authpolicy.ParseEnrollment(call.Params)
}

// AuthorizeModuleCall checks authorization in the execution overlay, before
// the executor applies any fees, nonce increments or module writes.
func AuthorizeModuleCall(stateDB *state.StateDB, ctx ModuleContext, data []byte, value *big.Int) (ModuleContext, error) {
	if !ctx.Forks.Active(forks.AuthPolicyEnrollV1, ctx.Height) {
		return ctx, nil
	}
	var call ModuleCall
	if err := json.Unmarshal(data, &call); err != nil {
		return ctx, hard(fmt.Errorf("module call: invalid JSON envelope: %w", err))
	}
	if RequiresEnrollmentProof(call) && value.Sign() != 0 {
		return ctx, hard(fmt.Errorf("auth policy: module call must carry amount 0"))
	}
	return authorizePolicyCall(stateDB, ctx, call, data, false)
}

// ValidateCommittedAuthPolicyCall authenticates a preflighted policy call
// against the committed state and the supplied next block height.
func ValidateCommittedAuthPolicyCall(stateDB *state.StateDB, ctx ModuleContext, call ModuleCall, data []byte) error {
	_, err := authorizePolicyCall(stateDB, ctx, call, data, true)
	return err
}

func authorizePolicyCall(stateDB *state.StateDB, ctx ModuleContext, call ModuleCall, data []byte, committed bool) (ModuleContext, error) {
	if !RequiresEnrollmentProof(call) {
		return ctx, nil
	}
	if err := requireFork(ctx, forks.AuthPolicyEnrollV1); err != nil {
		return ctx, err
	}
	params, err := parseEnrollmentCall(call, data)
	if err != nil {
		return ctx, hard(err)
	}
	read := stateDB.GetStorageValue
	if committed {
		read = stateDB.GetCommittedStorageValue
	}
	record, err := authpolicy.Load(read, ctx.Caller)
	if err != nil {
		return ctx, hard(err)
	}
	if record != nil {
		return ctx, hard(fmt.Errorf("auth policy: caller already enrolled"))
	}
	record, err = authpolicy.EnrollmentRecord(ctx.ChainID, ctx.GenesisHash, ctx.Caller, ctx.Nonce, ctx.PrimaryKey, params)
	if err != nil {
		return ctx, hard(err)
	}
	ctx.authPolicy = &verifiedAuthPolicy{state: stateDB, caller: ctx.Caller, nonce: ctx.Nonce,
		height: ctx.Height, calldataHash: qcrypto.Hash32(data), enrollment: record}
	return ctx, nil
}

func (p *verifiedAuthPolicy) matches(stateDB *state.StateDB, ctx ModuleContext, data []byte) bool {
	return p != nil && p.state == stateDB && p.caller == ctx.Caller && p.nonce == ctx.Nonce &&
		p.height == ctx.Height && p.calldataHash == qcrypto.Hash32(data)
}

func dispatchAuthPolicy(stateDB *state.StateDB, ctx ModuleContext, action string) error {
	switch action {
	case "enroll":
		if ctx.authPolicy == nil || ctx.authPolicy.enrollment == nil {
			return hard(fmt.Errorf("auth policy: enrollment was not authenticated"))
		}
		return authpolicy.Store(stateDB.SetStorageValue, ctx.Caller, ctx.authPolicy.enrollment)
	default:
		return hard(fmt.Errorf("module call: unknown action %q", action))
	}
}
