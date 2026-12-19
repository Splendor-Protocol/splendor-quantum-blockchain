package block

import (
	"bytes"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/syndtr/goleveldb/leveldb"

	qcrypto "github.com/splendor-protocol/splendor-quantum-blockchain/core/crypto"
	"github.com/splendor-protocol/splendor-quantum-blockchain/core/forks"
	"github.com/splendor-protocol/splendor-quantum-blockchain/core/state"
	"github.com/splendor-protocol/splendor-quantum-blockchain/core/types"
)

func TestReconcilePinnedCheckpointAfterHardening(t *testing.T) {
	source, _, pub, priv, _, _ := threeBlockChain(t)
	const height = 4
	source.SetForks(forks.Schedule{forks.ReceiptRootV1: height})
	prev, err := source.LatestBlock()
	if err != nil {
		t.Fatal(err)
	}
	addr := qcrypto.DeriveAddress(pub)
	if _, err := source.ProduceBlock(nil, addr, pub.Bytes(), priv, prev.Hash, height); err != nil {
		t.Fatal(err)
	}
	snap, err := source.ExportStateSnapshot()
	if err != nil {
		t.Fatal(err)
	}
	head := snap.Block
	head.Votes = []types.QCVote{signVote(t, head, addr, priv)}
	pin := types.ComputeQCRoot(head.Votes)
	head.Header.QCRoot = pin[:]
	archive := filepath.Join(t.TempDir(), "published")
	const limit = 1 << 20
	d, err := state.OpenSnapshotDownload(archive, limit)
	if err != nil {
		t.Fatal(err)
	}
	if err := d.AcceptHead(head, height); err != nil {
		t.Fatal(err)
	}
	if err := d.AppendPage(snap.Leaves, nil, true, ""); err != nil {
		t.Fatal(err)
	}
	stateDir, chainDir := t.TempDir(), t.TempDir()
	open := func() (*Executor, *state.StateDB) {
		t.Helper()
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
		ex.SetForks(forks.Schedule{
			forks.ReceiptRootV1: height, forks.QCRoundV1: height, forks.ValidatorsHardeningV1: height,
		})
		return ex, sdb
	}
	ex, sdb := open()
	if err := sdb.Close(); err != nil {
		t.Fatal(err)
	}
	if err := ex.ImportPinnedCheckpoint(archive, head.Hash, pin, limit); !errors.Is(err, leveldb.ErrClosed) {
		t.Fatalf("interrupted checkpoint import = %v, want a closed state store", err)
	}
	marker, err := ex.readSnapshotMarker()
	if err != nil || marker == nil || marker.HeadProof == nil || marker.VotesHash == nil ||
		*marker.VotesHash != pin || marker.ArchiveLimit != limit {
		t.Fatalf("checkpoint marker = %+v, %v", marker, err)
	}
	if err := os.Rename(archive, archive+".offline"); err != nil {
		t.Fatal(err)
	}
	if err := ex.Close(); err != nil {
		t.Fatal(err)
	}
	ex, sdb = open()
	if err := ex.ReconcileSnapshotImport(); err != nil {
		t.Fatalf("recover checkpoint without the published archive: %v", err)
	}
	restored, err := ex.LatestBlock()
	if err != nil || restored == nil || restored.Hash != head.Hash || !bytes.Equal(restored.Header.QCRoot, pin[:]) {
		t.Fatalf("restored checkpoint differs from the pins: %v", err)
	}
	view := sdb.CommittedView()
	if !view.HeightKnown || view.Height != height || view.Root != head.Header.StateRoot || ex.HasIncompleteSnapshotImport() {
		t.Fatalf("recovered height and root = %+v, marker remains = %t", view, ex.HasIncompleteSnapshotImport())
	}
}

