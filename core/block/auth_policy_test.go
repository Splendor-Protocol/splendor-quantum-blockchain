package block

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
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
	"github.com/splendor-protocol/splendor-quantum-blockchain/vm"
)

func TestAuthPolicyConsensusLifecycle(t *testing.T) {
	schedule := forks.Schedule{
		forks.ModuleRevertV1: 1, forks.ValidatorsV1: 1, forks.ValidatorsAdmissionV1: 1,
		forks.ModulesV2: 1, forks.AuthPolicyEnrollV1: 3, forks.AuthPolicyAdmissionV1: 5,
	}
	if err := schedule.Validate(); err != nil {
		t.Fatal(err)
	}
	genesis := [32]byte{0xea}
	primaryPub, primary, err := qcrypto.GenerateKeypair()
	if err != nil {
		t.Fatal(err)
	}
	caller := qcrypto.DeriveAddress(primaryPub)
	secondPub, second, err := qcrypto.GenerateSLHKeypair()
	if err != nil {
		t.Fatal(err)
	}
	joinPub, joinKey, err := qcrypto.GenerateKeypair()
	if err != nil {
		t.Fatal(err)
	}
	joiner := qcrypto.DeriveAddress(joinPub)
	legacyTarget := testAddr(0xb7)

	configure := func(ex *Executor) {
		t.Helper()
		ex.WithForks(schedule).WithGenesisValidatorKey(func() []byte { return primaryPub.Bytes() })
		if err := ex.WithGenesisHash(genesis); err != nil {
			t.Fatal(err)
		}
	}
	initialize := func(sdb *state.StateDB) {
		t.Helper()
		registerValidator(t, sdb, primaryPub)
		acc := types.NewAccount(joiner)
		acc.AddBalance(new(big.Int).Add(vm.ValidatorBond(), big.NewInt(1_000_000)))
		sdb.SetAccount(acc)
		if _, err := sdb.Commit(); err != nil {
			t.Fatal(err)
		}
	}

	producer, producerState := newTestExecutor(t)
	t.Cleanup(func() {
		if err := errors.Join(producer.Close(), producerState.Close()); err != nil {
			t.Errorf("close producer: %v", err)
		}
	})
	configure(producer)
	initialize(producerState)
	followerChainPath, followerStatePath := t.TempDir(), t.TempDir()
	followerState, err := state.NewStateDB(followerStatePath)
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if followerState != nil {
			if err := followerState.Close(); err != nil {
				t.Errorf("close follower state: %v", err)
			}
		}
	}()
	follower, err := NewExecutor(followerState, followerChainPath)
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if follower != nil {
			if err := follower.Close(); err != nil {
				t.Errorf("close follower chain: %v", err)
			}
		}
	}()
	configure(follower)
	initialize(followerState)

	head := genesis
	publish := func(height uint64, want int, txs ...*types.Transaction) *types.Block {
		t.Helper()
		block, err := producer.ProduceBlock(txs, caller, primaryPub.Bytes(), primary, head, height)
		if err != nil || len(block.Transactions) != want {
			t.Fatalf("produce height %d with %d applied transactions: block=%v err=%v", height, want, block, err)
		}
		if err := follower.ExecuteBlock(block); err != nil {
			t.Fatalf("replay height %d: %v", height, err)
		}
		if a, b := producerState.CommittedView(), followerState.CommittedView(); a != b {
			t.Fatalf("producer %v and follower %v diverged at height %d", a, b, height)
		}
		head = block.Hash
		return block
	}

	enrollDigest, err := authpolicy.EnrollmentDigest(types.ChainID, genesis, caller, 0, primaryPub.Bytes(), secondPub.Bytes())
	if err != nil {
		t.Fatal(err)
	}
	pop, err := qcrypto.SignSLH(second, enrollDigest[:], []byte(authpolicy.EnrollmentContext))
	if err != nil {
		t.Fatal(err)
	}
	enrollment := func(pk, pop []byte, nonce uint64) *types.Transaction {
		return signedModuleCall(t, caller, primary, envelope(t, "auth_policy", "enroll",
			types.AuthPolicyEnrollmentParams{SLHPubKey: pk, SLHPoP: pop}), nonce)
	}
	enroll := enrollment(secondPub.Bytes(), pop, 0)

	publish(1, 0)
	pool := mempool.New(10, producerState)
	pool.SetAuthPolicyChain(producer)
	if err := pool.Add(enroll); err == nil || !strings.Contains(err.Error(), forks.AuthPolicyEnrollV1) {
		t.Fatalf("early enrollment admission returned %v", err)
	}
	publish(2, 0, enroll)
	if acc, _ := producerState.CommittedAccount(caller); acc.HasPublicKey() || acc.Nonce != 0 {
		t.Fatal("rejected first-use enrollment changed caller account")
	}
	wrongPub := append([]byte(nil), secondPub.Bytes()...)
	wrongPub[0] ^= 1
	if err := pool.Add(enrollment(wrongPub, pop, 0)); err == nil || !strings.Contains(err.Error(), "proof of possession") {
		t.Fatalf("substituted secondary key returned %v", err)
	}
	if err := pool.Add(enrollment(secondPub.Bytes(), pop, 1)); err == nil || !strings.Contains(err.Error(), "proof of possession") {
		t.Fatalf("substituted enrollment nonce returned %v", err)
	}
	start := time.Now()
	if err := pool.Add(enroll); err != nil {
		t.Fatalf("first-use enrollment admission: %v", err)
	}
	enrollmentAdmissionCost := time.Since(start)
	block3 := publish(3, 1, enroll)
	pool.RemoveBlock(block3)
	record, err := authpolicy.Load(producerState.GetCommittedStorageValue, caller)
	if err != nil || record == nil || record.Epoch != 1 || record.PolicyID != types.AuthPolicyID ||
		!bytes.Equal(record.MLDSAKey, primaryPub.Bytes()) || !bytes.Equal(record.SLHKey, secondPub.Bytes()) {
		t.Fatalf("committed enrollment: %v, %v", record, err)
	}
	if err := pool.Add(enrollment(secondPub.Bytes(), pop, 1)); err == nil || !strings.Contains(err.Error(), "already enrolled") {
		t.Fatalf("duplicate enrollment returned %v", err)
	}

	legacy := func(nonce uint64) *types.Transaction {
		return signedModuleCall(t, caller, primary, envelope(t, "validators", "approve",
			map[string]string{"address": legacyTarget.String()}), nonce)
	}
	legacyApproval := legacy(1)
	if err := pool.Add(legacyApproval); err != nil {
		t.Fatalf("legacy approval admission before activation: %v", err)
	}
	block4 := publish(4, 1, legacyApproval)
	pool.RemoveBlock(block4)
	if err := pool.Add(legacy(2)); err == nil || !strings.Contains(err.Error(), "proof") {
		t.Fatalf("legacy approval admission at activation returned %v", err)
	}
	registry := vm.NewStakingContract(producerState, vm.ValidatorsModuleAddress()).CommittedView()
	if ok, err := registry.IsApproved(legacyTarget); err != nil || !ok {
		t.Fatalf("legacy approval was not applied: %v, %v", ok, err)
	}

	proofs := func(action string, nonce, expiry uint64, target qcrypto.Address) types.AuthPolicyAdmissionProof {
		t.Helper()
		digest, err := authpolicy.AdmissionDigest(types.ChainID, genesis, caller, 1, nonce, action, target, expiry)
		if err != nil {
			t.Fatal(err)
		}
		sigM, err := qcrypto.Sign(primary, digest[:], []byte(authpolicy.AdmissionContext))
		if err != nil {
			t.Fatal(err)
		}
		sigS, err := qcrypto.SignSLH(second, digest[:], []byte(authpolicy.AdmissionContext))
		if err != nil {
			t.Fatal(err)
		}
		return types.AuthPolicyAdmissionProof{Epoch: 1, ExpiryHeight: expiry, SigMLDSA: sigM, SigSLH: sigS}
	}
	approval := func(action string, nonce uint64, target qcrypto.Address, proof types.AuthPolicyAdmissionProof) *types.Transaction {
		return signedModuleCall(t, caller, primary, envelope(t, "validators", action,
			types.ValidatorAdmissionParams{Address: target.String(), Proof: proof}), nonce)
	}
	proof := proofs("approve", 2, 5, joiner)
	stale, expired, badML, badSLH := proof, proof, proof, proof
	stale.Epoch = 2
	expired.ExpiryHeight = 4
	badML.SigMLDSA = make([]byte, qcrypto.SignatureSize)
	badSLH.SigSLH = make([]byte, qcrypto.SLHSignatureSize)
	approve := approval("approve", 2, joiner, proof)
	nonzero := types.NewCall(caller, vm.ModuleRouterAddress, approve.Data, big.NewInt(1), approve.Fee, approve.Nonce, approve.Timestamp)
	if err := nonzero.Sign(primary, false); err != nil {
		t.Fatal(err)
	}
	legacyRevoke := signedModuleCall(t, caller, primary, envelope(t, "validators", "revoke",
		map[string]string{"address": joiner.String()}), 2)
	trailingData := append(bytes.Clone(approve.Data), []byte("{}")...)
	trailing := signedModuleCall(t, caller, primary, trailingData, 2)
	before := followerState.CommittedView()
	for _, tc := range []struct {
		name string
		tx   *types.Transaction
		want string
	}{
		{"missing proof", legacy(2), "proof"},
		{"missing revoke proof", legacyRevoke, "proof"},
		{"nonzero call value", nonzero, "amount 0"},
		{"stale epoch", approval("approve", 2, joiner, stale), "epoch"},
		{"expired", approval("approve", 2, joiner, expired), "expired"},
		{"changed action", approval("revoke", 2, joiner, proof), "signature"},
		{"changed address", approval("approve", 2, legacyTarget, proof), "signature"},
		{"invalid ML-DSA", approval("approve", 2, joiner, badML), "ML-DSA"},
		{"invalid SLH-DSA", approval("approve", 2, joiner, badSLH), "SLH-DSA"},
		{"trailing envelope", trailing, "invalid JSON envelope"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if err := pool.Add(tc.tx); err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("admission returned %v, want %q", err, tc.want)
			}
			candidate := forgeBlock(t, []*types.Transaction{tc.tx}, caller, primary, 5, head)
			candidate.ValidatorPubKey = primaryPub.Bytes()
			if err := follower.ValidateProposal(candidate); err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("signed candidate skipping admission returned %v, want %q", err, tc.want)
			}
			if err := follower.ExecuteBlock(candidate); err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("follower application returned %v, want %q", err, tc.want)
			}
			if followerState.CommittedView() != before || followerState.HasPendingWrites() {
				t.Fatal("invalid signed candidate changed the follower state")
			}
		})
	}

	start = time.Now()
	if err := pool.Add(approve); err != nil {
		t.Fatalf("valid dual proof at inclusive expiry: %v", err)
	}
	approvalAdmissionCost := time.Since(start)
	register := signedModuleCall(t, joiner, joinKey, envelope(t, "validators", "register",
		map[string]string{"pubkey": fmt.Sprintf("%x", joinPub.Bytes())}), 0)
	start = time.Now()
	block5 := publish(5, 2, legacy(2), approve, register)
	approvalExecutionCost := time.Since(start)
	pool.RemoveBlock(block5)
	if active, err := registry.IsActive(joiner); err != nil || !active {
		t.Fatalf("dual approval did not allow registration in the same block: %v, %v", active, err)
	}

	if err := follower.Close(); err != nil {
		t.Fatal(err)
	}
	follower = nil
	if err := followerState.Close(); err != nil {
		t.Fatal(err)
	}
	followerState, err = state.NewStateDB(followerStatePath)
	if err != nil {
		t.Fatal(err)
	}
	follower, err = NewExecutor(followerState, followerChainPath)
	if err != nil {
		t.Fatal(err)
	}
	configure(follower)
	revoke := approval("revoke", 3, joiner, proofs("revoke", 3, 6, joiner))
	if err := pool.Add(revoke); err != nil {
		t.Fatalf("valid revoke admission: %v", err)
	}

	joiningEnrollDigest, err := authpolicy.EnrollmentDigest(types.ChainID, genesis, joiner, 1, joinPub.Bytes(), secondPub.Bytes())
	if err != nil {
		t.Fatal(err)
	}
	joiningPoP, err := qcrypto.SignSLH(second, joiningEnrollDigest[:], []byte(authpolicy.EnrollmentContext))
	if err != nil {
		t.Fatal(err)
	}
	joiningEnroll := signedModuleCall(t, joiner, joinKey, envelope(t, "auth_policy", "enroll",
		types.AuthPolicyEnrollmentParams{SLHPubKey: secondPub.Bytes(), SLHPoP: joiningPoP}), 1)
	joiningDigest, err := authpolicy.AdmissionDigest(types.ChainID, genesis, joiner, 1, 2, "approve", legacyTarget, 6)
	if err != nil {
		t.Fatal(err)
	}
	joiningSigM, err := qcrypto.Sign(joinKey, joiningDigest[:], []byte(authpolicy.AdmissionContext))
	if err != nil {
		t.Fatal(err)
	}
	joiningSigS, err := qcrypto.SignSLH(second, joiningDigest[:], []byte(authpolicy.AdmissionContext))
	if err != nil {
		t.Fatal(err)
	}
	joiningApprove := signedModuleCall(t, joiner, joinKey, envelope(t, "validators", "approve",
		types.ValidatorAdmissionParams{Address: legacyTarget.String(), Proof: types.AuthPolicyAdmissionProof{
			Epoch: 1, ExpiryHeight: 6, SigMLDSA: joiningSigM, SigSLH: joiningSigS,
		}}), 2)
	if err := pool.Add(joiningApprove); err == nil || !strings.Contains(err.Error(), "no enrolled policy") {
		t.Fatalf("unenrolled active validator admission returned %v", err)
	}
	pending := producerState.Snapshot()
	if err := producer.executeTx(joiningEnroll, 6, time.Now().Unix(), caller, &types.Receipt{}); err != nil {
		t.Fatalf("stage enrollment: %v", err)
	}
	if err := pool.Add(joiningApprove); err == nil || !strings.Contains(err.Error(), "no enrolled policy") {
		t.Fatalf("admission saw a speculative enrollment: %v", err)
	}
	if err := producerState.RevertToSnapshot(pending); err != nil {
		t.Fatal(err)
	}
	if rec, err := authpolicy.Load(producerState.GetStorageValue, joiner); err != nil || rec != nil {
		t.Fatalf("enrollment survived execution rollback: %v, %v", rec, err)
	}
	block6 := publish(6, 3, revoke, joiningEnroll, joiningApprove)
	pool.RemoveBlock(block6)
	if approved, err := registry.IsApproved(joiner); err != nil || approved {
		t.Fatalf("dual revoke did not remove approval: %v, %v", approved, err)
	}
	// The caller is authorized under the committed view, then exits before
	// the approval's turn in the proposed block.
	approveAfterExit := approval("approve", 5, joiner, proofs("approve", 5, 7, joiner))
	if err := pool.Add(approveAfterExit); err != nil {
		t.Fatalf("committed active validator was refused: %v", err)
	}
	exit := signedModuleCall(t, caller, primary, envelope(t, "validators", "unregister", map[string]string{}), 4)
	candidate := forgeBlock(t, []*types.Transaction{exit, approveAfterExit}, caller, primary, 7, head)
	candidate.ValidatorPubKey = primaryPub.Bytes()
	if err := follower.ValidateProposal(candidate); err == nil || !strings.Contains(err.Error(), "not an active validator") {
		t.Fatalf("proposal authorized an already-exited validator: %v", err)
	}
	publish(7, 1, exit, approveAfterExit)
	if approved, err := registry.IsApproved(joiner); err != nil || approved {
		t.Fatalf("inactive validator changed approval: %v, %v", approved, err)
	}
	wire, err := json.Marshal(block5)
	if err != nil {
		t.Fatal(err)
	}
	approveJSON, err := json.Marshal(approve)
	if err != nil {
		t.Fatal(err)
	}
	t.Logf("synthetic enrollment calldata %d bytes, pool admission %s", len(enroll.Data), enrollmentAdmissionCost)
	t.Logf("synthetic dual approval calldata %d bytes, tx JSON %d bytes, approval + registration block JSON %d bytes, pool admission %s, producer + follower execution %s",
		len(approve.Data), len(approveJSON), len(wire), approvalAdmissionCost, approvalExecutionCost)
	if len(approve.Data) > mempool.MaxTxDataBytes || len(approveJSON) > mempool.MaxTxBytes || len(wire) > MaxBlockWireBytes {
		t.Fatal("policy fixture exceeded an existing admission or block size cap")
	}
}
