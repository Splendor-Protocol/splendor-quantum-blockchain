package vm

import (
	"math/big"
	"testing"

	qcrypto "github.com/splendor-protocol/splendor-quantum-blockchain/core/crypto"
	"github.com/splendor-protocol/splendor-quantum-blockchain/core/types"
)

func TestNativeInstructionPermissionsAndGas(t *testing.T) {
	db := newTestState(t)
	issuer, reserve, to := addr(1), addr(2), addr(3)
	assetAddr, err := DeployQRC20Capped(db, issuer, "Test", "T", 8, big.NewInt(50), big.NewInt(50), 0)
	if err != nil {
		t.Fatal(err)
	}
	markContract(db, assetAddr)
	token := NewQRC20Token(db, assetAddr)
	if err := token.Transfer(issuer, reserve, big.NewInt(5)); err != nil {
		t.Fatal(err)
	}
	engine := NewEngine(db)
	engine.SetNativeAssetRules(func(height uint64) bool { return height >= 4 })
	payment := func(asset qcrypto.Address, amount byte) []byte {
		code := append([]byte{OpPUSH32}, asset[:]...)
		code = append(code, OpPUSH32)
		code = append(code, to[:]...)
		return append(code, OpPUSH1, amount, OpQRC20Transfer, OpSTOP)
	}
	call := func(asset qcrypto.Address, amount byte, static bool, gas, height uint64) *ExecutionResult {
		return engine.Execute(&ExecutionContext{Contract: reserve, Caller: issuer, Origin: issuer, CallValue: big.NewInt(0), IsStatic: static, BlockHeight: height, Gas: gas, ExplicitGas: true, Code: payment(asset, amount)})
	}
	foreign := addr(0x55)
	acct := types.NewAccount(foreign)
	acct.IsContract = true
	acct.CodeHash = [32]byte{1}
	db.SetAccount(acct)
	for _, test := range []struct {
		name        string
		target      qcrypto.Address
		amount      byte
		static      bool
		gas, height uint64
	}{
		{"preactivation", assetAddr, 1, false, 100000, 3}, {"read-only", assetAddr, 1, true, 100000, 4},
		{"gas ceiling", assetAddr, 1, false, 49999, 4}, {"caller funds unavailable", assetAddr, 6, false, 100000, 4},
		{"bytecode contract", foreign, 1, false, 100000, 4}, {"nonexistent asset", addr(99), 1, false, 100000, 4},
	} {
		t.Run(test.name, func(t *testing.T) {
			r := call(test.target, test.amount, test.static, test.gas, test.height)
			if r.Err == nil || len(r.Logs) != 0 {
				t.Fatal("invalid payment succeeded or emitted an event")
			}
		})
	}
	if err := token.Pause(issuer); err != nil {
		t.Fatal(err)
	}
	if r := call(assetAddr, 1, false, 100000, 4); r.Err == nil {
		t.Fatal("paused asset moved")
	}
	if err := token.Unpause(issuer); err != nil {
		t.Fatal(err)
	}
	if r := call(assetAddr, 5, false, 100000, 4); r.Err != nil || len(r.Logs) != 1 || r.GasUsed < 50000 {
		t.Fatalf("payout %+v", r)
	}
	for account, want := range map[qcrypto.Address]int64{issuer: 45, reserve: 0, to: 5} {
		b, err := token.BalanceOf(account)
		if err != nil || b.Int64() != want {
			t.Fatalf("balance %s, want %d: %v", b, want, err)
		}
	}
}

func TestNativePayoutInNestedCall(t *testing.T) {
	for _, tc := range []struct {
		name     string
		op       byte
		delegate bool
	}{
		{"call", OpCALL, false}, {"delegate", OpDELEGATECALL, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			db := newTestState(t)
			issuer, proxy, library, recipient := addr(0x60), addr(0x61), addr(0x62), addr(0x63)
			asset, err := DeployQRC20Capped(db, issuer, "Local credit", "CR", 8, big.NewInt(100), big.NewInt(100), 0)
			if err != nil {
				t.Fatal(err)
			}
			markContract(db, asset)
			token := NewQRC20Token(db, asset)
			for _, account := range []qcrypto.Address{proxy, library} {
				if err := token.Transfer(issuer, account, big.NewInt(20)); err != nil {
					t.Fatal(err)
				}
			}
			installContract(t, db, library, concat(push32(addrToBig(asset)), push32(addrToBig(recipient)), pushU(7), []byte{OpQRC20Transfer, OpSTOP}), 0)
			installContract(t, db, proxy, callCode(tc.op, library, 0, 150000), 0)
			engine := NewEngine(db)
			engine.SetCallRules(alwaysCallV1)
			engine.SetNativeAssetRules(alwaysCallV1)
			res, err := engine.CallWithContext(issuer, issuer, proxy, nil, big.NewInt(0), 2, 0, false)
			if err != nil || res.Err != nil || len(res.Logs) != 1 {
				t.Fatalf("nested payout: %+v %v", res, err)
			}
			debit, other := library, proxy
			if tc.delegate {
				debit, other = proxy, library
			}
			if res.Logs[0].Address != asset || res.Logs[0].Topics[1] != [32]byte(debit) {
				t.Fatal("unexpected nested transfer emitter or sender")
			}
			for account, want := range map[qcrypto.Address]int64{issuer: 60, debit: 13, other: 20, recipient: 7} {
				got, err := token.BalanceOf(account)
				if err != nil || got.Int64() != want {
					t.Fatalf("%s balance %v, want %d: %v", account, got, want, err)
				}
			}
		})
	}
}
