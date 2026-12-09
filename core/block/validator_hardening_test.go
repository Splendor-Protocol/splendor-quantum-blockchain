package block

import (
	"strings"
	"testing"

	qcrypto "github.com/splendor-protocol/splendor-quantum-blockchain/core/crypto"
	"github.com/splendor-protocol/splendor-quantum-blockchain/core/forks"
	"github.com/splendor-protocol/splendor-quantum-blockchain/core/types"
)

func TestValidatorsHardeningBootstrapBoundary(t *testing.T) {
	genesis, genesisKey, err := qcrypto.GenerateKeypair()
	if err != nil {
		t.Fatal(err)
	}
	registered, registeredKey, err := qcrypto.GenerateKeypair()
	if err != nil {
		t.Fatal(err)
	}
	genesisAddr := qcrypto.DeriveAddress(genesis)
	legacy := forks.Schedule{
		forks.ModuleRevertV1: 1, forks.ModulesV2: 1, forks.ValidatorsV1: 1,
		forks.MultiValidator: 1, forks.ValidatorsAdmissionV1: 1,
	}
	upgraded := forks.Schedule{
		forks.ModuleRevertV1: 1, forks.ModulesV2: 1, forks.ValidatorsV1: 1,
		forks.MultiValidator: 1, forks.ValidatorsAdmissionV1: 1, forks.ValidatorsHardeningV1: 2,
	}
	configure := func(schedule forks.Schedule) (*Executor, qcrypto.Address) {
		t.Helper()
		ex, sdb := newTestExecutor(t)
		t.Cleanup(func() { _ = sdb.Close() })
		t.Cleanup(func() { _ = ex.Close() })
		ex.SetForks(schedule)
		ex.WithGenesisValidatorKey(genesis.Bytes)
		return ex, registerValidator(t, sdb, registered)
	}
	producer, registeredAddr := configure(legacy)
	follower, _ := configure(upgraded)
	setVote := func(b *types.Block, addr qcrypto.Address, key *qcrypto.PrivateKey) {
		b.Votes = []types.QCVote{signVote(t, b, addr, key)}
		root := types.ComputeQCRoot(b.Votes)
		b.Header.QCRoot = root[:]
	}

	// A pre-activation certificate could use the lone registrant's vote
	// for the genesis producer's block. That history must still replay.
	before, err := producer.BuildProposal(nil, genesisAddr, genesis.Bytes(), genesisKey, [32]byte{}, 1)
	if err != nil {
		t.Fatal(err)
	}
	setVote(before, registeredAddr, registeredKey)
	for _, ex := range []*Executor{producer, follower} {
		if err := ex.ExecuteBlock(before); err != nil {
			t.Fatalf("replay of height 1: %v", err)
		}
	}

	producer.SetForks(upgraded)
	voters, genesisOnly, err := follower.NextVotingValidators()
	if err != nil || !genesisOnly || len(voters) != 1 || voters[0].Address != genesisAddr {
		t.Fatalf("activation voters = %v, genesisOnly=%v, err=%v", voters, genesisOnly, err)
	}
	if _, err := producer.BuildProposal(nil, registeredAddr, registered.Bytes(), registeredKey, before.Hash, 2); err == nil ||
		!strings.Contains(err.Error(), "not eligible") {
		t.Fatalf("lone registrant built a proposal: %v", err)
	}
	after, err := producer.BuildProposal(nil, genesisAddr, genesis.Bytes(), genesisKey, before.Hash, 2)
	if err != nil {
		t.Fatal(err)
	}
	setVote(after, registeredAddr, registeredKey)
	if err := follower.ExecuteBlock(after); err == nil || !strings.Contains(err.Error(), "unknown validator") {
		t.Fatalf("lone registrant certified the activation block: %v", err)
	}
	follower.WithGenesisValidatorKey(nil)
	if voters, genesisOnly, err := follower.NextVotingValidators(); err == nil || !genesisOnly || len(voters) != 0 {
		t.Fatalf("unanchored voters = %v, genesisOnly=%v, err=%v", voters, genesisOnly, err)
	}
	setVote(after, genesisAddr, genesisKey)
	if err := follower.ExecuteBlock(after); err == nil || !strings.Contains(err.Error(), "trusted genesis validator key") {
		t.Fatalf("unanchored follower accepted activation block: %v", err)
	}
	follower.WithGenesisValidatorKey(genesis.Bytes)
	if err := follower.ExecuteBlock(after); err != nil {
		t.Fatalf("genesis voter rejected: %v", err)
	}
	if got := follower.HeadConsensus(); !got.QCValid || got.QuorumRequired != 1 {
		t.Fatalf("activation block status = %+v", got)
	}
}
