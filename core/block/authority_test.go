package block

import (
	"encoding/hex"
	"errors"
	"math/big"
	"path/filepath"
	"strings"
	"testing"

	"github.com/splendor-protocol/splendor-quantum-blockchain/core/authority"
	qcrypto "github.com/splendor-protocol/splendor-quantum-blockchain/core/crypto"
	"github.com/splendor-protocol/splendor-quantum-blockchain/core/forks"
	"github.com/splendor-protocol/splendor-quantum-blockchain/core/state"
	"github.com/splendor-protocol/splendor-quantum-blockchain/core/types"
	"github.com/splendor-protocol/splendor-quantum-blockchain/vm"
)

// mainnetShapedForks is the rule set mainnet runs today: BFT from block 1,
// admission on, neither validators_hardening_v1 nor bft_rounds_v1 scheduled.
func mainnetShapedForks() forks.Schedule {
	return forks.Schedule{
		forks.ModuleRevertV1: 1, forks.ModulesV2: 1, forks.ValidatorsV1: 1,
		forks.MultiValidator: 1, forks.ValidatorsAdmissionV1: 1,
	}
}

type labKey struct {
	pub  *qcrypto.PublicKey
	priv *qcrypto.PrivateKey
	addr qcrypto.Address
}

func newLabKey(t *testing.T) labKey {
	t.Helper()
	pub, priv, err := qcrypto.GenerateKeypair()
	if err != nil {
		t.Fatal(err)
	}
	return labKey{pub: pub, priv: priv, addr: qcrypto.DeriveAddress(pub)}
}

// switchLab is a sole-validator chain sealed by the genesis key up to the
// checkpoint H, and the amendment that hands it to a replacement key there.
type switchLab struct {
	t        *testing.T
	sched    forks.Schedule
	prepare  func(*state.StateDB)
	old, rep labKey
	genesis  *types.Block
	blocks   []*types.Block // blocks[h] is the canonical block at height h, 1..H
	producer *Executor      // historical rules, no amendment: the old binary
	spec     authority.Spec
	amd      *authority.Amendment
	h        uint64
}

func newSwitchLab(t *testing.T, h uint64, sched forks.Schedule, prepare func(*state.StateDB)) *switchLab {
	t.Helper()
	return newSwitchLabWithKey(t, h, sched, prepare, newLabKey(t))
}

func votesHashHex(b *types.Block) string {
	root := types.ComputeQCRoot(b.Votes)
	return hex.EncodeToString(root[:])
}

func (l *switchLab) freshExecutor() (*Executor, *state.StateDB) {
	l.t.Helper()
	ex, sdb := newTestExecutor(l.t)
	l.t.Cleanup(func() { _ = sdb.Close() })
	l.t.Cleanup(func() { _ = ex.Close() })
	treasury := testAddr(7)
	fund(l.t, sdb, treasury, 1_000_000)
	if l.prepare != nil {
		l.prepare(sdb)
	}
	if _, err := sdb.Commit(); err != nil {
		l.t.Fatal(err)
	}
	ex.SetForks(l.sched)
	return ex, sdb
}

// seal builds the next block on ex as producer, certified by voters.
func (l *switchLab) seal(ex *Executor, producer labKey, height uint64, voters ...labKey) *types.Block {
	l.t.Helper()
	latest, err := ex.LatestBlock()
	if err != nil {
		l.t.Fatal(err)
	}
	b, err := ex.BuildProposal(nil, producer.addr, producer.pub.Bytes(), producer.priv, latest.Hash, height)
	if err != nil {
		l.t.Fatalf("build %d: %v", height, err)
	}
	certify(l.t, b, voters...)
	return b
}

func certify(t *testing.T, b *types.Block, voters ...labKey) {
	t.Helper()
	b.Votes = nil
	b.Header.QCRoot = nil
	for _, v := range voters {
		b.Votes = append(b.Votes, signVote(t, b, v.addr, v.priv))
	}
	if len(b.Votes) > 0 {
		root := types.ComputeQCRoot(b.Votes)
		b.Header.QCRoot = root[:]
	}
}

