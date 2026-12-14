package main

import (
	"encoding/json"
	"errors"
	"math/big"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/splendor-protocol/splendor-quantum-blockchain/core/block"
	qcrypto "github.com/splendor-protocol/splendor-quantum-blockchain/core/crypto"
	"github.com/splendor-protocol/splendor-quantum-blockchain/core/forks"
	"github.com/splendor-protocol/splendor-quantum-blockchain/core/state"
	"github.com/splendor-protocol/splendor-quantum-blockchain/core/types"
	genesiscfg "github.com/splendor-protocol/splendor-quantum-blockchain/genesis"
	"github.com/splendor-protocol/splendor-quantum-blockchain/network"
)

// --state-sync has three preconditions, each refused at start-up with the
// flag that fixes it named: a trust anchor for the head block, a genesis
// document for the fork schedule and minted supply, and a node that will not
// mint a block of its own before the import lands.
func TestStateSyncFlagValidation(t *testing.T) {
	key := []byte{1}
	var pin [32]byte

	cases := []struct {
		name      string
		validator bool
		trusted   []byte
		pin       *[32]byte
		genesis   string
		peers     []string
		wantErr   string
	}{
		// A validator may state-sync — it holds production until the snapshot
		// has landed — but it must have somewhere to take the snapshot from.
		{"validator with a peer", true, key, nil, "g.json", []string{"http://p"}, ""},
		{"validator with no peer", true, key, nil, "g.json", nil, "--peer"},
		{"no trust anchor", false, nil, nil, "g.json", []string{"http://p"}, "--validator-pubkey-hex"},
		{"no genesis source", false, key, nil, "", nil, "--genesis"},
		{"key and local genesis", false, key, nil, "g.json", nil, ""},
		{"pin and peer genesis", false, nil, &pin, "", []string{"http://p"}, ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			err := validateStateSyncFlags(tc.validator, tc.trusted, tc.pin, tc.genesis, tc.peers)
			if tc.wantErr == "" {
				if err != nil {
					t.Fatalf("refused: %v", err)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("err = %v, want one naming %s", err, tc.wantErr)
			}
		})
	}
}

// State sync replaces the allocation apply: the node takes the fork schedule,
// chain id and minted supply from the pinned genesis document, and NOTHING
// else — an allocation written here would make the state non-fresh and
// commit balances the snapshot is about to overwrite anyway.
func TestPrepareStateSyncGenesisWritesBookkeepingOnly(t *testing.T) {
	withCleanChainID(t)
	sdb, ex := newBootstrapNode(t)
	g := forkGenesis(t, forks.Schedule{forks.MultiValidator: 1, forks.ValidatorsV1: 1, forks.ModuleRevertV1: 1})
	g.ChainID = "splendor-quantum-devnet-1"
	pin := g.Hash()

	if err := prepareStateSyncGenesis(g, &pin, "test", sdb, ex); err != nil {
		t.Fatalf("prepare: %v", err)
	}
	if !sdb.IsFresh() {
		t.Fatal("state is no longer fresh: allocations were applied")
	}
	stored, ok, err := readStoredForkSchedule(sdb)
	if err != nil || !ok {
		t.Fatalf("fork schedule not persisted: ok=%v err=%v", ok, err)
	}
	if at, _ := stored.At(forks.MultiValidator); at != 1 {
		t.Fatalf("stored schedule %v", stored)
	}
	if at, _ := ex.Forks().At(forks.MultiValidator); at != 1 {
		t.Fatal("schedule not installed on the executor")
	}
	minted, ok, err := sdb.GetMeta(genesiscfg.MetaNativeMinted)
	if err != nil || !ok || string(minted) != g.SumAllocations().String() {
		t.Fatalf("minted supply = %q ok=%v err=%v, want %s", minted, ok, err, g.SumAllocations())
	}
	if types.ChainID != "splendor-quantum-devnet-1" {
		t.Fatalf("chain id not adopted: %s", types.ChainID)
	}

	wrong := g.Hash()
	wrong[0] ^= 0xff
	sdb2, ex2 := newBootstrapNode(t)
	if err := prepareStateSyncGenesis(g, &wrong, "test", sdb2, ex2); err == nil {
		t.Fatal("a document that does not match the pin was accepted")
	}
}