func TestReconcileSnapshotRequiresAcceptedHeadProof(t *testing.T) {
	source, _, pub, priv, _, _ := threeBlockChain(t)
	snap, err := source.ExportStateSnapshot()
	if err != nil {
		t.Fatal(err)
	}
	head := snap.Block
	vote := signVote(t, head, qcrypto.DeriveAddress(pub), priv)
	head.Votes = []types.QCVote{vote}
	root := types.ComputeQCRoot(head.Votes)
	head.Header.QCRoot = root[:]

	// A different, valid vote can certify the same voted block hash.
	vote.Round++
	digest, err := vote.Hash()
	if err != nil {
		t.Fatal(err)
	}
	vote.Signature, err = qcrypto.Sign(priv, digest[:], qcrypto.CtxVote)
	if err != nil {
		t.Fatal(err)
	}
	alternate := *head
	alternate.Votes = []types.QCVote{vote}
	alternateRoot := types.ComputeQCRoot(alternate.Votes)
	alternate.Header.QCRoot = alternateRoot[:]
	wrongSigner := *head
	wrongSigner.ValidatorSignature = bytes.Clone(head.ValidatorSignature)
	wrongSigner.ValidatorSignature[0] ^= 1
	noQC := *head
	noQC.Header.QCRoot, noQC.Votes = nil, nil

	schedule := forks.Schedule{forks.ValidatorsHardeningV1: snap.Height}
	for _, mode := range []struct {
		name           string
		stage          func(*testing.T, *Executor, *types.StateSnapshot)
		importSnapshot func(*Executor, *types.StateSnapshot) error
	}{
		{"inline", func(t *testing.T, ex *Executor, s *types.StateSnapshot) {
			t.Helper()
			if err := ex.writeSnapshotStaging(s); err != nil {
				t.Fatal(err)
			}
		}, (*Executor).ImportStateSnapshot},
		{"chunked", func(t *testing.T, ex *Executor, s *types.StateSnapshot) {
			t.Helper()
			if err := ex.deleteSnapshotDownload(); err != nil {
				t.Fatal(err)
			}
			d, err := state.OpenSnapshotDownload(ex.snapshotDownloadPath(), 0)
			if err != nil {
				t.Fatal(err)
			}
			if err := d.AcceptHead(s.Block, s.Height); err != nil {
				t.Fatal(err)
			}
			if err := d.AppendPage(s.Leaves, nil, true, ""); err != nil {
				t.Fatal(err)
			}
		}, func(ex *Executor, _ *types.StateSnapshot) error {
			return ex.ImportSnapshotDownload(ex.snapshotDownloadPath())
		}},
	} {
		t.Run(mode.name, func(t *testing.T) {
			for _, tc := range []struct {
				name    string
				head    *types.Block
				persist bool
				want    string
			}{
				{"stored missing certificate", &noQC, true, "requires a quorum certificate"},
				{"stored alternate certificate", &alternate, true, "does not match the marker"},
				{"staged altered signature", &wrongSigner, false, "does not match the marker"},
			} {
				t.Run(tc.name, func(t *testing.T) {
					ex, sdb := newTestExecutor(t)
					t.Cleanup(func() { _ = ex.Close(); _ = sdb.Close() })
					ex.SetForks(schedule)
					if err := ex.writeSnapshotMarker(newSnapshotImportMarker(head)); err != nil {
						t.Fatal(err)
					}
					staged := *snap
					if tc.persist {
						if err := ex.storeBlock(tc.head); err != nil {
							t.Fatal(err)
						}
					} else {
						staged.Block = tc.head
					}
					mode.stage(t, ex, &staged)
					if err := ex.ReconcileSnapshotImport(); err == nil || !strings.Contains(err.Error(), tc.want) {
						t.Fatalf("recovery = %v, want %q", err, tc.want)
					}
					if !ex.HasIncompleteSnapshotImport() || !sdb.IsFresh() {
						t.Fatal("refused recovery discarded evidence or published state")
					}
					if tc.persist {
						if err := ex.storeBlock(head); err != nil {
							t.Fatal(err)
						}
					} else {
						if stored, err := ex.LatestBlock(); err != nil || stored != nil {
							t.Fatalf("refused recovery published a head: %v, %v", stored, err)
						}
						mode.stage(t, ex, snap)
					}
					if err := ex.ReconcileSnapshotImport(); err != nil {
						t.Fatalf("recover original proof: %v", err)
					}
					stored, err := ex.LatestBlock()
					if err != nil || stored == nil || !bytes.Equal(stored.Header.QCRoot, root[:]) {
						t.Fatalf("original QC was not restored: %v", err)
					}
					if height, ok := sdb.AppliedHeight(); !ok || height != snap.Height || ex.HasIncompleteSnapshotImport() {
						t.Fatalf("recovered height = (%d, %t), marker remains = %t", height, ok, ex.HasIncompleteSnapshotImport())
					}
				})
			}
		})
		t.Run(mode.name+"/retry after state write failure", func(t *testing.T) {
			stateDir, chainDir := t.TempDir(), t.TempDir()
			open := func() (*Executor, *state.StateDB) {
				t.Helper()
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
				ex.SetForks(schedule)
				return ex, sdb
			}
			ex, sdb := open()
			if err := sdb.Close(); err != nil {
				t.Fatal(err)
			}
			mode.stage(t, ex, snap)
			if err := mode.importSnapshot(ex, snap); !errors.Is(err, leveldb.ErrClosed) {
				t.Fatalf("interrupted import = %v, want a closed state store", err)
			}
			marker, err := ex.readSnapshotMarker()
			if err != nil || marker == nil || marker.HeadProof == nil ||
				!bytes.Equal(marker.HeadProof.QCRoot, root[:]) ||
				marker.HeadProof.ProducerSignatureHash != qcrypto.Hash32(head.ValidatorSignature) {
				t.Fatalf("persisted checkpoint proof = %+v, %v", marker, err)
			}
			if err := ex.Close(); err != nil {
				t.Fatal(err)
			}
			ex, sdb = open()
			retry := *snap
			retry.Block = &alternate
			mode.stage(t, ex, &retry)
			if err := mode.importSnapshot(ex, &retry); err != nil {
				t.Fatalf("retry with alternate QC: %v", err)
			}
			stored, err := ex.LatestBlock()
			if err != nil || stored == nil || !bytes.Equal(stored.Header.QCRoot, root[:]) {
				t.Fatalf("retry replaced the accepted QC: %v", err)
			}
			if height, ok := sdb.AppliedHeight(); !ok || height != snap.Height || ex.HasIncompleteSnapshotImport() {
				t.Fatalf("retried height = (%d, %t), marker remains = %t", height, ok, ex.HasIncompleteSnapshotImport())
			}
		})
	}
}

// TestSnapshotMarkerWriteReadDelete exercises the basic marker lifecycle:
// write, read back identical contents, delete, and confirm it is gone.
func TestSnapshotMarkerWriteReadDelete(t *testing.T) {
	ex, sdb := newTestExecutor(t)
	defer ex.Close()
	defer sdb.Close()

	if got, err := ex.readSnapshotMarker(); err != nil || got != nil {
		t.Fatalf("fresh executor: readSnapshotMarker = (%v, %v), want (nil, nil)", got, err)
	}

	votes := [32]byte{0xcc}
	marker := &snapshotImportMarker{
		Height:    7,
		BlockHash: [32]byte{0xaa},
		StateRoot: [32]byte{0xbb},
		VotesHash: &votes,
		ChainID:   "test-chain",
		Phase:     phaseStarted,
	}
	if err := ex.writeSnapshotMarker(marker); err != nil {
		t.Fatalf("writeSnapshotMarker: %v", err)
	}
	anchor, err := ex.PendingSnapshotAnchor()
	if err != nil || anchor == nil || anchor.Height != marker.Height || anchor.ChainID != marker.ChainID ||
		anchor.BlockHash != marker.BlockHash || anchor.VotesHash == nil || *anchor.VotesHash != votes {
		t.Fatalf("pending recovery anchor = %+v, error = %v", anchor, err)
	}
	if _, err := os.Stat(ex.snapshotMarkerPath()); err != nil {
		t.Fatalf("marker file missing after write: %v", err)
	}

	got, err := ex.readSnapshotMarker()
	if err != nil {
		t.Fatalf("readSnapshotMarker: %v", err)
	}
	if got == nil || got.Height != 7 || got.Phase != phaseStarted || got.ChainID != "test-chain" ||
		got.BlockHash != marker.BlockHash || got.StateRoot != marker.StateRoot {
		t.Fatalf("readSnapshotMarker = %+v, want %+v", got, marker)
	}

	// Update phase and confirm the write is idempotent / overwrites cleanly.
	marker.Phase = phaseBlockStored
	if err := ex.writeSnapshotMarker(marker); err != nil {
		t.Fatalf("re-write marker: %v", err)
	}
	got, err = ex.readSnapshotMarker()
	if err != nil || got == nil || got.Phase != phaseBlockStored {
		t.Fatalf("after phase update: readSnapshotMarker = (%+v, %v), want phase=%s", got, err, phaseBlockStored)
	}

	if err := ex.deleteSnapshotMarker(); err != nil {
		t.Fatalf("deleteSnapshotMarker: %v", err)
	}
	if _, err := os.Stat(ex.snapshotMarkerPath()); !os.IsNotExist(err) {
		t.Fatalf("marker file still present after delete: err=%v", err)
	}
	// Deleting an already-absent marker must not error (idempotent cleanup).
	if err := ex.deleteSnapshotMarker(); err != nil {
		t.Fatalf("delete of already-absent marker: %v", err)
	}
}