// node is an executor that applied the canonical chain up to upTo, with the
// amendment installed from the start when amended is true.
func (l *switchLab) node(upTo uint64, amended bool) *Executor {
	l.t.Helper()
	ex, _ := l.freshExecutor()
	if amended {
		l.install(ex, l.amd)
	}
	if err := ex.ExecuteBlock(l.genesis); err != nil {
		l.t.Fatalf("genesis: %v", err)
	}
	for h := uint64(1); h <= upTo; h++ {
		if err := ex.ExecuteBlock(l.blocks[h]); err != nil {
			l.t.Fatalf("apply %d: %v", h, err)
		}
	}
	return ex
}

func (l *switchLab) install(ex *Executor, a *authority.Amendment) {
	l.t.Helper()
	if err := ex.WithAuthority(a, nil); err != nil {
		l.t.Fatal(err)
	}
}

func wantErr(t *testing.T, err error, substr string) {
	t.Helper()
	if err == nil || !strings.Contains(err.Error(), substr) {
		t.Fatalf("error = %v, want one containing %q", err, substr)
	}
}

func TestAuthorityResolverAtCheckpointBoundary(t *testing.T) {
	const h = 6
	l := newSwitchLab(t, h, mainnetShapedForks(), nil)
	f := l.node(h-1, true)

	for _, tc := range []struct {
		height       uint64
		addr         qcrypto.Address
		wantGoverned bool
		wantKey      bool
	}{
		{h - 1, l.old.addr, false, false},
		{h, l.old.addr, false, false},
		{h, l.rep.addr, false, false},
		{h + 1, l.old.addr, true, false},
		{h + 1, l.rep.addr, true, true},
		{h + 50, l.old.addr, true, false},
	} {
		key, governed := f.ProducerKeyAt(tc.height, tc.addr)
		if governed != tc.wantGoverned || (len(key) > 0) != tc.wantKey {
			t.Fatalf("ProducerKeyAt(%d, %s) = key %v governed %v; want key %v governed %v",
				tc.height, tc.addr, len(key) > 0, governed, tc.wantKey, tc.wantGoverned)
		}
	}

	// Head H-1: the next block is H, still the retired key's under the
	// historical rules (empty registry, genesis validator produces).
	voters, fixed, err := f.NextVotingValidators()
	if err != nil || fixed || len(voters) != 0 {
		t.Fatalf("next voters at H-1 = %v fixed=%v err=%v; want the historical empty registry", voters, fixed, err)
	}
	if err := f.ExecuteBlock(l.blocks[h]); err != nil {
		t.Fatalf("block H sealed by the genesis key is historical and must apply: %v", err)
	}
	// Head H: the next block is H+1, the replacement set's alone.
	voters, fixed, err = f.NextVotingValidators()
	if err != nil || !fixed || len(voters) != 1 || voters[0].Address != l.rep.addr {
		t.Fatalf("next voters at H = %v fixed=%v err=%v; want exactly the replacement key", voters, fixed, err)
	}
}

