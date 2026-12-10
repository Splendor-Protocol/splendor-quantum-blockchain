package main

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"

	"github.com/spf13/cobra"
	"github.com/splendor-protocol/splendor-quantum-blockchain/core/block"
	"github.com/splendor-protocol/splendor-quantum-blockchain/core/state"
	"github.com/splendor-protocol/splendor-quantum-blockchain/core/types"
)

// Export a portable checkpoint from a stopped, fully validating node. Always use
// a fresh output directory so a failed run cannot replace a working checkpoint.
func newExportCheckpointCmd() *cobra.Command {
	var limit int64
	cmd := &cobra.Command{Use: "export-checkpoint DATA_DIR NEW_ARCHIVE_DIR", Short: "Export the finalized state and block from a stopped node", Args: cobra.ExactArgs(2), RunE: func(cmd *cobra.Command, args []string) (result error) {
		if limit <= 0 {
			return errors.New("positive archive byte limit required")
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
		if err := os.Mkdir(args[1], 0o700); err != nil {
			return err
		}
		d, err := state.OpenSnapshotDownload(args[1], limit)
		if err != nil {
			return err
		}
		for {
			page, err := e.ExportStateSnapshotChunk(d.AfterKey(), block.MaxSnapshotChunkLeaves)
			if err != nil {
				return err
			}
			if !d.HasHead() {
				if page.Block == nil {
					return errors.New("missing checkpoint head")
				}
				if err := page.Block.Validate(); err != nil {
					return err
				}
				if err := d.AcceptHead(page.Block, page.Height); err != nil {
					return err
				}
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
		}
		if err := d.VerifyRoot(); err != nil {
			return err
		}
		_, err = fmt.Fprintf(cmd.OutOrStdout(), "height=%d block_hash=%x votes_hash=%x state_root=%x\n", d.Height(), d.BlockHash(), types.ComputeQCRoot(d.Head().Votes), d.StateRoot())
		return err
	}}
	cmd.Flags().Int64Var(&limit, "max-bytes", state.DefaultMaxSnapshotDiskBytes, "Maximum archive bytes")
	return cmd
}