// TestReconcileSnapshotImportNoMarker is the common case: a node that never
// attempted (or already completed and cleaned up) a snapshot import must see
// ReconcileSnapshotImport as a pure no-op.
func TestReconcileSnapshotImportNoMarker(t *testing.T) {
	ex, sdb := newTestExecutor(t)
	defer ex.Close()
	defer sdb.Close()

	if err := ex.ReconcileSnapshotImport(); err != nil {
		t.Fatalf("ReconcileSnapshotImport with no marker = %v, want nil", err)
	}
}

// TestReconcileSnapshotImportPhaseStarted simulates a crash immediately after
// the marker was written but before anything else was touched: nothing was
// persisted, so recovery must simply discard the stale marker and let the
// node retry the import from scratch on the next attempt.
func TestReconcileSnapshotImportPhaseStarted(t *testing.T) {
	ex, sdb := newTestExecutor(t)
	defer ex.Close()
	defer sdb.Close()

	marker := &snapshotImportMarker{
		Height: 5, BlockHash: [32]byte{0x01}, StateRoot: [32]byte{0x02},
		ChainID: "test-chain", Phase: phaseStarted,
	}
	if err := ex.writeSnapshotMarker(marker); err != nil {
		t.Fatalf("writeSnapshotMarker: %v", err)
	}

	if err := ex.ReconcileSnapshotImport(); err != nil {
		t.Fatalf("ReconcileSnapshotImport(phaseStarted) = %v, want nil (marker discarded)", err)
	}
	if got, err := ex.readSnapshotMarker(); err != nil || got != nil {
		t.Fatalf("marker should be gone after recovery, got (%+v, %v)", got, err)
	}
	// Chain must still be empty — recovery from "started" never stores anything.
	if head, err := ex.LatestBlock(); err != nil || head != nil {
		t.Fatalf("chain head after phaseStarted recovery = (%v, %v), want (nil, nil)", head, err)
	}
}

// TestReconcileSnapshotImportPhaseBlockStored simulates a stale "block_stored"
// marker whose block never actually landed (e.g. storeBlock was the crash
// point, or the disk state was rolled back). Recovery reconciles from the
// ACTUAL stores, not the phase: with neither block nor state present it treats
// the import as never started and returns to a clean slate, deleting the
// marker rather than trusting a phase that no longer matches reality.
func TestReconcileSnapshotImportPhaseBlockStored(t *testing.T) {
	ex, sdb := newTestExecutor(t)
	defer ex.Close()
	defer sdb.Close()

	marker := &snapshotImportMarker{
		Height: 3, BlockHash: [32]byte{0x03}, StateRoot: [32]byte{0x04},
		ChainID: "test-chain", Phase: phaseBlockStored,
	}
	if err := ex.writeSnapshotMarker(marker); err != nil {
		t.Fatalf("writeSnapshotMarker: %v", err)
	}

	if err := ex.ReconcileSnapshotImport(); err != nil {
		t.Fatalf("ReconcileSnapshotImport(stale block_stored marker) = %v, want nil (clean slate)", err)
	}

	got, rerr := ex.readSnapshotMarker()
	if rerr != nil || got != nil {
		t.Fatalf("marker after recovery = (%+v, %v), want (nil, nil)", got, rerr)
	}
	if head, err := ex.LatestBlock(); err != nil || head != nil {
		t.Fatalf("chain head after recovery = (%v, %v), want (nil, nil)", head, err)
	}
}

// TestReconcileSnapshotImportPhaseComplete simulates a crash after both the
// block and state were committed but before the marker's own final delete
// landed. Recovery must recognise the import as done and clean the marker up
// silently — there is nothing left to redo.
func TestReconcileSnapshotImportPhaseComplete(t *testing.T) {
	ex, sdb := newTestExecutor(t)
	defer ex.Close()
	defer sdb.Close()

	marker := &snapshotImportMarker{
		Height: 9, BlockHash: [32]byte{0x05}, StateRoot: [32]byte{0x06},
		ChainID: "test-chain", Phase: phaseComplete,
	}
	if err := ex.writeSnapshotMarker(marker); err != nil {
		t.Fatalf("writeSnapshotMarker: %v", err)
	}

	if err := ex.ReconcileSnapshotImport(); err != nil {
		t.Fatalf("ReconcileSnapshotImport(phaseComplete) = %v, want nil", err)
	}
	if got, err := ex.readSnapshotMarker(); err != nil || got != nil {
		t.Fatalf("marker should be gone after phaseComplete recovery, got (%+v, %v)", got, err)
	}
}

// TestReconcileSnapshotImportUnknownPhase guards against a corrupted or
// future-version marker silently being treated as safe.
func TestReconcileSnapshotImportUnknownPhase(t *testing.T) {
	ex, sdb := newTestExecutor(t)
	defer ex.Close()
	defer sdb.Close()

	marker := &snapshotImportMarker{
		Height: 1, BlockHash: [32]byte{0x07}, StateRoot: [32]byte{0x08},
		ChainID: "test-chain", Phase: "some-future-phase",
	}
	if err := ex.writeSnapshotMarker(marker); err != nil {
		t.Fatalf("writeSnapshotMarker: %v", err)
	}
	if err := ex.ReconcileSnapshotImport(); err == nil {
		t.Fatal("ReconcileSnapshotImport with an unknown phase = nil, want an error")
	}
}