func TestAuthorityRefusesRetiredKeyAndCertificatelessBlocksAfterCheckpoint(t *testing.T) {
	const h = 5
	l := newSwitchLab(t, h, mainnetShapedForks(), nil)

	// The retired key's block H+1 is valid under the historical rules: the
	// old binary seals and applies it with a one-vote certificate.
	retired := l.seal(l.producer, l.old, h+1, l.old)
	if err := l.producer.ExecuteBlock(retired); err != nil {
		t.Fatalf("historical rules should accept the retired key's block: %v", err)
	}

	f := l.node(h, true)
	wantErr(t, f.ValidateProposal(retired), "retired genesis validator")
	wantErr(t, f.ExecuteBlock(retired), "retired genesis validator")
	if _, err := f.BuildProposal(nil, l.old.addr, l.old.pub.Bytes(), l.old.priv, l.blocks[h].Hash, h+1); err == nil ||
		!strings.Contains(err.Error(), "not eligible") {
		t.Fatalf("the retired key built a proposal above the checkpoint: %v", err)
	}

	next, err := f.BuildProposal(nil, l.rep.addr, l.rep.pub.Bytes(), l.rep.priv, l.blocks[h].Hash, h+1)
	if err != nil {
		t.Fatalf("replacement proposal: %v", err)
	}
	if err := f.ValidateProposal(next); err != nil {
		t.Fatalf("a proposal has no certificate yet and must still validate: %v", err)
	}
	// A QC is required even of a one-member set.
	wantErr(t, f.ExecuteBlock(next), "requires a quorum certificate")
	certify(t, next, l.old)
	wantErr(t, f.ExecuteBlock(next), "unknown validator")
	certify(t, next, l.rep, l.old)
	wantErr(t, f.ExecuteBlock(next), "unknown validator")
	certify(t, next, l.rep)
	if err := f.ExecuteBlock(next); err != nil {
		t.Fatalf("replacement block with its own certificate: %v", err)
	}
	// The historical node cannot follow: the switch is a coordinated upgrade.
	stale := l.node(h, false)
	wantErr(t, stale.ExecuteBlock(next), "neither in the active validator set")

	// The single path never seals above the checkpoint.
	if _, err := f.ProduceBlock(nil, l.rep.addr, l.rep.pub.Bytes(), l.rep.priv, next.Hash, h+2); !errors.Is(err, ErrQuorumRequired) {
		t.Fatalf("single-path production above the checkpoint: %v", err)
	}

	// Deeper in: a block with a correct state root, re-signed by the retired
	// key on top of the replacement chain, is refused as well.
	b2 := l.seal(f, l.rep, h+2, l.rep)
	forged := reseal(t, b2, l.old.priv, func(hd *types.BlockHeader) { hd.ValidatorAddr = l.old.addr })
	forged.ValidatorPubKey = l.old.pub.Bytes()
	certify(t, forged, l.old)
	wantErr(t, f.ExecuteBlock(forged), "retired genesis validator")
	if err := f.ExecuteBlock(b2); err != nil {
		t.Fatalf("replacement block %d: %v", h+2, err)
	}

	hc := f.HeadConsensus()
	if !hc.QCValid || hc.QuorumRequired != 1 {
		t.Fatalf("head consensus above the checkpoint = %+v", hc)
	}
}

// Block H+1 must name the pinned block H. A replacement-key block on any
// other parent cannot be applied even by a node whose head is that parent.
func TestAuthorityBlockAfterCheckpointMustExtendThePin(t *testing.T) {
	const h = 4
	l := newSwitchLab(t, h, mainnetShapedForks(), nil)
	f := l.node(h, true)
	next, err := f.BuildProposal(nil, l.rep.addr, l.rep.pub.Bytes(), l.rep.priv, l.blocks[h].Hash, h+1)
	if err != nil {
		t.Fatal(err)
	}
	wrongParent := reseal(t, next, l.rep.priv, func(hd *types.BlockHeader) { hd.PrevHash = l.blocks[h-1].Hash })
	certify(t, wrongParent, l.rep)
	if _, err := f.verifyAuthorityBlock(wrongParent, l.amd, true); err == nil || !strings.Contains(err.Error(), "must extend the pinned block") {
		t.Fatalf("block H+1 on another parent: %v", err)
	}
	if _, err := f.BuildProposal(nil, l.rep.addr, l.rep.pub.Bytes(), l.rep.priv, l.blocks[h-1].Hash, h+1); err == nil {
		t.Fatal("built block H+1 on a parent other than the pin")
	}
}

