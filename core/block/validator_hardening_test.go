package block

import (
	"encoding/hex"
	"errors"
	"math/big"
	"strings"
	"testing"

	qcrypto "github.com/splendor-protocol/splendor-quantum-blockchain/core/crypto"
	"github.com/splendor-protocol/splendor-quantum-blockchain/core/forks"
	"github.com/splendor-protocol/splendor-quantum-blockchain/core/state"
	"github.com/splendor-protocol/splendor-quantum-blockchain/core/types"
	"github.com/splendor-protocol/splendor-quantum-blockchain/vm"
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
	if _, err := producer.ProduceBlock(nil, genesisAddr, genesis.Bytes(), genesisKey, before.Hash, 2); !errors.Is(err, ErrQuorumRequired) {
		t.Fatalf("single-path production at activation: %v", err)
	}
	for _, tc := range []struct {
		height uint64
		parent [32]byte
	}{
		{2, [32]byte{}},
		{3, before.Hash},
	} {
		if _, _, err := producer.BuildProposalReport(nil, genesisAddr, genesis.Bytes(), genesisKey, tc.parent, tc.height); err == nil ||
			!strings.Contains(err.Error(), "proposal parent") {
			t.Fatalf("built a hardened proposal at height %d with stale parent: %v", tc.height, err)
		}
	}
	after, err := producer.BuildProposal(nil, genesisAddr, genesis.Bytes(), genesisKey, before.Hash, 2)
	if err != nil {
		t.Fatal(err)
	}
	if err := follower.ValidateProposal(after); err != nil {
		t.Fatalf("unsigned certificate should not prevent voting on a proposal: %v", err)
	}
	if err := follower.ExecuteBlock(after); err == nil || !strings.Contains(err.Error(), "requires a quorum certificate") {
		t.Fatalf("certificateless bootstrap block was accepted: %v", err)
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
	injected := errors.New("interrupted genesis-only apply")
	follower.state.FailNextCommit(injected)
	if err := follower.ExecuteBlock(after); !errors.Is(err, injected) {
		t.Fatalf("genesis-only apply did not reach the state write: %v", err)
	}
	// A hash-pinned follower can restart before a peer supplies the genesis
	// key again. Its durable certificate record covers the stored block.
	follower.WithGenesisValidatorKey(nil)
	if err := follower.RecoverPartialApply(); err != nil {
		t.Fatalf("recovery with durable QC and no live genesis key: %v", err)
	}
	if got := follower.HeadConsensus(); !got.QCValid || got.QuorumRequired != 1 {
		t.Fatalf("activation block status = %+v", got)
	}
}

func TestHardenedGenesisVoterUsesTheCommittedAddress(t *testing.T) {
	ex, sdb := newTestExecutor(t)
	t.Cleanup(func() { _ = sdb.Close() })
	t.Cleanup(func() { _ = ex.Close() })
	genesis, genesisKey, err := qcrypto.GenerateKeypair()
	if err != nil {
		t.Fatal(err)
	}
	other, _, err := qcrypto.GenerateKeypair()
	if err != nil {
		t.Fatal(err)
	}
	ex.SetForks(forks.Schedule{forks.ValidatorsHardeningV1: 1})
	g := mintGenesis(t, sdb, genesis, genesisKey)
	if err := ex.ExecuteBlock(g); err != nil {
		t.Fatal(err)
	}
	want := qcrypto.DeriveAddress(genesis)
	check := func() {
		t.Helper()
		voters, fallback, err := ex.NextVotingValidators()
		if err != nil || !fallback || len(voters) != 1 || voters[0].Address != want {
			t.Fatalf("bootstrap voters = %v, fallback = %t, err = %v, want %s", voters, fallback, err, want)
		}
	}
	check()

	// The carried key is separate from the sealed header and may be unusable
	// in imported or locally damaged historical data.
	g.ValidatorPubKey = other.Bytes()
	if err := ex.storeBlock(g); err != nil {
		t.Fatal(err)
	}
	ex.WithGenesisValidatorKey(other.Bytes)
	if voters, fallback, err := ex.NextVotingValidators(); err == nil || !fallback || len(voters) != 0 {
		t.Fatalf("unbound bootstrap voters = %v, fallback = %t, err = %v", voters, fallback, err)
	}
	ex.WithGenesisValidatorKey(genesis.Bytes)
	check()
}

func TestValidatorsHardeningReportsParentQuorumAcrossMembershipChanges(t *testing.T) {
	genesis, genesisKey, err := qcrypto.GenerateKeypair()
	if err != nil {
		t.Fatal(err)
	}
	joiner, joinerKey, err := qcrypto.GenerateKeypair()
	if err != nil {
		t.Fatal(err)
	}
	genesisAddr, joinerAddr := qcrypto.DeriveAddress(genesis), qcrypto.DeriveAddress(joiner)
	schedule := forks.Schedule{
		forks.ModuleRevertV1: 1, forks.ModulesV2: 1, forks.ValidatorsV1: 1,
		forks.MultiValidator: 1, forks.ValidatorsAdmissionV1: 1, forks.ValidatorsHardeningV1: 1,
	}
	sdb, err := state.NewStateDB(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = sdb.Close() })
	chainDir := t.TempDir()
	open := func() *Executor {
		t.Helper()
		ex, err := NewExecutor(sdb, chainDir)
		if err != nil {
			t.Fatal(err)
		}
		ex.SetForks(schedule)
		ex.WithGenesisValidatorKey(genesis.Bytes)
		return ex
	}
	ex := open()
	t.Cleanup(func() { _ = ex.Close() })
	registerValidator(t, sdb, genesis)
	acc := types.NewAccount(joinerAddr)
	acc.AddBalance(new(big.Int).Add(vm.ValidatorBond(), big.NewInt(1_000_000)))
	sdb.SetAccount(acc)
	if _, err := sdb.Commit(); err != nil {
		t.Fatal(err)
	}

	check := func(rawSize, quorum int, parent uint64) {
		t.Helper()
		got := ex.HeadConsensus()
		if !got.QCValid || got.ValidatorSetSize != rawSize || got.ValidatorSetHeight != parent+1 ||
			got.QuorumRequired != quorum || got.QCValidatorSetHeight == nil || *got.QCValidatorSetHeight != parent {
			t.Fatalf("head consensus = %+v, want current registry %d and parent %d quorum %d", got, rawSize, parent, quorum)
		}
	}
	attach := func(b *types.Block, votes ...types.QCVote) {
		b.Votes = votes
		root := types.ComputeQCRoot(votes)
		b.Header.QCRoot = root[:]
	}

	approve := signedModuleCall(t, genesisAddr, genesisKey, envelope(t, "validators", "approve",
		map[string]string{"address": joinerAddr.String()}), 0)
	register := signedModuleCall(t, joinerAddr, joinerKey, envelope(t, "validators", "register",
		map[string]string{"pubkey": hex.EncodeToString(joiner.Bytes())}), 0)
	joined, err := ex.BuildProposal([]*types.Transaction{approve, register}, genesisAddr, genesis.Bytes(), genesisKey, [32]byte{}, 1)
	if err != nil || len(joined.Transactions) != 2 {
		t.Fatalf("registration proposal: %v", err)
	}
	attach(joined, signVote(t, joined, genesisAddr, genesisKey))
	if err := ex.ExecuteBlock(joined); err != nil {
		t.Fatal(err)
	}
	check(2, 1, 0)

	unregister := signedModuleCall(t, joinerAddr, joinerKey, envelope(t, "validators", "unregister",
		map[string]string{}), 1)
	exited, err := ex.BuildProposal([]*types.Transaction{unregister}, genesisAddr, genesis.Bytes(), genesisKey, joined.Hash, 2)
	if err != nil || len(exited.Transactions) != 1 {
		t.Fatalf("exit proposal: %v", err)
	}
	genesisVote := signVote(t, exited, genesisAddr, genesisKey)
	joinerVote := signVote(t, exited, joinerAddr, joinerKey)
	otherRound := joinerVote
	otherRound.Round++
	digest, err := otherRound.Hash()
	if err != nil {
		t.Fatal(err)
	}
	otherRound.Signature, err = qcrypto.Sign(joinerKey, digest[:], qcrypto.CtxVote)
	if err != nil {
		t.Fatal(err)
	}
	attach(exited, genesisVote, otherRound)
	if err := ex.ExecuteBlock(exited); err == nil || !strings.Contains(err.Error(), "mixes rounds") {
		t.Fatalf("certificate with votes from different rounds: %v", err)
	}
	attach(exited, genesisVote, joinerVote)

	injected := errors.New("interrupted state commit")
	sdb.FailNextCommit(injected)
	if err := ex.ExecuteBlock(exited); !errors.Is(err, injected) {
		t.Fatalf("interrupted apply: %v", err)
	}
	if hc := ex.HeadConsensus(); hc.QCValid || hc.Reason != "head state has not committed" {
		t.Fatalf("interrupted commit reported as final: %+v", hc)
	}
	for _, tc := range []struct {
		name string
		edit func(*types.Block)
	}{
		{"missing certificate", func(b *types.Block) { b.Votes, b.Header.QCRoot = nil, nil }},
		{"changed producer signature", func(b *types.Block) {
			b.ValidatorSignature = append([]byte(nil), b.ValidatorSignature...)
			b.ValidatorSignature[0] ^= 1
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			bad := *exited
			tc.edit(&bad)
			if err := ex.storeBlock(&bad); err != nil {
				t.Fatal(err)
			}
			if err := ex.RecoverPartialApply(); err == nil || !strings.Contains(err.Error(), "does not match the verified certificate") {
				t.Fatalf("recovery accepted changed block: %v", err)
			}
			if applied := sdb.CommittedView(); applied.Height != 1 || applied.Root != joined.Header.StateRoot || ex.CanProgress() {
				t.Fatalf("bad recovery advanced state or allowed voting: %+v", applied)
			}
		})
	}
	if err := ex.storeBlock(exited); err != nil {
		t.Fatal(err)
	}
	if err := ex.RecoverPartialApply(); err != nil {
		t.Fatal(err)
	}
	check(1, 2, 1)

	if err := ex.Close(); err != nil {
		t.Fatal(err)
	}
	ex = open()
	check(1, 2, 1)

	snapshot, err := ex.ExportStateSnapshot()
	if err != nil {
		t.Fatal(err)
	}
	follower, followerState := newTestExecutor(t)
	t.Cleanup(func() { _ = followerState.Close() })
	t.Cleanup(func() { _ = follower.Close() })
	follower.SetForks(schedule)

	qcLess := *snapshot.Block
	qcLess.Votes, qcLess.Header.QCRoot = nil, nil
	if err := follower.ImportStateSnapshot(&types.StateSnapshot{
		Height: snapshot.Height, Leaves: snapshot.Leaves, Block: &qcLess,
	}); err == nil || !strings.Contains(err.Error(), "requires a quorum certificate") {
		t.Fatalf("certificateless snapshot import: %v", err)
	}
	for _, tc := range []struct {
		name string
		edit func(*types.QCVote)
		want string
	}{
		{"duplicate signer", func(v *types.QCVote) { *v = genesisVote }, "duplicate vote"},
		{"different height", func(v *types.QCVote) { v.Height++ }, "is for height"},
		{"wrong phase", func(v *types.QCVote) { v.Kind = types.VoteKindPrevote }, "want an untagged single vote"},
		{"bad signature format", func(v *types.QCVote) { v.Signature = nil }, "invalid signature format"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			bad := *snapshot.Block
			other := joinerVote
			tc.edit(&other)
			attach(&bad, genesisVote, other)
			if err := follower.ImportStateSnapshot(&types.StateSnapshot{
				Height: snapshot.Height, Leaves: snapshot.Leaves, Block: &bad,
			}); err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("malformed certificate on checkpoint: %v, want %q", err, tc.want)
			}
		})
	}
	if err := follower.ImportStateSnapshot(snapshot); err != nil {
		t.Fatal(err)
	}
	if hc := follower.HeadConsensus(); !hc.QCPresent || hc.QCValid || hc.QCValidatorSetHeight != nil {
		t.Fatalf("snapshot import claimed parent-state QC verification: %+v", hc)
	}

	changed := *exited
	attach(&changed, genesisVote, otherRound)
	if err := ex.storeBlock(&changed); err != nil {
		t.Fatal(err)
	}
	if hc := ex.HeadConsensus(); hc.QCValid || !strings.Contains(hc.Reason, "does not match the verified certificate") {
		t.Fatalf("changed certificate accepted from disk: %+v", hc)
	}
	if ex.BlockFullyApplied(exited) {
		t.Fatal("corrupt stored certificate could be acknowledged as an applied duplicate")
	}
}