// TestImportStateSnapshotCleansUpMarkerOnSuccess is the full happy path
// through the real ImportStateSnapshot: after a successful import the
// recovery marker must be gone, leaving nothing for ReconcileSnapshotImport
// to trip over on the next startup.
func TestImportStateSnapshotCleansUpMarkerOnSuccess(t *testing.T) {
	exA, _, _, _, _, _ := threeBlockChain(t)
	snap, err := exA.ExportStateSnapshot()
	if err != nil {
		t.Fatalf("export: %v", err)
	}

	exB, sdbB := newTestExecutor(t)
	defer exB.Close()
	defer sdbB.Close()

	if err := exB.ImportStateSnapshot(snap); err != nil {
		t.Fatalf("import: %v", err)
	}
	if got, err := exB.readSnapshotMarker(); err != nil || got != nil {
		t.Fatalf("marker after successful import = (%+v, %v), want (nil, nil)", got, err)
	}
	// A subsequent reconcile at startup must be a clean no-op.
	if err := exB.ReconcileSnapshotImport(); err != nil {
		t.Fatalf("ReconcileSnapshotImport after successful import = %v, want nil", err)
	}
}

// TestImportStateSnapshotLeavesNoMarkerOnRootMismatch confirms a rejected
// import (e.g. tampered leaves) does not leave a dangling recovery marker
// behind — the marker is written only after the structural checks pass, so a
// pre-flight rejection must never allocate one.
func TestImportStateSnapshotLeavesNoMarkerOnRootMismatch(t *testing.T) {
	exA, _, _, _, _, _ := threeBlockChain(t)
	snap, err := exA.ExportStateSnapshot()
	if err != nil {
		t.Fatal(err)
	}
	snap.Leaves[0].Value = append([]byte(nil), snap.Leaves[0].Value...)
	snap.Leaves[0].Value[0] ^= 0x01

	exB, sdbB := newTestExecutor(t)
	defer exB.Close()
	defer sdbB.Close()

	if err := exB.ImportStateSnapshot(snap); err == nil {
		t.Fatal("import of tampered leaves accepted")
	}
	if got, err := exB.readSnapshotMarker(); err != nil || got != nil {
		t.Fatalf("marker left behind by a rejected import: (%+v, %v)", got, err)
	}
}

// TestReconcileCompletesBlockStoredImportFromStaging simulates a crash after
// the head block landed but before the state import: marker (still stuck at
// "started" because the advancing write was itself the crash point), the
// retained snapshot, and the block are all on disk, with state empty. Recovery
// must complete the state from the retained snapshot and leave both stores
// consistent, with marker and retention cleaned up.
func TestReconcileCompletesBlockStoredImportFromStaging(t *testing.T) {
	exA, _, _, _, _, _ := threeBlockChain(t)
	snap, err := exA.ExportStateSnapshot()
	if err != nil {
		t.Fatalf("export: %v", err)
	}

	exB, sdbB := newTestExecutor(t)
	defer exB.Close()
	defer sdbB.Close()

	marker := &snapshotImportMarker{
		Height: snap.Height, BlockHash: snap.Block.Hash, StateRoot: snap.Block.Header.StateRoot,
		ChainID: snap.Block.Header.ChainID, Phase: phaseStarted,
	}
	if err := exB.writeSnapshotMarker(marker); err != nil {
		t.Fatal(err)
	}
	if err := exB.writeSnapshotStaging(snap); err != nil {
		t.Fatal(err)
	}
	if err := exB.storeBlock(snap.Block); err != nil {
		t.Fatal(err)
	}

	if err := exB.ReconcileSnapshotImport(); err != nil {
		t.Fatalf("reconcile: %v", err)
	}

	if got, err := exB.GetBlockByHeight(snap.Height); err != nil || got.Hash != snap.Block.Hash {
		t.Fatalf("block after recovery = (hash %x, err %v), want %x", got.Hash[:8], err, snap.Block.Hash[:8])
	}
	if h, ok := sdbB.AppliedHeight(); !ok || h != snap.Height {
		t.Fatalf("applied height after recovery = (%d,%v), want (%d,true)", h, ok, snap.Height)
	}
	if root, _ := sdbB.StateRoot(); root != snap.Block.Header.StateRoot {
		t.Fatalf("state root after recovery = %x, want %x", root[:8], snap.Block.Header.StateRoot[:8])
	}
	if got, err := exB.readSnapshotMarker(); err != nil || got != nil {
		t.Fatalf("marker after recovery = (%v,%v), want (nil,nil)", got, err)
	}
	if _, err := os.Stat(exB.snapshotStagingPath()); !os.IsNotExist(err) {
		t.Fatalf("retained snapshot still present after recovery: %v", err)
	}
}

// TestReconcileRecognizesAlreadyCompletedImport simulates a crash after the
// state commit but before the marker/retention deletion: block AND state are
// both present and correct. Recovery must recognise the import as done and just
// drop the marker/retention, leaving the stores untouched.
func TestReconcileRecognizesAlreadyCompletedImport(t *testing.T) {
	exA, _, _, _, _, _ := threeBlockChain(t)
	snap, err := exA.ExportStateSnapshot()
	if err != nil {
		t.Fatalf("export: %v", err)
	}

	exB, sdbB := newTestExecutor(t)
	defer exB.Close()
	defer sdbB.Close()

	marker := &snapshotImportMarker{
		Height: snap.Height, BlockHash: snap.Block.Hash, StateRoot: snap.Block.Header.StateRoot,
		ChainID: snap.Block.Header.ChainID, Phase: phaseBlockStored,
	}
	if err := exB.writeSnapshotMarker(marker); err != nil {
		t.Fatal(err)
	}
	if err := exB.writeSnapshotStaging(snap); err != nil {
		t.Fatal(err)
	}
	if err := exB.storeBlock(snap.Block); err != nil {
		t.Fatal(err)
	}
	if err := exB.state.ImportSnapshot(snap.Leaves, snap.Height, snap.Block.Header.StateRoot); err != nil {
		t.Fatal(err)
	}

	if err := exB.ReconcileSnapshotImport(); err != nil {
		t.Fatalf("reconcile: %v", err)
	}

	if root, _ := sdbB.StateRoot(); root != snap.Block.Header.StateRoot {
		t.Fatalf("state root changed by recovery: %x, want %x", root[:8], snap.Block.Header.StateRoot[:8])
	}
	if got, err := exB.readSnapshotMarker(); err != nil || got != nil {
		t.Fatalf("marker after recovery = (%v,%v), want (nil,nil)", got, err)
	}
	if _, err := os.Stat(exB.snapshotStagingPath()); !os.IsNotExist(err) {
		t.Fatalf("retained snapshot still present after recovery: %v", err)
	}
}