// One checkpoint verdict on every path that can bring block H into a node:
// apply, crash replay, start-up and snapshot import. The genuine checkpoint
// passes everywhere; a record pinning another hash, state root or certificate
// fails everywhere.
func TestCheckpointVerdictIsTheSameOnEveryPath(t *testing.T) {
	const h = 4
	l := newSwitchLab(t, h, mainnetShapedForks(), nil)
	other := strings.Repeat("ab", 32)
	variants := map[string]func(*authority.Spec){
		"genuine":     func(*authority.Spec) {},
		"block hash":  func(s *authority.Spec) { s.BlockHash = other },
		"state root":  func(s *authority.Spec) { s.StateRoot = other },
		"certificate": func(s *authority.Spec) { s.VotesHash = other },
	}
	snap, err := l.node(h, false).ExportStateSnapshot()
	if err != nil {
		t.Fatal(err)
	}
	// The block itself altered under the genuine record: certificate root
	// dropped from the header (the voted hash is unchanged).
	tampered := *l.blocks[h]
	tampered.Header.QCRoot = nil
	variants["header qc_root"] = func(*authority.Spec) {}
	for name, mutate := range variants {
		spec := l.spec
		mutate(&spec)
		blockH := l.blocks[h]
		if name == "header qc_root" {
			blockH = &tampered
		}
		snapH := *snap
		snapH.Block = blockH
		a, err := authority.Parse(spec)
		if err != nil {
			t.Fatal(err)
		}
		amended := func(upTo uint64) *Executor {
			ex, _ := l.freshExecutor()
			l.install(ex, a)
			if err := ex.ExecuteBlock(l.genesis); err != nil {
				t.Fatal(err)
			}
			for height := uint64(1); height <= upTo; height++ {
				if err := ex.ExecuteBlock(l.blocks[height]); err != nil {
					t.Fatal(err)
				}
			}
			return ex
		}
		paths := map[string]func() error{
			"apply": func() error { return amended(h - 1).ExecuteBlock(blockH) },
			"replay": func() error {
				ex := amended(h - 1)
				if err := ex.storeBlock(blockH); err != nil {
					t.Fatal(err)
				}
				return ex.ReconcileState()
			},
			"restart": func() error {
				ex := l.node(h, false)
				if err := ex.storeBlock(blockH); err != nil {
					t.Fatal(err)
				}
				l.install(ex, a)
				return ex.VerifyAuthorityCheckpoint()
			},
			"snapshot": func() error {
				ex, _ := newTestExecutor(t)
				t.Cleanup(func() { _ = ex.Close() })
				ex.SetForks(l.sched)
				l.install(ex, a)
				return ex.ImportStateSnapshot(&snapH)
			},
		}
		for path, run := range paths {
			err := run()
			if name == "genuine" && err != nil {
				t.Errorf("%s: genuine checkpoint refused: %v", path, err)
			}
			if name != "genuine" && err == nil {
				t.Errorf("%s: record with another %s: %v", path, name, err)
			}
		}
	}
}