func TestStoredHeadWithoutHashIsUnreadable(t *testing.T) {
	ex, sdb := newTestExecutor(t)
	t.Cleanup(func() { _ = sdb.Close() })
	t.Cleanup(func() { _ = ex.Close() })
	if err := ex.chainDB.Put([]byte(keyLatest), []byte(`{"height":42}`), nil); err != nil {
		t.Fatal(err)
	}
	if _, err := ex.LatestBlock(); err == nil || !strings.Contains(err.Error(), "no block hash") {
		t.Fatalf("missing head hash was treated as an empty chain: %v", err)
	}
	if hc := ex.HeadConsensus(); hc.QCValid || !strings.Contains(hc.Reason, "head metadata unreadable") {
		t.Fatalf("unexpected head status with missing block hash: %+v", hc)
	}
}

func TestValidatorsHardeningCertificateVoteKinds(t *testing.T) {
	schedule := forks.Schedule{forks.ValidatorsHardeningV1: 2, forks.BFTRoundsV1: 3}
	for _, tc := range []struct {
		height uint64
		kind   string
		want   bool
	}{
		{1, types.VoteKindPrevote, true},
		{2, "", true},
		{2, types.VoteKindPrevote, false},
		{2, types.VoteKindPrecommit, false},
		{3, types.VoteKindPrecommit, true},
		{3, types.VoteKindPrevote, false},
		{3, "", false},
	} {
		b := &types.Block{
			Header: types.BlockHeader{Height: tc.height},
			Votes: []types.QCVote{{
				AlgID: qcrypto.AlgMLDSA65, Height: tc.height, Kind: tc.kind,
				Signature: make([]byte, qcrypto.SignatureSize),
			}},
		}
		if err := validateQCVotes(b, schedule); (err == nil) != tc.want {
			t.Errorf("certificate at height %d with vote kind %q: err=%v, want accepted=%t",
				tc.height, tc.kind, err, tc.want)
		}
	}
}

func TestCertificateRoundAcrossForks(t *testing.T) {
	schedule := forks.Schedule{forks.QCRoundV1: 2, forks.ValidatorsHardeningV1: 3, forks.BFTRoundsV1: 4}
	for height := uint64(1); height <= 4; height++ {
		b := &types.Block{Header: types.BlockHeader{Height: height}}
		kind := ""
		if height == 4 {
			kind = types.VoteKindPrecommit
		}
		for i := range 2 {
			b.Votes = append(b.Votes, types.QCVote{
				ValidatorAddr: qcrypto.Address{byte(i + 1)},
				AlgID:         qcrypto.AlgMLDSA65, Height: height, Kind: kind,
				Round: uint32(i), Signature: make([]byte, qcrypto.SignatureSize),
			})
		}
		if err := validateQCVotes(b, schedule); (err != nil) != (height >= 2) {
			t.Errorf("mixed-round certificate at height %d: %v", height, err)
		}
		b.Votes[1].Round = b.Votes[0].Round
		if err := validateQCVotes(b, schedule); err != nil {
			t.Errorf("same-round certificate at height %d: %v", height, err)
		}
	}
}
