package main

import (
	"bytes"
	"errors"
	"fmt"
	"math/big"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/splendor-protocol/splendor-quantum-blockchain/core/block"
	qcrypto "github.com/splendor-protocol/splendor-quantum-blockchain/core/crypto"
	"github.com/splendor-protocol/splendor-quantum-blockchain/core/forks"
	"github.com/splendor-protocol/splendor-quantum-blockchain/core/state"
	"github.com/splendor-protocol/splendor-quantum-blockchain/core/types"
)

func checkpointSource(t *testing.T) (string, *types.Block) {
	t.Helper()
	withCleanChainID(t)
	dir := t.TempDir()
	sdb, err := state.NewStateDB(filepath.Join(dir, "state"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if err := sdb.Close(); err != nil {
			t.Error(err)
		}
	}()
	ex, err := block.NewExecutor(sdb, filepath.Join(dir, "chain"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if err := ex.Close(); err != nil {
			t.Error(err)
		}
	}()
	pub, priv := qcrypto.KeypairFromSeed([qcrypto.SeedSize]byte{1})
	defer priv.Zeroize()
	addr := qcrypto.DeriveAddress(pub)
	acc := types.NewAccount(addr)
	acc.AddBalance(big.NewInt(1_000_000))
	sdb.SetAccount(acc)
	if _, err := sdb.Commit(); err != nil {
		t.Fatal(err)
	}
	ex.SetForks(forks.Schedule{
		forks.ModuleRevertV1: 1, forks.ModulesV2: 1, forks.ValidatorsV1: 1,
		forks.MultiValidator: 1, forks.ValidatorsAdmissionV1: 1, forks.ValidatorsHardeningV1: 1,
	})
	ex.WithGenesisValidatorKey(pub.Bytes)
	head, err := ex.BuildProposal(nil, addr, pub.Bytes(), priv, [32]byte{}, 1)
	if err != nil {
		t.Fatal(err)
	}
	vote := types.QCVote{AlgID: qcrypto.AlgMLDSA65, Height: 1, BlockHash: head.Hash, ValidatorAddr: addr}
	digest, err := vote.Hash()
	if err != nil {
		t.Fatal(err)
	}
	vote.Signature, err = qcrypto.Sign(priv, digest[:], qcrypto.CtxVote)
	if err != nil {
		t.Fatal(err)
	}
	head.Votes = []types.QCVote{vote}
	root := types.ComputeQCRoot(head.Votes)
	head.Header.QCRoot = root[:]
	if err := ex.ExecuteBlock(head); err != nil {
		t.Fatal(err)
	}
	return dir, head
}

func TestExportCheckpointCleansIncompleteOutput(t *testing.T) {
	source, _ := checkpointSource(t)
	dst := filepath.Join(t.TempDir(), "archive")
	run := func(flags ...string) error {
		cmd := newExportCheckpointCmd()
		cmd.SetArgs(append([]string{source, dst}, flags...))
		var out bytes.Buffer
		cmd.SetOut(&out)
		cmd.SetErr(&out)
		return cmd.Execute()
	}
	if err := run("--max-bytes", "1"); !errors.Is(err, state.ErrSnapshotDownloadTooLarge) {
		t.Fatalf("small archive limit: got %v, want size-limit error", err)
	}
	if _, err := os.Lstat(dst); !os.IsNotExist(err) {
		t.Fatalf("incomplete archive was retained, stat error = %v", err)
	}
	if err := run(); err != nil {
		t.Fatalf("retry at the same destination: %v", err)
	}
	if err := run("--max-bytes", "1"); !errors.Is(err, os.ErrExist) {
		t.Fatalf("existing destination: got %v, want path-exists error", err)
	}
	archive, err := state.OpenSnapshotArchive(dst, state.DefaultMaxSnapshotDiskBytes)
	if err != nil {
		t.Fatal(err)
	}
	if err := archive.VerifyRoot(); err != nil {
		t.Fatalf("a rejected re-export changed the completed archive: %v", err)
	}
}

func TestExportCheckpointPreservesArchiveOnOutputError(t *testing.T) {
	source, _ := checkpointSource(t)
	dst := filepath.Join(t.TempDir(), "archive")
	out, err := os.CreateTemp(t.TempDir(), "output")
	if err != nil {
		t.Fatal(err)
	}
	if err := out.Close(); err != nil {
		t.Fatal(err)
	}
	cmd := newExportCheckpointCmd()
	cmd.SetOut(out)
	if err := cmd.RunE(cmd, []string{source, dst + string(os.PathSeparator)}); !errors.Is(err, os.ErrClosed) {
		t.Fatalf("export with closed output stream = %v, want output error", err)
	}
	archive, err := state.OpenSnapshotArchive(dst, state.DefaultMaxSnapshotDiskBytes)
	if err != nil {
		t.Fatalf("completed archive is unavailable after the output error: %v", err)
	}
	if err := archive.VerifyRoot(); err != nil {
		t.Fatalf("completed archive is invalid after the output error: %v", err)
	}
}

func TestExportCheckpointExpectedPins(t *testing.T) {
	source, head := checkpointSource(t)
	blockHash := fmt.Sprintf("%x", head.Hash)
	votesHash := fmt.Sprintf("%x", types.ComputeQCRoot(head.Votes))
	otherHash := strings.Repeat("a1", 32)
	for _, tc := range []struct {
		name    string
		flags   []string
		wantErr string
	}{
		{name: "legacy invocation"},
		{name: "all pins match", flags: []string{"--expect-height", "1", "--expect-block-hash", blockHash, "--expect-votes-hash", votesHash}},
		{name: "wrong height", flags: []string{"--expect-height", "0"}, wantErr: "at height 1, expected 0"},
		{name: "wrong block", flags: []string{"--expect-block-hash", otherHash}, wantErr: "checkpoint block hash"},
		{name: "wrong certificate", flags: []string{"--expect-votes-hash", otherHash}, wantErr: "checkpoint votes hash"},
		{name: "empty pin", flags: []string{"--expect-block-hash", ""}, wantErr: "must be nonzero"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dst := filepath.Join(t.TempDir(), "archive")
			cmd := newExportCheckpointCmd()
			cmd.SetArgs(append([]string{source, dst}, tc.flags...))
			var out bytes.Buffer
			cmd.SetOut(&out)
			cmd.SetErr(&out)
			err := cmd.Execute()
			if tc.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
					t.Fatalf("export error = %v, want %q", err, tc.wantErr)
				}
				if _, err := os.Lstat(dst); !os.IsNotExist(err) {
					t.Fatalf("archive directory was touched, stat error = %v", err)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			leaves, err := os.Stat(filepath.Join(dst, "leaves.jsonl"))
			if err != nil {
				t.Fatal(err)
			}
			if !strings.HasSuffix(out.String(), fmt.Sprintf(" leaf_file_bytes=%d\n", leaves.Size())) {
				t.Fatalf("export did not report the unpacked leaf file size (%d bytes): %s", leaves.Size(), &out)
			}
			if _, err := state.OpenSnapshotArchive(dst, leaves.Size()-1); !errors.Is(err, state.ErrSnapshotDownloadTooLarge) {
				t.Fatalf("import below reported size: got %v, want size-limit error", err)
			}
			archive, err := state.OpenSnapshotArchive(dst, leaves.Size())
			if err != nil {
				t.Fatalf("import at reported size: %v", err)
			}
			if err := archive.VerifyRoot(); err != nil {
				t.Fatal(err)
			}
			if archive.Height() != 1 || archive.BlockHash() != head.Hash ||
				!strings.Contains(out.String(), "block_hash="+blockHash+" votes_hash="+votesHash) {
				t.Fatalf("unexpected checkpoint export: %s", &out)
			}
		})
	}
}