func TestVerifyAuthorityCheckpointAtStartup(t *testing.T) {
	const h = 4
	l := newSwitchLab(t, h, mainnetShapedForks(), nil)

	if err := l.node(h-1, true).VerifyAuthorityCheckpoint(); err != nil {
		t.Fatalf("head below the checkpoint: %v", err)
	}
	atH := l.node(h, true)
	if err := atH.VerifyAuthorityCheckpoint(); err != nil {
		t.Fatalf("head at the checkpoint: %v", err)
	}

	// Mismatched checkpoint: the node refuses to start.
	spec := l.spec
	spec.BlockHash = strings.Repeat("cd", 32)
	wrong, err := authority.Parse(spec)
	if err != nil {
		t.Fatal(err)
	}
	mismatched := l.node(h, false)
	l.install(mismatched, wrong)
	if err := mismatched.VerifyAuthorityCheckpoint(); !errors.Is(err, ErrAuthorityCheckpoint) {
		t.Fatalf("mismatched checkpoint: %v", err)
	}

	// A follower that applied the retired key's block H+1 on the old binary,
	// then upgraded, refuses to start on that database.
	retired := l.seal(l.producer, l.old, h+1, l.old)
	upgraded := l.node(h, false)
	if err := upgraded.ExecuteBlock(retired); err != nil {
		t.Fatal(err)
	}
	l.install(upgraded, l.amd)
	if err := upgraded.VerifyAuthorityCheckpoint(); !errors.Is(err, ErrAuthorityCheckpoint) ||
		!strings.Contains(err.Error(), "not sealed and certified by the replacement set") {
		t.Fatalf("database past the checkpoint under the retired key: %v", err)
	}

	// The replacement chain proves itself.
	next := l.seal(atH, l.rep, h+1, l.rep)
	if err := atH.ExecuteBlock(next); err != nil {
		t.Fatal(err)
	}
	if err := atH.ExecuteBlock(l.seal(atH, l.rep, h+2, l.rep)); err != nil {
		t.Fatal(err)
	}
	if err := atH.VerifyAuthorityCheckpoint(); err != nil {
		t.Fatalf("replacement chain above the checkpoint: %v", err)
	}
	// An interior block without its certificate (same hash: the certificate is
	// outside it) is caught once no verified record vouches for it.
	stripped := *next
	stripped.Votes, stripped.Header.QCRoot = nil, nil
	if err := atH.storeBlock(&stripped); err != nil {
		t.Fatal(err)
	}
	if err := atH.chainDB.Delete([]byte(keyAuthorityVerified), nil); err != nil {
		t.Fatal(err)
	}
	if err := atH.VerifyAuthorityCheckpoint(); !errors.Is(err, ErrAuthorityCheckpoint) {
		t.Fatalf("uncertified interior block: %v", err)
	}
}

// Crash replay applies the same rule: a stored block above the checkpoint is
// re-judged under the amendment before it is re-executed.
func TestAuthorityReplayJudgesStoredBlocks(t *testing.T) {
	const h = 4
	l := newSwitchLab(t, h, mainnetShapedForks(), nil)

	good := l.node(h, true)
	next := l.seal(good, l.rep, h+1, l.rep)
	if err := good.storeBlock(next); err != nil {
		t.Fatal(err)
	}
	if err := good.ReconcileState(); err != nil {
		t.Fatalf("replay of the replacement block: %v", err)
	}
	if view := good.state.CommittedView(); !view.HeightKnown || view.Height != h+1 {
		t.Fatalf("state after replay = %+v, want height %d", view, h+1)
	}

	bad := l.node(h, true)
	if err := bad.storeBlock(l.seal(l.producer, l.old, h+1, l.old)); err != nil {
		t.Fatal(err)
	}
	wantErr(t, bad.ReconcileState(), "retired genesis validator")

	uncertified := l.node(h, true)
	plain := l.seal(uncertified, l.rep, h+1)
	if err := uncertified.storeBlock(plain); err != nil {
		t.Fatal(err)
	}
	wantErr(t, uncertified.ReconcileState(), "requires a quorum certificate")
}

