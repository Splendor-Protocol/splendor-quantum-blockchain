package block

import (
	"bytes"
	"errors"
	"math/big"
	"strings"
	"testing"
	"time"

	"github.com/splendor-protocol/splendor-quantum-blockchain/core/authpolicy"
	qcrypto "github.com/splendor-protocol/splendor-quantum-blockchain/core/crypto"
	"github.com/splendor-protocol/splendor-quantum-blockchain/core/forks"
	"github.com/splendor-protocol/splendor-quantum-blockchain/core/mempool"
	"github.com/splendor-protocol/splendor-quantum-blockchain/core/state"
	"github.com/splendor-protocol/splendor-quantum-blockchain/core/types"
)

func TestAuthPolicyEnrollmentActivationAndRollback(t *testing.T) {
	genesis := [32]byte{0x35}
	primary, key, err := qcrypto.GenerateKeypair()
	if err != nil {
		t.Fatal(err)
	}
	caller := qcrypto.DeriveAddress(primary)
	secondary, secondKey, err := qcrypto.GenerateSLHKeypair()
	if err != nil {
		t.Fatal(err)
	}
	setup := func() (*Executor, *state.StateDB) {
		t.Helper()
		ex, sdb := newTestExecutor(t)
		t.Cleanup(func() {
			if err := errors.Join(ex.Close(), sdb.Close()); err != nil {
				t.Errorf("close fixture: %v", err)
			}
		})
		ex.WithForks(forks.Schedule{forks.ModuleRevertV1: 1, forks.AuthPolicyEnrollV1: 2}).
			WithGenesisValidatorKey(func() []byte { return primary.Bytes() })
		if err := ex.WithGenesisHash(genesis); err != nil {
			t.Fatal(err)
		}
		acc := types.NewAccount(caller)
		acc.AddBalance(big.NewInt(1_000_000))
		sdb.SetAccount(acc)
		if _, err := sdb.Commit(); err != nil {
			t.Fatal(err)
		}
		return ex, sdb
	}
	producer, producerState := setup()
	follower, followerState := setup()
	publish := func(height uint64, prev [32]byte, enrol *types.Transaction, wantTx int) *types.Block {
		t.Helper()
		block, err := producer.ProduceBlock([]*types.Transaction{enrol}, caller, primary.Bytes(), key, prev, height)
		if err != nil || len(block.Transactions) != wantTx {
			t.Fatalf("produce height %d: block=%v error=%v", height, block, err)
		}
		if err := follower.ExecuteBlock(block); err != nil {
			t.Fatalf("replay height %d: %v", height, err)
		}
		if got, want := followerState.CommittedView(), producerState.CommittedView(); got != want {
			t.Fatalf("replay height %d: follower=%v producer=%v", height, got, want)
		}
		return block
	}
	digest, err := authpolicy.EnrollmentDigest(types.ChainID, genesis, caller, 0, primary.Bytes(), secondary.Bytes())
	if err != nil {
		t.Fatal(err)
	}
	proof, err := qcrypto.SignSLH(secondKey, digest[:], []byte(authpolicy.EnrollmentContext))
	if err != nil {
		t.Fatal(err)
	}
	data := envelope(t, "auth_policy", "enroll", types.AuthPolicyEnrollmentParams{SLHPubKey: secondary.Bytes(), SLHPoP: proof})
	enrol := signedModuleCall(t, caller, key, data, 0)
	pool := mempool.New(10, producerState)
	pool.SetAuthPolicyChain(producer)
	if err := pool.Add(enrol); err == nil || !strings.Contains(err.Error(), forks.AuthPolicyEnrollV1) {
		t.Fatalf("pre-activation admission = %v", err)
	}
	first := publish(1, genesis, enrol, 0)
	acc, err := producerState.CommittedAccount(caller)
	if err != nil || acc.Nonce != 0 || acc.HasPublicKey() {
		t.Fatalf("pre-activation call mutated account: account=%+v err=%v", acc, err)
	}
	_, wrongKey, err := qcrypto.GenerateKeypair()
	if err != nil {
		t.Fatal(err)
	}
	wrong := signedModuleCall(t, caller, wrongKey, data, 0)
	if err := pool.Add(wrong); err == nil || !strings.Contains(err.Error(), "does not match from address") {
		t.Fatalf("wrong outer enrollment key = %v", err)
	}
	snapshot := producerState.Snapshot()
	if err := producer.executeTx(enrol, 2, time.Now().Unix(), caller, &types.Receipt{}); err != nil {
		t.Fatalf("enrollment overlay: %v", err)
	}
	if got, err := authpolicy.Load(producerState.GetStorageValue, caller); err != nil || got == nil {
		t.Fatalf("overlay enrollment = %v, %v", got, err)
	}
	if got, err := authpolicy.Load(producerState.GetCommittedStorageValue, caller); err != nil || got != nil {
		t.Fatalf("uncommitted enrollment visible to admission: %v, %v", got, err)
	}
	if err := producerState.RevertToSnapshot(snapshot); err != nil {
		t.Fatal(err)
	}
	if got, err := authpolicy.Load(producerState.GetStorageValue, caller); err != nil || got != nil {
		t.Fatalf("rolled-back enrollment = %v, %v", got, err)
	}
	if err := pool.Add(enrol); err != nil {
		t.Fatalf("activation admission: %v", err)
	}
	block := publish(2, first.Hash, enrol, 1)
	pool.RemoveBlock(block)
	record, err := authpolicy.Load(followerState.GetCommittedStorageValue, caller)
	if err != nil || record == nil || record.Version != 1 || record.Epoch != 1 || record.PolicyID != types.AuthPolicyID ||
		!bytes.Equal(record.MLDSAKey, primary.Bytes()) || !bytes.Equal(record.SLHKey, secondary.Bytes()) {
		t.Fatalf("follower enrollment = %v, %v", record, err)
	}
	duplicate := signedModuleCall(t, caller, key, data, 1)
	if err := pool.Add(duplicate); err == nil || !strings.Contains(err.Error(), "already enrolled") {
		t.Fatalf("duplicate enrollment = %v", err)
	}
}
