package vm

import (
	"fmt"
	"math/big"

	qcrypto "github.com/splendor-protocol/splendor-quantum-blockchain/core/crypto"
	"github.com/splendor-protocol/splendor-quantum-blockchain/core/state"
	"github.com/splendor-protocol/splendor-quantum-blockchain/core/types"
)

const (
	assetManaged byte = 1
	assetFixed   byte = 2
)

// The module router owns this registry. Bytecode can only write its own storage.
func assetPolicy(db *state.StateDB, token qcrypto.Address) (byte, error) {
	tag, err := db.GetStorageValue(ModuleRouterAddress, [32]byte(token))
	if err != nil {
		return 0, err
	}
	if len(tag) != 0 {
		if len(tag) != 1 || (tag[0] != assetManaged && tag[0] != assetFixed) {
			return 0, fmt.Errorf("invalid QRC-20 asset record")
		}
		return tag[0], nil
	}
	// Historical native issues have no bytecode and always have a QRC-20
	// owner slot. Ordinary contracts and other native modules do not qualify.
	acct, err := db.GetAccount(token)
	if err != nil {
		return 0, err
	}
	if !acct.IsContract || acct.CodeHash != ([32]byte{}) {
		return 0, nil
	}
	owner, err := NewQRC20Token(db, token).Owner()
	if err != nil || owner.IsZero() {
		return 0, err
	}
	return assetManaged, nil
}

func registerAsset(db *state.StateDB, token qcrypto.Address, policy byte) error {
	acct, err := db.GetAccount(token)
	if err != nil {
		return err
	}
	if acct.IsContract || acct.CodeHash != ([32]byte{}) || acct.Nonce != 0 {
		return fmt.Errorf("QRC-20 address is already in use")
	}
	acct.IsContract = true
	db.SetAccount(acct)
	if policy == assetFixed {
		var noOwner qcrypto.Address
		if err := db.SetStorageValue(token, slotOwner, noOwner[:]); err != nil {
			return err
		}
	}
	return db.SetStorageValue(ModuleRouterAddress, [32]byte(token), []byte{policy})
}

func (e *Engine) runQRC20(ctx *ExecutionContext, stk *stack, op byte) error {
	var amount *big.Int
	if op == OpQRC20Transfer {
		if ctx.IsStatic {
			return fmt.Errorf("QRC20TRANSFER in static context")
		}
		var err error
		amount, err = stk.pop()
		if err != nil {
			return err
		}
	}
	account, err := stk.pop()
	if err != nil {
		return err
	}
	tokenWord, err := stk.pop()
	if err != nil {
		return err
	}
	token, who := bigToAddr(tokenWord), bigToAddr(account)
	policy, err := assetPolicy(e.state, token)
	if err != nil {
		return err
	}
	if policy == 0 {
		return fmt.Errorf("%s is not a native QRC-20", token)
	}
	asset := NewQRC20Token(e.state, token)
	if op == OpQRC20Balance {
		balance, err := asset.BalanceOf(who)
		if err != nil {
			return err
		}
		if balance.BitLen() > WordBits {
			return fmt.Errorf("QRC-20 balance exceeds a VM word")
		}
		return stk.push(balance)
	}
	// CALL and DELEGATECALL already establish the storage identity in ctx.Contract.
	// The instruction has no caller-supplied debit address or owner authority.
	var receipt types.Receipt
	if err := asset.TransferWithEvents(ctx.Contract, who, amount, &receipt); err != nil {
		return err
	}
	ctx.Logs = append(ctx.Logs, receipt.Logs...)
	return nil
}
