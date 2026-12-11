package block

import (
	"fmt"
	"math/big"
	"testing"
	"time"

	"github.com/splendor-protocol/splendor-quantum-blockchain/compiler"
	qcrypto "github.com/splendor-protocol/splendor-quantum-blockchain/core/crypto"
	"github.com/splendor-protocol/splendor-quantum-blockchain/core/forks"
	"github.com/splendor-protocol/splendor-quantum-blockchain/core/state"
	"github.com/splendor-protocol/splendor-quantum-blockchain/core/types"
	"github.com/splendor-protocol/splendor-quantum-blockchain/vm"
)

func TestNativeAssetPayoutAndReplay(t *testing.T) {
	issueKey, signer, err := qcrypto.GenerateKeypair()
	if err != nil {
		t.Fatal(err)
	}
	issuer := qcrypto.DeriveAddress(issueKey)
	validator, validatorKey, err := qcrypto.GenerateKeypair()
	if err != nil {
		t.Fatal(err)
	}
	producer := qcrypto.DeriveAddress(validator)
	receiver := testAddr(0x32)
	schedule := forks.Schedule{forks.ModuleRevertV1: 1, forks.QRC20V2: 1, forks.VMGasV1: 1, forks.VMCallV1: 1, forks.VMRevertV1: 1, forks.VMNativeAssetsV1: 2, forks.ReceiptRootV1: 2}
	if err := schedule.Validate(); err != nil {
		t.Fatal(err)
	}
	newNode := func() (*Executor, *state.StateDB, *receiptSink) {
		ex, db := newTestExecutor(t)
		t.Cleanup(func() {
			if err := ex.Close(); err != nil {
				t.Error(err)
			}
			if err := db.Close(); err != nil {
				t.Error(err)
			}
		})
		sink := &receiptSink{}
		ex.WithForks(schedule).WithTxIndex(sink)
		fund(t, db, issuer, 4_000_000)
		return ex, db, sink
	}
	ex, db, sink := newNode()
	follower, replayDB, replayReceipts := newNode()
	compiled, err := compiler.Compile(`contract Reserve {
		uint256 paid;
		function issue(address asset, address recipient, uint256 units) private { qrc20Transfer(asset, recipient, units); }
		function pay(address asset, address recipient, uint256 units, uint256 accept) public {
			paid = paid + units;
			issue(asset,recipient,units);
			require(accept == 1);
		}
		function funds(address asset, address account) public view returns (uint256) { return qrc20Balance(asset,account); }
	}`)
	if err != nil {
		t.Fatal(err)
	}
	methods := map[string]compiler.ABIFunction{}
	for _, fn := range compiled.Functions {
		methods[fn.Name] = fn
	}
	if len(methods) != 2 || methods["pay"].Name != "pay" || methods["funds"].Name != "funds" {
		t.Fatalf("unexpected public interface: %v", methods)
	}
	reserve := deployAddr(issuer, 0)
	assetAt := func(n uint64) qcrypto.Address {
		return qcrypto.Address(qcrypto.Hash32(append(issuer[:], []byte(fmt.Sprintf("%dqrc20", n))...)))
	}
	legacy, fixed := assetAt(1), assetAt(4)
	var nonce uint64 = 1
	module := func(action string, params any) *types.Transaction {
		tx := signedModuleCall(t, issuer, signer, envelope(t, "qrc20", action, params), nonce)
		nonce++
		return tx
	}
	deployAsset := func(action string) *types.Transaction {
		return module(action, map[string]any{"name": "Local reserve unit", "symbol": "TST", "decimals": 8, "total_supply": "100", "max_supply": "100"})
	}
	transfer := func(asset qcrypto.Address, amount string) *types.Transaction {
		return module("transfer", map[string]string{"token": asset.String(), "to": reserve.String(), "amount": amount})
	}
	word := func(a qcrypto.Address) *big.Int { return new(big.Int).SetBytes(a[:]) }
	pay := func(asset qcrypto.Address, amount, accept int64) *types.Transaction {
		data, err := compiler.EncodeCall(methods["pay"], word(asset), word(receiver), big.NewInt(amount), big.NewInt(accept))
		if err != nil {
			t.Fatal(err)
		}
		tx := types.NewCall(issuer, reserve, data, big.NewInt(0), big.NewInt(testFee), nonce, time.Now().Unix())
		nonce++
		if err := tx.Sign(signer, true); err != nil {
			t.Fatal(err)
		}
		return tx
	}
	var prev [32]byte
	var height uint64
	blockWith := func(txs []*types.Transaction, want ...types.TxStatus) {
		t.Helper()
		offset := len(sink.receipts)
		height++
		b, err := ex.ProduceBlock(txs, producer, validator.Bytes(), validatorKey, prev, height)
		if err != nil {
			t.Fatal(err)
		}
		if len(b.Transactions) != len(txs) {
			t.Fatalf("height %d included %d/%d", height, len(b.Transactions), len(txs))
		}
		if err := follower.ExecuteBlock(b); err != nil {
			t.Fatalf("independent replay: %v", err)
		}
		prev = b.Hash
		if height == 2 {
			for i := range txs {
				proof, err := ex.ReceiptProof(height, uint32(i))
				if err != nil || proof.Verify(b.Header) != nil {
					t.Fatalf("receipt proof %d: %v", i, err)
				}
				proof.Outcome.GasUsed++
				if proof.Verify(b.Header) == nil {
					t.Fatal("incorrect gas matched header")
				}
			}
		} else if b.Header.ReceiptRoot != ([32]byte{}) {
			t.Fatal("unexpected historical receipt commitment")
		}
		for i, status := range want {
			r, rr := sink.receipts[offset+i], replayReceipts.receipts[offset+i]
			hash, err := txs[i].FullHash()
			if err != nil || r.TxHash != hash || rr.TxHash != hash || r.Status != status || rr.Status != status || len(r.Logs) != len(rr.Logs) {
				t.Fatalf("height %d tx %d: got %d/%d, want %d: %s", height, i, r.Status, rr.Status, status, r.Error)
			}
			if status == types.TxStatusFailed && len(r.Logs) != 0 {
				t.Fatal("failed transaction retained logs")
			}
		}
		pr, err := db.StateRoot()
		if err != nil {
			t.Fatal(err)
		}
		fr, err := replayDB.StateRoot()
		if err != nil || fr != pr || pr != b.Header.StateRoot {
			t.Fatal("state roots disagree")
		}
	}
	const ok, failed = types.TxStatusSuccess, types.TxStatusFailed
	blockWith([]*types.Transaction{signedDeploy(t, issuer, signer, compiled.Bytecode, 0), deployAsset("deploy"), transfer(legacy, "50"), pay(legacy, 1, 1)}, ok, ok, ok, failed)
	blockWith([]*types.Transaction{deployAsset("deploy_fixed"), transfer(fixed, "100"), pay(fixed, 30, 1), pay(fixed, 71, 1), pay(fixed, 11, 0), pay(legacy, 5, 1), module("mint", map[string]string{"token": fixed.String(), "to": issuer.String(), "amount": "1"}), module("pause", map[string]string{"token": fixed.String()})}, ok, ok, ok, failed, failed, ok, failed, failed)
	for _, node := range []*state.StateDB{db, replayDB} {
		for _, check := range []struct {
			token, who qcrypto.Address
			want       int64
		}{
			{fixed, reserve, 70}, {fixed, receiver, 30}, {fixed, issuer, 0}, {legacy, reserve, 45}, {legacy, receiver, 5}, {legacy, issuer, 50},
		} {
			bal, err := vm.NewQRC20Token(node, check.token).BalanceOf(check.who)
			if err != nil || bal.Cmp(big.NewInt(check.want)) != 0 {
				t.Fatalf("balance = %v, want %d: %v", bal, check.want, err)
			}
		}
		v, err := node.GetStorageValue(reserve, [32]byte{})
		if err != nil || new(big.Int).SetBytes(v).Int64() != 35 {
			t.Fatalf("payout accounting = %x, want 35: %v", v, err)
		}
		token := vm.NewQRC20Token(node, fixed)
		owner, err := token.Owner()
		if err != nil || !owner.IsZero() {
			t.Fatalf("fixed issuer retained owner %v", owner)
		}
		total, err := token.TotalSupply()
		if err != nil || total.Cmp(big.NewInt(100)) != 0 {
			t.Fatalf("outstanding supply = %v", total)
		}
		// A burn creates room below the cap. The fixed issue still has no authority to refill it.
		rev := node.Snapshot()
		if err := token.Burn(receiver, big.NewInt(1)); err != nil {
			t.Fatal(err)
		}
		if token.Mint(issuer, receiver, big.NewInt(1)) == nil || token.Mint(qcrypto.Address{}, receiver, big.NewInt(1)) == nil {
			t.Fatal("fixed supply reissued after burn")
		}
		if err := node.RevertToSnapshot(rev); err != nil {
			t.Fatal(err)
		}
		engine := vm.NewEngine(node)
		engine.SetNativeAssetRules(func(uint64) bool { return true })
		data, err := compiler.EncodeCall(methods["funds"], word(fixed), word(reserve))
		if err != nil {
			t.Fatal(err)
		}
		res, err := engine.CallWithContext(issuer, issuer, reserve, data, big.NewInt(0), height, 0, true)
		if err != nil || res.Err != nil || new(big.Int).SetBytes(res.ReturnValue).Int64() != 70 {
			t.Fatalf("static native balance query: %+v %v", res, err)
		}
	}
	rc := sink.receipts[6]
	if len(rc.Logs) != 1 {
		t.Fatalf("payout logs = %d", len(rc.Logs))
	}
	log := rc.Logs[0]
	if log.Address != fixed || len(log.Topics) != 3 || log.Topics[0] != vm.TopicTransfer || log.Topics[1] != [32]byte(reserve) || log.Topics[2] != [32]byte(receiver) || new(big.Int).SetBytes(log.Data).Int64() != 30 || log.TxHash != rc.TxHash {
		t.Fatalf("native Transfer does not identify the transfer correctly: %+v", log)
	}
}