// On an amended chain the only state snapshot a node adopts is the pinned
// checkpoint, whose root the importer recomputes from the leaves.
func TestAuthoritySnapshotOnlyAtThePinnedCheckpoint(t *testing.T) {
	const h = 4
	l := newSwitchLab(t, h, mainnetShapedForks(), nil)

	snapAt := func(height uint64) *types.StateSnapshot {
		t.Helper()
		src := l.node(height, false)
		snap, err := src.ExportStateSnapshot()
		if err != nil {
			t.Fatal(err)
		}
		if snap.Height != height {
			t.Fatalf("snapshot at %d, want %d", snap.Height, height)
		}
		return snap
	}
	joiner := func(a *authority.Amendment) *Executor {
		t.Helper()
		ex, _ := newTestExecutor(t)
		t.Cleanup(func() { _ = ex.Close() })
		ex.SetForks(l.sched)
		l.install(ex, a)
		return ex
	}

	wantErr(t, joiner(l.amd).ImportStateSnapshot(snapAt(h-1)), "below the checkpoint")

	j := joiner(l.amd)
	if err := j.ImportStateSnapshot(snapAt(h)); err != nil {
		t.Fatalf("snapshot at the pinned checkpoint: %v", err)
	}
	next := l.seal(j, l.rep, h+1, l.rep)
	if err := j.ExecuteBlock(next); err != nil {
		t.Fatalf("block after the imported checkpoint: %v", err)
	}
	if err := j.VerifyAuthorityCheckpoint(); err != nil {
		t.Fatalf("checkpoint proof after a snapshot join: %v", err)
	}
	above, err := j.ExportStateSnapshot()
	if err != nil {
		t.Fatal(err)
	}
	wantErr(t, joiner(l.amd).ImportStateSnapshot(above), "accepted only at the pinned checkpoint")

	spec := l.spec
	spec.StateRoot = strings.Repeat("ef", 32)
	wrong, err := authority.Parse(spec)
	if err != nil {
		t.Fatal(err)
	}
	wantErr(t, joiner(wrong).ImportStateSnapshot(snapAt(h)), "accepted only at the pinned checkpoint")
	spec = l.spec
	spec.VotesHash = strings.Repeat("ef", 32)
	if wrong, err = authority.Parse(spec); err != nil {
		t.Fatal(err)
	}
	wantErr(t, joiner(wrong).ImportStateSnapshot(snapAt(h)), "certificate")
}

// The registry has no say above the checkpoint: two registered validators,
// one of them the retired key, cannot certify anything there, and the
// replacement set does not need them.
func TestAuthorityRegistryCannotRestoreTheRetiredKey(t *testing.T) {
	const h = 4
	old, x := newLabKey(t), newLabKey(t)
	// Both members register before genesis on every node, so the registry is
	// the historical authority (two active members, quorum of two).
	prepare := func(sdb *state.StateDB) {
		registerValidatorNoCommit(t, sdb, old.pub)
		registerValidatorNoCommit(t, sdb, x.pub)
	}
	l := newSwitchLabWithKey(t, h, mainnetShapedForks(), prepare, old, x)

	f := l.node(h, true)
	if active, err := f.CommittedActiveValidators(); err != nil || len(active) != 2 {
		t.Fatalf("registry = %v, %v; want the retired key and X active", active, err)
	}
	voters, fixed, err := f.NextVotingValidators()
	if err != nil || !fixed || len(voters) != 1 || voters[0].Address != l.rep.addr {
		t.Fatalf("next voters = %v fixed=%v err=%v; want only the replacement key", voters, fixed, err)
	}

	// X, registered and active, seals H+1 with the registry's full quorum.
	byX := l.seal(l.producer, x, h+1, old, x)
	if err := l.producer.ExecuteBlock(byX); err != nil {
		t.Fatalf("historical rules accept a registry-certified block: %v", err)
	}
	wantErr(t, f.ExecuteBlock(byX), "is not in the replacement validator set")

	next := l.seal(f, l.rep, h+1, l.rep, old, x)
	wantErr(t, f.ExecuteBlock(next), "unknown validator")
	certify(t, next, l.rep)
	if err := f.ExecuteBlock(next); err != nil {
		t.Fatalf("replacement block with the registry still listing the retired key: %v", err)
	}
	// /status reports the set that judges the head, not the registry's two.
	hc := f.HeadConsensus()
	if !hc.QCValid || hc.ValidatorSetSize != 1 || hc.QuorumRequired != 1 || hc.ValidatorSetSource != "authority_amendment" ||
		len(hc.VotingSet) != 1 || hc.VotingSet[0] != l.rep.addr.String() {
		t.Fatalf("head consensus with a two-member registry = %+v", hc)
	}
	// With the head body unreadable the reported set is still the compiled one.
	if err := f.chainDB.Delete([]byte(prefixBlock+hex.EncodeToString(next.Hash[:])), nil); err != nil {
		t.Fatal(err)
	}
	if hc := f.HeadConsensus(); hc.QCValid || hc.ValidatorSetSize != 1 || hc.QuorumRequired != 1 || hc.ValidatorSetSource != "authority_amendment" {
		t.Fatalf("head consensus with an unreadable head = %+v", hc)
	}
}

