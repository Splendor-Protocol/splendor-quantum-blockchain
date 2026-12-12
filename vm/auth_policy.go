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

type authPolicyCall struct {
	enrollment *types.AuthPolicyEnrollmentParams
	target     qcrypto.Address
	proof      types.AuthPolicyAdmissionProof
}

// verifiedAuthPolicy carries an already authenticated action to its write
// handler, so execution can reject it before charging a fee or nonce.
type verifiedAuthPolicy struct {
	state        *state.StateDB
	caller       qcrypto.Address
	nonce        uint64
	height       uint64
	calldataHash [32]byte
	enrollment   *types.AuthPolicyRecord
	target       qcrypto.Address
}

// RequiresAuthPolicy reports whether a module call has a policy proof at
// this height. Enrollment always carries one and has its own activation gate.
func RequiresAuthPolicy(call ModuleCall, schedule forks.Schedule, height uint64) bool {
	return call.Module == "auth_policy" && call.Action == "enroll" ||
		IsValidatorAdmissionAction(call) && schedule.Active(forks.AuthPolicyAdmissionV1, height)
}

func IsValidatorAdmissionAction(call ModuleCall) bool {
	return call.Module == "validators" && (call.Action == "approve" || call.Action == "revoke")
}

func parseAuthPolicyCall(call ModuleCall, data []byte, schedule forks.Schedule, height uint64) (*authPolicyCall, error) {
	if !RequiresAuthPolicy(call, schedule, height) {
		return nil, nil
	}
	if len(data) > types.MaxTxDataBytes {
		return nil, fmt.Errorf("auth policy: calldata is %d bytes, maximum %d", len(data), types.MaxTxDataBytes)
	}
	if _, err := authpolicy.StrictObject(data, "module", "action", "params"); err != nil {
		return nil, err
	}
	if call.Module == "auth_policy" {
		enrollment, err := authpolicy.ParseEnrollment(call.Params)
		if err != nil {
			return nil, err
		}
		return &authPolicyCall{enrollment: &enrollment}, nil
	}
	target, proof, err := authpolicy.ParseAdmission(call.Params)
	if err != nil {
		return nil, err
	}
	if height > proof.ExpiryHeight {
		return nil, fmt.Errorf("auth policy: admission proof expired")
	}
	return &authPolicyCall{target: target, proof: proof}, nil
}

// AuthorizeModuleCall checks authorization in the execution overlay, before
// the executor applies any fees, nonce increments or module writes.
func AuthorizeModuleCall(stateDB *state.StateDB, ctx ModuleContext, data []byte, value *big.Int) (ModuleContext, error) {
	if !ctx.Forks.Active(forks.AuthPolicyEnrollV1, ctx.Height) &&
		!ctx.Forks.Active(forks.AuthPolicyAdmissionV1, ctx.Height) {
		return ctx, nil
	}
	var call ModuleCall
	if err := json.Unmarshal(data, &call); err != nil {
		return ctx, hard(fmt.Errorf("module call: invalid JSON envelope: %w", err))
	}
	if RequiresAuthPolicy(call, ctx.Forks, ctx.Height) && value.Sign() != 0 {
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
	if !RequiresAuthPolicy(call, ctx.Forks, ctx.Height) {
		return ctx, nil
	}
	if call.Module == "auth_policy" {
		if err := requireFork(ctx, forks.AuthPolicyEnrollV1); err != nil {
			return ctx, err
		}
	}
	parsed, err := parseAuthPolicyCall(call, data, ctx.Forks, ctx.Height)
	if err != nil {
		return ctx, hard(err)
	}
	read := stateDB.GetStorageValue
	registry := NewStakingContract(stateDB, ValidatorsModuleAddress())
	if committed {
		read = stateDB.GetCommittedStorageValue
		registry = registry.CommittedView()
	}
	record, err := authpolicy.Load(read, ctx.Caller)
	if err != nil {
		return ctx, hard(err)
	}
	checked := &verifiedAuthPolicy{
		state: stateDB, caller: ctx.Caller, nonce: ctx.Nonce, height: ctx.Height,
		calldataHash: qcrypto.Hash32(data), target: parsed.target,
	}
	if parsed.enrollment != nil {
		if record != nil {
			return ctx, hard(fmt.Errorf("auth policy: caller already enrolled"))
		}
		checked.enrollment, err = authpolicy.EnrollmentRecord(ctx.ChainID, ctx.GenesisHash, ctx.Caller, ctx.Nonce, ctx.PrimaryKey, *parsed.enrollment)
	} else {
		if !ctx.RetiredValidator.IsZero() && ctx.Caller == ctx.RetiredValidator {
			return ctx, hard(fmt.Errorf("auth policy: %s is the genesis validator retired by the validator authority amendment", ctx.Caller))
		}
		if ctx.Admitters != nil {
			if !mayAdmit(ctx, ctx.Caller) {
				return ctx, hard(fmt.Errorf("auth policy: above the authority checkpoint only the replacement validators may %s", call.Action))
			}
		} else if err := registry.requireActive(ctx.Caller, call.Action); err != nil {
			return ctx, hard(err)
		}
		err = authpolicy.VerifyAdmission(record, ctx.ChainID, ctx.GenesisHash, ctx.Caller, ctx.Nonce, ctx.Height, call.Action, parsed.target, parsed.proof)
	}
	if err != nil {
		return ctx, hard(err)
	}
	ctx.authPolicy = checked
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