func TestScheduledGenesisNeedsAnAnchorBeforeSnapshotJoin(t *testing.T) {
	withCleanChainID(t)
	sdb, ex := newBootstrapNode(t)
	g := forkGenesis(t, forks.Schedule{forks.GenesisHashV1: 1000})
	docPin := g.Hash()
	if err := requireScheduledGenesis(ex, g.Forks); err == nil {
		t.Fatal("an existing snapshot-joined node can schedule activation without knowing its genesis")
	}
	if err := prepareStateSyncGenesis(g, &docPin, "test", sdb, ex); err == nil {
		t.Fatal("a fresh snapshot join can schedule activation without knowing its genesis")
	}
	if _, known, err := readStoredForkSchedule(sdb); err != nil || known {
		t.Fatalf("refused snapshot join persisted its schedule: known=%v err=%v", known, err)
	}
	if err := ex.WithGenesisHash([32]byte{0xaa}); err != nil {
		t.Fatal(err)
	}
	if err := prepareStateSyncGenesis(g, &docPin, "test", sdb, ex); err != nil {
		t.Fatal(err)
	}
}

func TestNodeReadyStatusRequiresAppliedAndIndex(t *testing.T) {
	st := nodeReadyStatus(nil, nil, nil, false, nil)
	if st.Ready {
		t.Fatal("empty node must not be ready")
	}
	if st.Reason == "" {
		t.Fatal("not-ready must name a reason")
	}
	st = nodeReadyStatus(nil, nil, nil, true, nil)
	if st.Ready || st.Reason != "state sync in progress" {
		t.Fatalf("pending state sync = %+v", st)
	}
}

func TestNodeReadyStatusWithExecutorIndexAndSync(t *testing.T) {
	withCleanChainID(t)
	sdb, ex := newBootstrapNode(t)
	idx, err := state.NewTxIndexStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { idx.Close() })
	ex.WithTxIndex(idx)

	pub, priv, err := qcrypto.GenerateKeypair()
	if err != nil {
		t.Fatal(err)
	}
	from := qcrypto.DeriveAddress(pub)
	acc := types.NewAccount(from)
	acc.AddBalance(big.NewInt(1_000_000))
	sdb.SetAccount(acc)
	if _, err := sdb.Commit(); err != nil {
		t.Fatal(err)
	}
	vpub, vpriv, err := qcrypto.GenerateKeypair()
	if err != nil {
		t.Fatal(err)
	}
	tx := types.NewTransfer(from, qcrypto.Address{0x51}, big.NewInt(100), big.NewInt(1000), 0, time.Now().Unix())
	if err := tx.Sign(priv, true); err != nil {
		t.Fatal(err)
	}
	if _, err := ex.ProduceBlock([]*types.Transaction{tx}, qcrypto.DeriveAddress(vpub), vpub.Bytes(), vpriv, [32]byte{}, 1); err != nil {
		t.Fatalf("produce: %v", err)
	}

	st := nodeReadyStatus(ex, sdb, nil, false, nil)
	if !st.Ready || st.IndexCoverageFrom != 0 {
		t.Fatalf("caught-up node = %+v", st)
	}

	empty, err := state.NewTxIndexStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { empty.Close() })
	ex.WithTxIndex(empty)
	st = nodeReadyStatus(ex, sdb, nil, false, nil)
	if st.Ready || st.Reason != "transaction index behind applied height" {
		t.Fatalf("index behind = %+v", st)
	}

	ex.WithTxIndex(idx)
	pool := network.NewPeerPool("http://self", 10)
	pool.Add(&network.PeerInfo{Addr: "http://peer"})
	pool.UpdatePeerHeight("http://peer", 10)
	cfg := network.DefaultSyncConfig([]byte{1})
	syncer := network.NewSyncer(cfg, pool, func() uint64 { return 1 }, func(*types.Block) error { return nil })
	st = nodeReadyStatus(ex, sdb, syncer, false, nil)
	if st.Ready || !st.Syncing || st.Reason != "sync in progress" {
		t.Fatalf("catch-up sync = %+v", st)
	}

	sdb.FailNextCommit(errors.New("injected commit failure"))
	tx2 := types.NewTransfer(from, qcrypto.Address{0x52}, big.NewInt(50), big.NewInt(1000), 1, time.Now().Unix())
	if err := tx2.Sign(priv, true); err != nil {
		t.Fatal(err)
	}
	if _, err := ex.ProduceBlock([]*types.Transaction{tx2}, qcrypto.DeriveAddress(vpub), vpub.Bytes(), vpriv, [32]byte{}, 2); err == nil {
		t.Fatal("expected injected commit failure")
	}
	st = nodeReadyStatus(ex, sdb, nil, false, nil)
	if st.Ready || !st.Recovering || st.StoresAligned {
		t.Fatalf("halted producer = %+v", st)
	}
}