// TestReconcileCompletesNothingPersistedFromStaging: marker and verified
// staging exist, but neither store does. Recovery must restore both from
// staging rather than discard evidence that can finish the import.
func TestReconcileCompletesNothingPersistedFromStaging(t *testing.T) {
	exA, _, _, _, _, _ := threeBlockChain(t)
	snap, err := exA.ExportStateSnapshot()
	if err != nil {
		t.Fatalf("export: %v", err)
	}

	exB, sdbB := newTestExecutor(t)
	defer exB.Close()
	defer sdbB.Close()

	marker := &snapshotImportMarker{
		Height: snap.Height, BlockHash: snap.Block.Hash, StateRoot: snap.Block.Header.StateRoot,
		ChainID: snap.Block.Header.ChainID, Phase: phaseStarted,
	}
	if err := exB.writeSnapshotMarker(marker); err != nil {
		t.Fatal(err)
	}
	if err := exB.writeSnapshotStaging(snap); err != nil {
		t.Fatal(err)
	}

	if err := exB.ReconcileSnapshotImport(); err != nil {
		t.Fatalf("reconcile: %v", err)
	}

	if got, err := exB.GetBlockByHeight(snap.Height); err != nil || got.Hash != snap.Block.Hash {
		t.Fatalf("block after recovery = (%v, %v), want %x", got, err, snap.Block.Hash[:8])
	}
	if h, ok := sdbB.AppliedHeight(); !ok || h != snap.Height {
		t.Fatalf("applied height after recovery = (%d,%v), want %d", h, ok, snap.Height)
	}
	if got, err := exB.readSnapshotMarker(); err != nil || got != nil {
		t.Fatalf("marker after recovery = (%v,%v), want (nil,nil)", got, err)
	}
	if _, err := os.Stat(exB.snapshotStagingPath()); !os.IsNotExist(err) {
		t.Fatalf("retained snapshot still present after recovery: %v", err)
	}
}

// TestReconcileDiscardsNothingPersisted is the no-staging counterpart: a stale
// marker with empty stores and no verified snapshot must be dropped so retry
// can start clean.
func TestReconcileDiscardsNothingPersisted(t *testing.T) {
	exB, sdbB := newTestExecutor(t)
	defer exB.Close()
	defer sdbB.Close()

	marker := &snapshotImportMarker{
		Height: 5, BlockHash: [32]byte{0x01}, StateRoot: [32]byte{0x02},
		ChainID: "test-chain", Phase: phaseStarted,
	}
	if err := exB.writeSnapshotMarker(marker); err != nil {
		t.Fatal(err)
	}

	if err := exB.ReconcileSnapshotImport(); err != nil {
		t.Fatalf("reconcile: %v", err)
	}
	if got, err := exB.readSnapshotMarker(); err != nil || got != nil {
		t.Fatalf("marker after recovery = (%v,%v), want (nil,nil)", got, err)
	}
}

// TestReconcileRefusesCorruptedStaging simulates a crash after the block
// landed, but the retained snapshot has been corrupted. Recovery must refuse
// rather than import leaves that no longer hash to the committed root.
func TestReconcileRefusesCorruptedStaging(t *testing.T) {
	exA, _, _, _, _, _ := threeBlockChain(t)
	snap, err := exA.ExportStateSnapshot()
	if err != nil {
		t.Fatalf("export: %v", err)
	}

	exB, sdbB := newTestExecutor(t)
	defer exB.Close()
	defer sdbB.Close()

	staged := *snap
	staged.Leaves = append([]types.StateLeaf(nil), snap.Leaves...)
	staged.Leaves[0].Value = append([]byte(nil), staged.Leaves[0].Value...)
	staged.Leaves[0].Value[0] ^= 0x01

	marker := &snapshotImportMarker{
		Height: snap.Height, BlockHash: snap.Block.Hash, StateRoot: snap.Block.Header.StateRoot,
		ChainID: snap.Block.Header.ChainID, Phase: phaseBlockStored,
	}
	if err := exB.writeSnapshotMarker(marker); err != nil {
		t.Fatal(err)
	}
	if err := exB.writeSnapshotStaging(&staged); err != nil {
		t.Fatal(err)
	}
	if err := exB.storeBlock(snap.Block); err != nil {
		t.Fatal(err)
	}

	if err := exB.ReconcileSnapshotImport(); err == nil {
		t.Fatal("reconcile accepted a corrupted retained snapshot")
	}
	if h, ok := sdbB.AppliedHeight(); ok {
		t.Fatalf("corrupted snapshot was imported anyway: applied height = %d", h)
	}
	if got, err := exB.readSnapshotMarker(); err != nil || got == nil {
		t.Fatalf("marker should still be present after refused recovery, got (%v,%v)", got, err)
	}
}