// registerValidatorNoCommit adds an Active registry record funded with its
// bond, leaving the commit to the caller.
func registerValidatorNoCommit(t *testing.T, sdb *state.StateDB, pub *qcrypto.PublicKey) {
	t.Helper()
	addr := qcrypto.DeriveAddress(pub)
	acc := types.NewAccount(addr)
	acc.AddBalance(new(big.Int).Add(vm.ValidatorBond(), big.NewInt(1_000_000)))
	sdb.SetAccount(acc)
	if err := vm.NewStakingContract(sdb, vm.DeployStaking(nil)).Register(addr, pub.Bytes(), 0); err != nil {
		t.Fatalf("register %s: %v", addr, err)
	}
}

// newSwitchLabWithKey builds the chain with a chosen genesis key, sealing the
// historical blocks with a certificate from the given registry members.
func newSwitchLabWithKey(t *testing.T, h uint64, sched forks.Schedule, prepare func(*state.StateDB), old labKey, cosigners ...labKey) *switchLab {
	t.Helper()
	l := &switchLab{t: t, sched: sched, prepare: prepare, old: old, rep: newLabKey(t), h: h}
	var sdb *state.StateDB
	l.producer, sdb = l.freshExecutor()
	l.genesis = mintGenesis(t, sdb, l.old.pub, l.old.priv)
	if err := l.producer.ExecuteBlock(l.genesis); err != nil {
		t.Fatalf("genesis: %v", err)
	}
	l.blocks = []*types.Block{l.genesis}
	voters := append([]labKey{l.old}, cosigners...)
	for height := uint64(1); height <= h; height++ {
		b := l.seal(l.producer, l.old, height, voters...)
		if err := l.producer.ExecuteBlock(b); err != nil {
			t.Fatalf("historical block %d: %v", height, err)
		}
		l.blocks = append(l.blocks, b)
	}
	l.spec = authority.Spec{
		Network: "unit", ChainID: types.ChainID,
		GenesisHash:      hex.EncodeToString(l.genesis.Hash[:]),
		GenesisValidator: l.old.addr.String(), Height: h,
		BlockHash:  hex.EncodeToString(l.blocks[h].Hash[:]),
		StateRoot:  hex.EncodeToString(l.blocks[h].Header.StateRoot[:]),
		VotesHash:  votesHashHex(l.blocks[h]),
		Validators: []string{hex.EncodeToString(l.rep.pub.Bytes())},
	}
	var err error
	if l.amd, err = authority.Parse(l.spec); err != nil {
		t.Fatal(err)
	}
	return l
}