func TestShouldRunStateSync(t *testing.T) {
	if !shouldRunStateSync(true, nil, false) {
		t.Fatal("empty chain + --state-sync must run")
	}
	if shouldRunStateSync(false, nil, false) {
		t.Fatal("empty chain without --state-sync must not run")
	}
	if !shouldRunStateSync(true, &types.Block{}, true) {
		t.Fatal("incomplete import + --state-sync must run even with a stored head")
	}
	if shouldRunStateSync(true, &types.Block{}, false) {
		t.Fatal("a fully imported head must not re-enter state sync")
	}
}

func TestReconcileSnapshotImportAtStartupAllowsRetry(t *testing.T) {
	if err := classifyReconcileStartupError(nil, true); err != nil {
		t.Fatalf("nil: %v", err)
	}
	if err := classifyReconcileStartupError(block.ErrSnapshotImportIncomplete, true); err != nil {
		t.Fatalf("incomplete with retry: %v", err)
	}
	if err := classifyReconcileStartupError(block.ErrSnapshotImportIncomplete, false); err == nil {
		t.Fatal("incomplete without --state-sync must stay fatal")
	}
	if err := classifyReconcileStartupError(errors.New("stores disagree"), true); err == nil {
		t.Fatal("hard recovery errors must stay fatal")
	}
}

func TestReconcileSnapshotAtStartupUsesStoredRules(t *testing.T) {
	chainDir := t.TempDir()
	sdb, err := state.NewStateDB(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = sdb.Close() })
	keys, privateKey, err := qcrypto.GenerateKeypair()
	if err != nil {
		t.Fatal(err)
	}
	leaves := []types.StateLeaf{{Key: []byte("snapshot-key"), Value: []byte("value")}}
	const height = 3
	genesis := [32]byte{0x42}
	head := types.GenesisBlock(qcrypto.DeriveAddress(keys), state.SnapshotRoot(leaves), 1)
	head.Header.Height = height
	head.Header.ChainID = "snapshot-restart-net"
	head.Header.GenesisHash = genesis
	head.Header.ReceiptRoot, err = types.ReceiptRoot(nil)
	if err != nil {
		t.Fatal(err)
	}
	head.Hash, err = head.ComputeVotedHash()
	if err != nil {
		t.Fatal(err)
	}
	if err := head.SignBlock(privateKey); err != nil {
		t.Fatal(err)
	}
	marker, err := json.Marshal(map[string]any{
		"height": height, "block_hash": head.Hash, "state_root": head.Header.StateRoot,
		"chain_id": head.Header.ChainID, "phase": "started",
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(chainDir, "snapshot_import.marker"), marker, 0o600); err != nil {
		t.Fatal(err)
	}
	d, err := state.OpenSnapshotDownload(filepath.Join(chainDir, "snapshot_download"), 0)
	if err != nil {
		t.Fatal(err)
	}
	if err := d.AcceptHead(head, height); err != nil {
		t.Fatal(err)
	}
	if err := d.AppendPage(leaves, nil, true, ""); err != nil {
		t.Fatal(err)
	}
	ex, err := block.NewExecutor(sdb, chainDir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ex.Close() })
	if err := ex.WithGenesisHash(genesis); err != nil {
		t.Fatal(err)
	}
	schedule := forks.Schedule{
		forks.GenesisHashV1: 1, forks.ModuleRevertV1: 1, forks.ModulesV2: 1,
		forks.ValidatorsV1: 1, forks.MultiValidator: 1, forks.ValidatorsAdmissionV1: 1,
		forks.ValidatorsHardeningV1: height, forks.ReceiptRootV1: height,
	}
	recoverWithSchedule := func(allowRetry bool) error {
		t.Helper()
		if err := storeForkSchedule(sdb, schedule); err != nil {
			t.Fatal(err)
		}
		loaded, err := loadForkSchedule("", sdb, false, forkPolicy{Head: height})
		if err != nil {
			t.Fatal(err)
		}
		ex.SetForks(loaded)
		return reconcileSnapshotImportAtStartup(ex, allowRetry)
	}
	if err := recoverWithSchedule(true); err == nil || !strings.Contains(err.Error(), "requires a quorum certificate") {
		t.Fatalf("post-fork startup recovery = %v, want a missing certificate error", err)
	}
	if !ex.HasIncompleteSnapshotImport() || !sdb.IsFresh() {
		t.Fatal("refused startup recovery discarded evidence or published state")
	}

	// At the same checkpoint before activation, the legacy marker remains
	// usable, with the receipt commitment still required.
	schedule[forks.ValidatorsHardeningV1] = height + 1
	if err := recoverWithSchedule(false); err != nil {
		t.Fatalf("pre-fork startup recovery: %v", err)
	}
	restored, err := ex.LatestBlock()
	if err != nil || restored == nil || restored.Hash != head.Hash {
		t.Fatalf("restored checkpoint = %v, %v", restored, err)
	}
	if applied, ok := sdb.AppliedHeight(); !ok || applied != height || ex.HasIncompleteSnapshotImport() {
		t.Fatalf("recovered height = (%d, %t), marker remains = %t", applied, ok, ex.HasIncompleteSnapshotImport())
	}
}