// R4: matching applied state without the head must not drop evidence. Staging
// that still has the block lets recovery restore it, then delete.
func TestReconcileRestoresMissingBlockWhenStateMatches(t *testing.T) {
	exA, _, _, _, _, _ := threeBlockChain(t)
	snap, err := exA.ExportStateSnapshot()
	if err != nil {
		t.Fatal(err)
	}
	exB, sdbB := newTestExecutor(t)
	defer exB.Close()
	defer sdbB.Close()
	if err := sdbB.ImportSnapshot(snap.Leaves, snap.Height, snap.Block.Header.StateRoot); err != nil {
		t.Fatal(err)
	}
	marker := &snapshotImportMarker{
		Height: snap.Height, BlockHash: snap.Block.Hash, StateRoot: snap.Block.Header.StateRoot,
		ChainID: snap.Block.Header.ChainID, Phase: phaseComplete,
	}
	if err := exB.writeSnapshotMarker(marker); err != nil {
		t.Fatal(err)
	}
	if err := exB.writeSnapshotStaging(snap); err != nil {
		t.Fatal(err)
	}
	if err := exB.ReconcileSnapshotImport(); err != nil {
		t.Fatalf("reconcile: %v", err)
	}
	got, err := exB.GetBlockByHeight(snap.Height)
	if err != nil || got.Hash != snap.Block.Hash {
		t.Fatalf("restored block = (%v, %v)", got, err)
	}
	if m, _ := exB.readSnapshotMarker(); m != nil {
		t.Fatal("evidence should be gone after restore")
	}
}

// R4: matching state, missing block, no staging — keep the marker.
func TestReconcileKeepsEvidenceWhenStateMatchesAndBlockMissing(t *testing.T) {
	exA, _, _, _, _, _ := threeBlockChain(t)
	snap, err := exA.ExportStateSnapshot()
	if err != nil {
		t.Fatal(err)
	}
	exB, sdbB := newTestExecutor(t)
	defer exB.Close()
	defer sdbB.Close()
	if err := sdbB.ImportSnapshot(snap.Leaves, snap.Height, snap.Block.Header.StateRoot); err != nil {
		t.Fatal(err)
	}
	marker := &snapshotImportMarker{
		Height: snap.Height, BlockHash: snap.Block.Hash, StateRoot: snap.Block.Header.StateRoot,
		ChainID: snap.Block.Header.ChainID, Phase: phaseComplete,
	}
	if err := exB.writeSnapshotMarker(marker); err != nil {
		t.Fatal(err)
	}
	if err := exB.ReconcileSnapshotImport(); !errors.Is(err, ErrSnapshotImportIncomplete) {
		t.Fatalf("reconcile without a staged head = %v, want retryable incomplete import", err)
	}
	if m, _ := exB.readSnapshotMarker(); m == nil {
		t.Fatal("marker was dropped even though the block is still missing")
	}
	if height, needed, err := exB.MissingAppliedSnapshotHead(); err != nil || !needed || height != snap.Height {
		t.Fatalf("recovery target = %d, %t, %v; want height %d", height, needed, err, snap.Height)
	}
	old, err := exA.GetBlockByHeight(snap.Height - 1)
	if err != nil {
		t.Fatal(err)
	}
	if err := exB.RestoreAppliedSnapshotHead(old); err == nil {
		t.Fatal("restored a different block from the checkpoint in the marker")
	}
	if err := exB.RestoreAppliedSnapshotHead(snap.Block); err != nil {
		t.Fatalf("restore authenticated checkpoint: %v", err)
	}
	if got, err := exB.LatestBlock(); err != nil || got == nil || got.Hash != snap.Block.Hash || exB.HasIncompleteSnapshotImport() {
		t.Fatalf("recovered block = (%v, %v), marker = %t", got, err, exB.HasIncompleteSnapshotImport())
	}
	if committed := sdbB.CommittedView(); !committed.HeightKnown || committed.Height != snap.Height ||
		committed.Root != snap.Block.Header.StateRoot {
		t.Fatalf("restoring the head changed committed state: %+v", committed)
	}
}

// R4: missing block + dirty/mismatched state must never delete evidence.
func TestReconcileKeepsEvidenceWhenStateMismatchedAndBlockMissing(t *testing.T) {
	ex, sdb := newTestExecutor(t)
	defer ex.Close()
	defer sdb.Close()
	fund(t, sdb, testAddr(0x42), 100)
	marker := &snapshotImportMarker{
		Height: 3, BlockHash: [32]byte{0x09}, StateRoot: [32]byte{0x0a},
		ChainID: "test-chain", Phase: phaseStarted,
	}
	if err := ex.writeSnapshotMarker(marker); err != nil {
		t.Fatal(err)
	}
	if err := ex.ReconcileSnapshotImport(); err == nil {
		t.Fatal("mismatched state + missing block must not look like a clean slate")
	}
	if m, _ := ex.readSnapshotMarker(); m == nil {
		t.Fatal("evidence dropped on missing block + mismatched state")
	}
}

// R4: legacy interrupted import (block stored, no staging) is retryable.
func TestReconcileLegacyNoStagingIsIncomplete(t *testing.T) {
	exA, _, _, _, _, _ := threeBlockChain(t)
	snap, err := exA.ExportStateSnapshot()
	if err != nil {
		t.Fatal(err)
	}
	exB, sdbB := newTestExecutor(t)
	defer exB.Close()
	defer sdbB.Close()
	marker := &snapshotImportMarker{
		Height: snap.Height, BlockHash: snap.Block.Hash, StateRoot: snap.Block.Header.StateRoot,
		ChainID: snap.Block.Header.ChainID, Phase: phaseBlockStored,
	}
	if err := exB.writeSnapshotMarker(marker); err != nil {
		t.Fatal(err)
	}
	if err := exB.storeBlock(snap.Block); err != nil {
		t.Fatal(err)
	}
	// An incomplete R3 download must not make reconcile fatal: the retry
	// path still owns that directory.
	dl, err := state.OpenSnapshotDownload(exB.snapshotDownloadPath(), 1<<20)
	if err != nil {
		t.Fatal(err)
	}
	if err := dl.AcceptHead(snap.Block, snap.Height); err != nil {
		t.Fatal(err)
	}
	if len(snap.Leaves) == 0 {
		t.Fatal("need leaves")
	}
	if err := dl.AppendPage(snap.Leaves[:1], snap.Leaves[0].Key, false, "partial"); err != nil {
		t.Fatal(err)
	}
	err = exB.ReconcileSnapshotImport()
	if err == nil || !errors.Is(err, ErrSnapshotImportIncomplete) {
		t.Fatalf("legacy no-staging / partial download = %v, want ErrSnapshotImportIncomplete", err)
	}
	if m, _ := exB.readSnapshotMarker(); m == nil {
		t.Fatal("marker dropped on a retryable incomplete import")
	}
	if !exB.HasIncompleteSnapshotImport() {
		t.Fatal("HasIncompleteSnapshotImport = false")
	}

	if err := exB.ReconcileState(); err != nil {
		t.Fatalf("ReconcileState during incomplete snapshot import = %v, want nil (must not replay the snapshot head)", err)
	}
	if h, ok := sdbB.AppliedHeight(); ok {
		t.Fatalf("ReconcileState applied height %d; it must not replay a snapshot head", h)
	}
	if err := exB.ImportStateSnapshot(snap); err != nil {
		t.Fatalf("resume import: %v", err)
	}
	if h, ok := sdbB.AppliedHeight(); !ok || h != snap.Height {
		t.Fatalf("applied after resume = (%d,%v)", h, ok)
	}
	if m, _ := exB.readSnapshotMarker(); m != nil {
		t.Fatal("marker left after resumed import")
	}
}