// An amendment selected by the genesis validator key before the genesis hash
// is known is checked against the hash as soon as the node learns it.
func TestAuthorityBindsToTheGenesisLearnedLater(t *testing.T) {
	const h = 3
	l := newSwitchLab(t, h, mainnetShapedForks(), nil)

	ex, _ := l.freshExecutor()
	l.install(ex, l.amd)
	if a, err := ex.Authority(); err != nil || a == nil {
		t.Fatalf("provisional amendment before genesis: %v, %v", a, err)
	}
	if err := ex.ExecuteBlock(l.genesis); err != nil {
		t.Fatal(err)
	}
	if a, err := ex.Authority(); err != nil || a == nil {
		t.Fatalf("amendment after its own genesis: %v, %v", a, err)
	}

	other := newSwitchLab(t, h, mainnetShapedForks(), nil)
	ex2, _ := other.freshExecutor()
	l.install(ex2, l.amd) // this chain's record, another chain's node
	wantErr(t, ex2.ExecuteBlock(other.genesis), "is not this network's genesis")
	wantErr(t, ex2.ExecuteBlock(other.blocks[1]), "this network's genesis is")
	if h, err := ex2.LatestHeight(); err != nil || h != 0 {
		t.Fatalf("another chain's blocks were stored: head %d, %v", h, err)
	}

	// A resolver selects the record when the genesis becomes known.
	ex3, _ := l.freshExecutor()
	if err := ex3.WithAuthority(nil, func(g [32]byte) (*authority.Amendment, error) {
		return authority.Resolve(authority.Identity{GenesisHash: &g}, []authority.Spec{l.spec})
	}); err != nil {
		t.Fatal(err)
	}
	if err := ex3.ExecuteBlock(l.genesis); err != nil {
		t.Fatal(err)
	}
	if a, err := ex3.Authority(); err != nil || a == nil || a.Fingerprint() != l.amd.Fingerprint() {
		t.Fatalf("resolver on learning the genesis: %v, %v", a, err)
	}
}

// Recovery of an interrupted checkpoint import applies the same verdict: the
// genuine record completes it; a record pinning another certificate for the
// same block refuses it and the head stays where it was.
func TestInterruptedCheckpointImportRecoveryUsesTheVerdict(t *testing.T) {
	const h = 4
	l := newSwitchLab(t, h, mainnetShapedForks(), nil)
	snap, err := l.node(h, false).ExportStateSnapshot()
	if err != nil {
		t.Fatal(err)
	}
	archive := filepath.Join(t.TempDir(), "archive")
	const limit = 1 << 20
	d, err := state.OpenSnapshotDownload(archive, limit)
	if err != nil {
		t.Fatal(err)
	}
	if err := d.AcceptHead(snap.Block, h); err != nil {
		t.Fatal(err)
	}
	if err := d.AppendPage(snap.Leaves, nil, true, ""); err != nil {
		t.Fatal(err)
	}
	spec := l.spec
	spec.VotesHash = strings.Repeat("ab", 32)
	otherCert, err := authority.Parse(spec)
	if err != nil {
		t.Fatal(err)
	}
	for name, a := range map[string]*authority.Amendment{"genuine": l.amd, "other certificate": otherCert} {
		stateDir, chainDir := t.TempDir(), t.TempDir()
		open := func() (*Executor, *state.StateDB) {
			sdb, err := state.NewStateDB(stateDir)
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = sdb.Close() })
			ex, err := NewExecutor(sdb, chainDir)
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = ex.Close() })
			ex.SetForks(l.sched)
			return ex, sdb
		}
		ex, sdb := open()
		l.install(ex, l.amd)
		_ = sdb.Close() // interrupt the import after the head is staged
		if err := ex.ImportPinnedCheckpoint(archive, l.blocks[h].Hash, l.amd.VotesHash, limit); err == nil {
			t.Fatal("import over a closed state store succeeded")
		}
		_ = ex.Close()
		ex, _ = open()
		l.install(ex, a)
		err := ex.ReconcileSnapshotImport()
		view := ex.state.CommittedView()
		switch name {
		case "genuine":
			if err != nil || !view.HeightKnown || view.Height != h {
				t.Fatalf("genuine recovery: %v, state %+v", err, view)
			}
		default:
			if err == nil || !strings.Contains(err.Error(), "pinned checkpoint") || (view.HeightKnown && view.Height == h) {
				t.Fatalf("recovery under another certificate: %v, state %+v", err, view)
			}
		}
	}
}
