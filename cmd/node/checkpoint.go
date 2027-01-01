package main

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"

	"github.com/spf13/cobra"
	"github.com/splendor-protocol/splendor-quantum-blockchain/core/block"
	"github.com/splendor-protocol/splendor-quantum-blockchain/core/persist"
	"github.com/splendor-protocol/splendor-quantum-blockchain/core/state"
	"github.com/splendor-protocol/splendor-quantum-blockchain/core/types"
)

// Export a portable checkpoint from a stopped, fully validating node. Always use
// a fresh output directory so a failed run cannot replace a working checkpoint.
func newExportCheckpointCmd() *cobra.Command {
	var limit int64
	var expectHeight uint64
	var expectBlockHash, expectVotesHash string
	cmd := &cobra.Command{Use: "export-checkpoint DATA_DIR NEW_ARCHIVE_DIR", Short: "Export the finalized state and block from a stopped node", Args: cobra.ExactArgs(2), RunE: func(cmd *cobra.Command, args []string) (result error) {
		if limit <= 0 {
			return errors.New("positive archive byte limit required")
		}
		blockPin, err := parsePinnedHash("--expect-block-hash", expectBlockHash)
		if err != nil {
			return err
		}
		votesPin, err := parsePinnedHash("--expect-votes-hash", expectVotesHash)
		if err != nil {
			return err
		}
		if cmd.Flags().Changed("expect-block-hash") && (blockPin == nil || *blockPin == ([32]byte{})) {
			return errors.New("--expect-block-hash must be nonzero")
		}
		if cmd.Flags().Changed("expect-votes-hash") && (votesPin == nil || *votesPin == ([32]byte{})) {
			return errors.New("--expect-votes-hash must be nonzero")
		}
		for _, name := range []string{"chain", "state"} {
			info, err := os.Stat(filepath.Join(args[0], name, "CURRENT"))
			if err != nil || !info.Mode().IsRegular() {
				return fmt.Errorf("no %s database under the specified data directory", name)
			}
		}
		s, err := state.NewStateDB(filepath.Join(args[0], "state"))
		if err != nil {
			return err
		}
		defer func() { result = errors.Join(result, s.Close()) }()
		e, err := block.NewExecutor(s, filepath.Join(args[0], "chain"))
		if err != nil {
			return err
		}
		defer func() { result = errors.Join(result, e.Close()) }()
		page, err := e.ExportStateSnapshotChunk(nil, block.MaxSnapshotChunkLeaves)
		if err != nil {
			return err
		}
		if page.Block == nil {
			return errors.New("missing checkpoint head")
		}
		if err := page.Block.Validate(); err != nil {
			return err
		}
		if cmd.Flags().Changed("expect-height") && page.Height != expectHeight {
			return fmt.Errorf("checkpoint source is at height %d, expected %d", page.Height, expectHeight)
		}
		if blockPin != nil && page.Block.Hash != *blockPin {
			return fmt.Errorf("checkpoint block hash %x does not match expected %x", page.Block.Hash, *blockPin)
		}
		votesHash := types.ComputeQCRoot(page.Block.Votes)
		if votesPin != nil && votesHash != *votesPin {
			return fmt.Errorf("checkpoint votes hash %x does not match expected %x", votesHash, *votesPin)
		}
		if err := os.Mkdir(args[1], 0o700); err != nil {
			return err
		}
		complete := false
		defer func() {
			if !complete {
				if err := os.RemoveAll(args[1]); err != nil {
					result = errors.Join(result, fmt.Errorf("remove incomplete checkpoint export: %w", err))
				}
			}
		}()
		d, err := state.OpenSnapshotDownload(args[1], limit)
		if err != nil {
			return err
		}
		if err := d.AcceptHead(page.Block, page.Height); err != nil {
			return err
		}
		for {
			if page.Height != d.Height() {
				return fmt.Errorf("checkpoint state moved from height %d to %d during export", d.Height(), page.Height)
			}
			if err := d.AppendPage(page.Leaves, page.NextKey, page.Done, ""); err != nil {
				return err
			}
			if d.Progress().LeafFileBytes > limit {
				return state.ErrSnapshotDownloadTooLarge
			}
			if page.Done {
				break
			}
			page, err = e.ExportStateSnapshotChunk(d.AfterKey(), block.MaxSnapshotChunkLeaves)
			if err != nil {
				return err
			}
		}
		if err := d.VerifyRoot(); err != nil {
			return err
		}
		// The archive files are durable inside the directory. Persist the
		// new directory entry as well before reporting a completed export.
		if err := persist.SyncDir(filepath.Dir(filepath.Clean(d.Dir()))); err != nil {
			return fmt.Errorf("sync checkpoint output parent: %w", err)
		}
		complete = true
		_, err = fmt.Fprintf(cmd.OutOrStdout(), "height=%d block_hash=%x votes_hash=%x state_root=%x leaf_file_bytes=%d\n",
			d.Height(), d.BlockHash(), votesHash, d.StateRoot(), d.Progress().LeafFileBytes)
		return err
	}}
	cmd.Flags().Int64Var(&limit, "max-bytes", state.DefaultMaxSnapshotDiskBytes, "Maximum archive bytes")
	cmd.Flags().Uint64Var(&expectHeight, "expect-height", 0, "Refuse export unless the committed state is at this height")
	cmd.Flags().StringVar(&expectBlockHash, "expect-block-hash", "", "Refuse export unless the checkpoint block hash matches this pin")
	cmd.Flags().StringVar(&expectVotesHash, "expect-votes-hash", "", "Refuse export unless the attached certificate hash matches this pin")
	return cmd
}