// TestReconcileResumesInterruptedBoundedBatchPublish simulates a crash in the
// middle of ImportSnapshotJSONLResume's bounded-batch publish: the block is
// stored and the leaf VALUES were written, but the height marker (written last)
// never landed. Recovery must recognise the resumable partial state and re-run
// the import from the retained, verified download — not refuse it as a mismatch
// or discard the evidence.
func TestReconcileResumesInterruptedBoundedBatchPublish(t *testing.T) {
	t.Run("retained download", func(t *testing.T) { testResumeInterruptedSnapshot(t, "") })
	t.Run("renewed inline snapshot", func(t *testing.T) { testResumeInterruptedSnapshot(t, "inline") })
	t.Run("renewed chunked snapshot", func(t *testing.T) { testResumeInterruptedSnapshot(t, "chunked") })
}

func testResumeInterruptedSnapshot(t *testing.T, retry string) {
	t.Helper()
	exA, _, _, _, _, _ := threeBlockChain(t)
	snap, err := exA.ExportStateSnapshot()
	if err != nil {
		t.Fatalf("export: %v", err)
	}

	statePath := t.TempDir()
	chainPath := t.TempDir()
	sdbB, err := state.NewStateDB(statePath)
	if err != nil {
		t.Fatal(err)
	}
	exB, err := NewExecutor(sdbB, chainPath)
	if err != nil {
		t.Fatal(err)
	}

	marker := &snapshotImportMarker{
		Height: snap.Height, BlockHash: snap.Block.Hash, StateRoot: snap.Block.Header.StateRoot,
		ChainID: snap.Block.Header.ChainID, Phase: phaseBlockStored,
	}
	if err := exB.writeSnapshotMarker(marker); err != nil {
		t.Fatal(err)
	}
	if err := exB.storeBlock(snap.Block); err != nil {
		t.Fatal(err)
	}

	stageDownload := func(ex *Executor) {
		t.Helper()
		dl, err := state.OpenSnapshotDownload(ex.snapshotDownloadPath(), 1<<20)
		if err != nil {
			t.Fatal(err)
		}
		if err := dl.AcceptHead(snap.Block, snap.Height); err != nil {
			t.Fatal(err)
		}
		if err := dl.AppendPage(snap.Leaves, nil, true, ""); err != nil {
			t.Fatal(err)
		}
	}
	if retry == "" {
		stageDownload(exB)
	}

	// Simulate the interrupted publish: close everything, write the leaf values
	// directly (no height marker), and reopen so loadLeaves repopulates the
	// in-memory index — exactly what a restart would observe.
	if err := exB.Close(); err != nil {
		t.Fatal(err)
	}
	if err := sdbB.Close(); err != nil {
		t.Fatal(err)
	}
	rawDB, err := leveldb.OpenFile(statePath, nil)
	if err != nil {
		t.Fatal(err)
	}
	partial := new(leveldb.Batch)
	for _, l := range snap.Leaves[:1] {
		partial.Put(l.Key, l.Value)
	}
	if err := rawDB.Write(partial, nil); err != nil {
		rawDB.Close()
		t.Fatal(err)
	}
	rawDB.Close()

	sdbB2, err := state.NewStateDB(statePath)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = sdbB2.Close() })
	exB2, err := NewExecutor(sdbB2, chainPath)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = exB2.Close() })

	if !sdbB2.CanResumeSnapshotImport() {
		t.Fatal("partial publish must be resumable")
	}

	if retry != "" {
		if err := exB2.ReconcileSnapshotImport(); !errors.Is(err, ErrSnapshotImportIncomplete) {
			t.Fatalf("reconcile without staging = %v, want retryable incomplete import", err)
		}
		if retry == "inline" {
			err = exB2.ImportStateSnapshot(snap)
		} else {
			stageDownload(exB2)
			err = exB2.ImportSnapshotDownload(exB2.snapshotDownloadPath())
		}
	} else {
		err = exB2.ReconcileSnapshotImport()
	}
	if err != nil {
		t.Fatalf("complete the interrupted import: %v", err)
	}

	if h, ok := sdbB2.AppliedHeight(); !ok || h != snap.Height {
		t.Fatalf("applied height after resume = (%d,%v), want (%d,true)", h, ok, snap.Height)
	}
	if root, _ := sdbB2.StateRoot(); root != snap.Block.Header.StateRoot {
		t.Fatalf("state root after resume = %x, want %x", root[:8], snap.Block.Header.StateRoot[:8])
	}
	if got, err := exB2.readSnapshotMarker(); err != nil || got != nil {
		t.Fatalf("marker after resume = (%v,%v), want (nil,nil)", got, err)
	}
}