// A leftover fulfilled-import marker must not keep startup in the incomplete
// state after the tip has already advanced past the snapshot height.
func TestReconcileStartupClearsLeftoverMarkerAfterAdvance(t *testing.T) {
	pub, priv, err := qcrypto.GenerateKeypair()
	if err != nil {
		t.Fatal(err)
	}
	from := qcrypto.DeriveAddress(pub)
	vpub, vpriv, err := qcrypto.GenerateKeypair()
	if err != nil {
		t.Fatal(err)
	}
	vaddr := qcrypto.DeriveAddress(vpub)

	srcState, err := state.NewStateDB(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = srcState.Close() })
	src, err := block.NewExecutor(srcState, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = src.Close() })
	acc := types.NewAccount(from)
	acc.AddBalance(big.NewInt(1_000_000))
	srcState.SetAccount(acc)
	if _, err := srcState.Commit(); err != nil {
		t.Fatal(err)
	}
	var prev [32]byte
	for h := uint64(1); h <= 3; h++ {
		tx := types.NewTransfer(from, qcrypto.Address{0x77}, big.NewInt(100), big.NewInt(1000), h-1, time.Now().Unix())
		if err := tx.Sign(priv, true); err != nil {
			t.Fatal(err)
		}
		b, err := src.ProduceBlock([]*types.Transaction{tx}, vaddr, vpub.Bytes(), vpriv, prev, h)
		if err != nil {
			t.Fatal(err)
		}
		prev = b.Hash
	}
	snap, err := src.ExportStateSnapshot()
	if err != nil {
		t.Fatal(err)
	}

	chainDir := t.TempDir()
	dstState, err := state.NewStateDB(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = dstState.Close() })
	ex, err := block.NewExecutor(dstState, chainDir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ex.Close() })
	if err := ex.ImportStateSnapshot(snap); err != nil {
		t.Fatal(err)
	}
	marker, err := json.Marshal(map[string]any{
		"height": snap.Height, "block_hash": snap.Block.Hash, "state_root": snap.Block.Header.StateRoot,
		"chain_id": snap.Block.Header.ChainID, "phase": "complete",
		"head_proof": map[string]any{
			"qc_root":                 snap.Block.Header.QCRoot,
			"producer_signature_hash": qcrypto.Hash32(snap.Block.ValidatorSignature),
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(chainDir, "snapshot_import.marker"), marker, 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := ex.ProduceBlock(nil, vaddr, vpub.Bytes(), vpriv, snap.Block.Hash, snap.Height+1); err != nil {
		t.Fatal(err)
	}
	if err := reconcileSnapshotImportAtStartup(ex, false); err != nil {
		t.Fatalf("startup reconcile: %v", err)
	}
	if ex.HasIncompleteSnapshotImport() {
		t.Fatal("startup still reports an incomplete import after a leftover fulfilled marker")
	}
	if shouldRunStateSync(true, snap.Block, ex.HasIncompleteSnapshotImport()) {
		t.Fatal("state sync must not re-run after leftover evidence is cleared")
	}
}
