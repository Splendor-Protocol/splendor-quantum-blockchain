package consensus

import (
	"encoding/json"
	"errors"
	"math/big"
	"testing"

	"github.com/splendor-protocol/splendor-quantum-blockchain/core/block"
	qcrypto "github.com/splendor-protocol/splendor-quantum-blockchain/core/crypto"
	"github.com/splendor-protocol/splendor-quantum-blockchain/core/forks"
	"github.com/splendor-protocol/splendor-quantum-blockchain/core/mempool"
	"github.com/splendor-protocol/splendor-quantum-blockchain/core/types"
	"github.com/splendor-protocol/splendor-quantum-blockchain/vm"
)

// Of what the builder left out, only what can never apply is handed to the
// pool to drop; a nonce gap stays, since it clears by itself.
func TestOnlyUnappliableSkipsAreDropped(t *testing.T) {
	gap := &types.Transaction{Nonce: 7}
	stale := &types.Transaction{Nonce: 1}
	broke := &types.Transaction{Nonce: 3}
	dead := unappliable([]block.SkippedTx{
		{Tx: gap, Err: block.ErrNonceGap},
		{Tx: stale, Err: types.ErrInvalidNonce},
		{Tx: broke, Err: errors.New("insufficient balance")},
	})
	if len(dead) != 2 || dead[0] != stale || dead[1] != broke {
		t.Fatalf("dropping %v, want the stale and the unfunded transaction only", dead)
	}
	if unappliable(nil) != nil {
		t.Fatal("nothing skipped, something to drop")
	}
}

func TestAuthPolicyActivationDropsStaleSingleProposerCandidate(t *testing.T) {
	ex, sdb, pool := newTestChain(t)
	ex.WithForks(forks.Schedule{
		forks.ModuleRevertV1: 1, forks.ValidatorsV1: 1, forks.ValidatorsAdmissionV1: 1,
		forks.AuthPolicyEnrollV1: 2, forks.AuthPolicyAdmissionV1: 3,
	})
	pool.SetAuthPolicyChain(ex)
	producerKey, producerPK, producerAddr := testKey(t)
	senderKey, sender := fundedTestSender(t, sdb)
	solo := New(Config{Address: producerAddr, PrivateKey: producerKey, PublicKey: producerPK}, ex, pool, nil)
	if err := solo.produceBlock(); err != nil {
		t.Fatal(err)
	}
	head, err := ex.LatestBlock()
	if err != nil {
		t.Fatal(err)
	}
	params, err := json.Marshal(map[string]string{"address": (qcrypto.Address{0x55}).String()})
	if err != nil {
		t.Fatal(err)
	}
	data, err := json.Marshal(vm.ModuleCall{Module: "validators", Action: "approve", Params: params})
	if err != nil {
		t.Fatal(err)
	}
	tx := types.NewCall(sender, vm.ModuleRouterAddress, data, big.NewInt(0), big.NewInt(mempool.MinFee), 0, 1_700_000_000)
	if err := tx.Sign(senderKey, true); err != nil {
		t.Fatal(err)
	}
	if err := pool.Add(tx); err != nil {
		t.Fatalf("queue a legacy-format approval before activation: %v", err)
	}
	poolTransfer(t, pool, senderKey, sender, 1, mempool.MinFee)

	// The pool may see a block from another producer without its candidates.
	if _, err := ex.ProduceBlock(nil, producerAddr, producerPK, producerKey, head.Hash, 2); err != nil {
		t.Fatal(err)
	}
	if err := solo.produceBlock(); err != nil {
		t.Fatalf("block production at the activation height: %v", err)
	}
	head, err = ex.LatestBlock()
	if err != nil || head.Header.Height != 3 || len(head.Transactions) != 0 || pool.Size() != 1 {
		t.Fatalf("want an empty height 3 and a retained nonce gap, got block=%v pool=%d err=%v", head, pool.Size(), err)
	}
	poolTransfer(t, pool, senderKey, sender, 0, mempool.MinFee)
	if err := solo.produceBlock(); err != nil {
		t.Fatal(err)
	}
	head, err = ex.LatestBlock()
	if err != nil || len(head.Transactions) != 2 || pool.Size() != 0 {
		t.Fatalf("replacement nonce did not clear the queue: block=%v pool=%d err=%v", head, pool.Size(), err)
	}
}