// Leftover marker after a successful import, with the tip already past the
// snapshot height: recovery must drop evidence and allow ordinary reconcile.
func TestReconcileDropsLeftoverMarkerAfterChainAdvances(t *testing.T) {
	exA, _, vpub, vpriv, _, _ := threeBlockChain(t)
	snap, err := exA.ExportStateSnapshot()
	if err != nil {
		t.Fatalf("export: %v", err)
	}

	exB, sdbB := newTestExecutor(t)
	t.Cleanup(func() {
		if err := errors.Join(exB.Close(), sdbB.Close()); err != nil {
			t.Errorf("close recovery test databases: %v", err)
		}
	})
	if err := exB.ImportStateSnapshot(snap); err != nil {
		t.Fatalf("import: %v", err)
	}
	marker := newSnapshotImportMarker(snap.Block)
	marker.Phase = phaseComplete
	if err := exB.writeSnapshotMarker(marker); err != nil {
		t.Fatalf("reintroduce marker: %v", err)
	}
	if !exB.HasIncompleteSnapshotImport() {
		t.Fatal("marker was not reintroduced")
	}

	vaddr := qcrypto.DeriveAddress(vpub)
	next, err := exB.ProduceBlock(nil, vaddr, vpub.Bytes(), vpriv, snap.Block.Hash, snap.Height+1)
	if err != nil {
		t.Fatalf("advance past snapshot: %v", err)
	}
	view := sdbB.CommittedView()
	if !view.HeightKnown || view.Height != next.Header.Height {
		t.Fatalf("committed height = %+v, want %d", view, next.Header.Height)
	}

	if err := exB.ReconcileSnapshotImport(); err != nil {
		t.Fatalf("ReconcileSnapshotImport after advance: %v", err)
	}
	if exB.HasIncompleteSnapshotImport() {
		t.Fatal("leftover marker remained after a fulfilled, superseded import")
	}
	if err := exB.ReconcileState(); err != nil {
		t.Fatalf("ReconcileState after clearing leftover marker: %v", err)
	}
	if !exB.StoresAligned() {
		t.Fatal("stores not aligned after recovery")
	}
}

// Leftover marker plus a later stored head that still needs state replay:
// catch-up must finish before evidence is dropped.
func TestReconcileCatchesUpPastLeftoverSnapshotMarker(t *testing.T) {
	exA, _, vpub, vpriv, _, _ := threeBlockChain(t)
	snap, err := exA.ExportStateSnapshot()
	if err != nil {
		t.Fatalf("export: %v", err)
	}

	exB, sdbB := newTestExecutor(t)
	t.Cleanup(func() {
		if err := errors.Join(exB.Close(), sdbB.Close()); err != nil {
			t.Errorf("close recovery test databases: %v", err)
		}
	})
	if err := exB.ImportStateSnapshot(snap); err != nil {
		t.Fatalf("import: %v", err)
	}
	marker := newSnapshotImportMarker(snap.Block)
	marker.Phase = phaseComplete
	if err := exB.writeSnapshotMarker(marker); err != nil {
		t.Fatalf("reintroduce marker: %v", err)
	}

	vaddr := qcrypto.DeriveAddress(vpub)
	advanced, err := exB.ProduceBlock(nil, vaddr, vpub.Bytes(), vpriv, snap.Block.Hash, snap.Height+1)
	if err != nil {
		t.Fatalf("produce %d: %v", snap.Height+1, err)
	}
	pending, err := exB.BuildProposal(nil, vaddr, vpub.Bytes(), vpriv, advanced.Hash, advanced.Header.Height+1)
	if err != nil {
		t.Fatalf("build %d: %v", advanced.Header.Height+1, err)
	}
	sdbB.FailNextCommit(errors.New("injected state write failure"))
	if err := exB.ExecuteBlock(pending); err == nil {
		t.Fatal("ExecuteBlock succeeded after injected commit failure")
	}
	head, err := exB.LatestBlock()
	if err != nil || head == nil || head.Hash != pending.Hash {
		t.Fatalf("head after partial apply = (%v, %v)", head, err)
	}
	if h, ok := sdbB.AppliedHeight(); !ok || h != advanced.Header.Height {
		t.Fatalf("applied height = (%d,%t), want %d", h, ok, advanced.Header.Height)
	}
	if !exB.HasIncompleteSnapshotImport() {
		t.Fatal("marker must remain until catch-up finishes")
	}

	if err := exB.ReconcileSnapshotImport(); err != nil {
		t.Fatalf("ReconcileSnapshotImport with head ahead of state: %v", err)
	}
	if exB.HasIncompleteSnapshotImport() {
		t.Fatal("marker remained after catch-up past the fulfilled snapshot")
	}
	if !exB.StoresAligned() {
		t.Fatal("stores not aligned after catch-up")
	}
	if h, ok := sdbB.AppliedHeight(); !ok || h != pending.Header.Height {
		t.Fatalf("applied height after catch-up = (%d,%t), want %d", h, ok, pending.Header.Height)
	}
	if err := exB.ReconcileState(); err != nil {
		t.Fatalf("ReconcileState: %v", err)
	}
}

// A tip that disagrees with committed state after the snapshot height must not
// look like a leftover fulfilled marker.
func TestReconcileKeepsEvidenceWhenTipDisagreesPastSnapshot(t *testing.T) {
	exA, _, vpub, vpriv, _, _ := threeBlockChain(t)
	snap, err := exA.ExportStateSnapshot()
	if err != nil {
		t.Fatalf("export: %v", err)
	}

	exB, sdbB := newTestExecutor(t)
	t.Cleanup(func() {
		if err := errors.Join(exB.Close(), sdbB.Close()); err != nil {
			t.Errorf("close recovery test databases: %v", err)
		}
	})
	if err := exB.ImportStateSnapshot(snap); err != nil {
		t.Fatalf("import: %v", err)
	}
	marker := newSnapshotImportMarker(snap.Block)
	marker.Phase = phaseComplete
	if err := exB.writeSnapshotMarker(marker); err != nil {
		t.Fatalf("reintroduce marker: %v", err)
	}
	vaddr := qcrypto.DeriveAddress(vpub)
	if _, err := exB.ProduceBlock(nil, vaddr, vpub.Bytes(), vpriv, snap.Block.Hash, snap.Height+1); err != nil {
		t.Fatalf("advance: %v", err)
	}
	// Corrupt the committed tip root without moving height so stores disagree
	// and ordinary catch-up has nothing to replay.
	fund(t, sdbB, testAddr(0xee), 1)
	if exB.StoresAligned() {
		t.Fatal("expected stores to disagree after corrupting state")
	}
	if err := exB.ReconcileSnapshotImport(); err == nil {
		t.Fatal("mismatched tip past the snapshot must keep evidence")
	}
	if !exB.HasIncompleteSnapshotImport() {
		t.Fatal("evidence dropped despite a disagreeing tip")
	}
}
