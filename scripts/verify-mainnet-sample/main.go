// Command verify-mainnet-sample checks the fixed historical observations in
// docs/NETWORK_STATUS.md. It reads a JSON array from stdin and never opens a
// node database or contacts a network. It is not a general sync verifier.
package main

import (
	"encoding/json"
	"fmt"
	"io"
	"os"

	"github.com/splendor-protocol/splendor-quantum-blockchain/core/authority"
	qcrypto "github.com/splendor-protocol/splendor-quantum-blockchain/core/crypto"
	"github.com/splendor-protocol/splendor-quantum-blockchain/core/types"
)

func main() {
	if err := verify(os.Stdin); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}

func verify(r io.Reader) error {
	var a *authority.Amendment
	for _, spec := range authority.Compiled() {
		if spec.Network == "mainnet" {
			var err error
			a, err = authority.Parse(spec)
			if err != nil {
				return err
			}
			break
		}
	}
	if a == nil || a.Height != 5908121 || a.Size() != 1 {
		return fmt.Errorf("expected the single-voter mainnet amendment at 5908121")
	}
	const maxBytes = 4 << 20
	raw, err := io.ReadAll(io.LimitReader(r, maxBytes+1))
	if err != nil {
		return err
	}
	if len(raw) > maxBytes {
		return fmt.Errorf("sample exceeds %d bytes", maxBytes)
	}
	var blocks []types.Block
	if err := json.Unmarshal(raw, &blocks); err != nil {
		return err
	}
	heights := []uint64{a.Height, a.Height + 1, 5908466}
	for h := uint64(7305777); h <= 7305796; h++ {
		heights = append(heights, h)
	}
	if len(blocks) != len(heights) {
		return fmt.Errorf("expected %d blocks, got %d", len(heights), len(blocks))
	}
	var txs uint64
	for i, h := range heights {
		b := &blocks[i]
		if b.Header.Height != h || b.Header.ChainID != a.ChainID {
			return fmt.Errorf("expected mainnet block %d at index %d", h, i)
		}
		if err := b.Validate(); err != nil {
			return fmt.Errorf("block %d: %w", h, err)
		}
		if i > 0 && h == heights[i-1]+1 && b.Header.PrevHash != blocks[i-1].Hash {
			return fmt.Errorf("block %d does not extend its predecessor", h)
		}
		key := a.Key(b.Header.ValidatorAddr)
		if h == a.Height {
			if b.Hash != a.BlockHash || b.Header.StateRoot != a.StateRoot || types.ComputeQCRoot(b.Votes) != a.VotesHash {
				return fmt.Errorf("checkpoint pin mismatch at %d", h)
			}
			key = b.ValidatorPubKey
			pub, err := qcrypto.PublicKeyFromBytes(key)
			if err != nil || qcrypto.DeriveAddress(pub) != a.GenesisValidator || b.Header.ValidatorAddr != a.GenesisValidator {
				return fmt.Errorf("unexpected checkpoint signer")
			}
		}
		if err := b.VerifySignature(key); err != nil {
			return fmt.Errorf("producer at %d: %w", h, err)
		}
		if len(b.Votes) != 1 || b.Votes[0].Height != h || b.Votes[0].BlockHash != b.Hash || b.Votes[0].Kind != "" {
			return fmt.Errorf("unexpected single-voter certificate at %d", h)
		}
		if err := b.Votes[0].Verify(key); err != nil {
			return fmt.Errorf("vote at %d: %w", h, err)
		}
		if i <= 3 || i == len(blocks)-1 {
			fmt.Printf("%d %x signer %s timestamp %d\n", h, b.Hash, b.Header.ValidatorAddr, b.Header.Timestamp)
		}
		if i >= 3 {
			txs += uint64(b.Header.TxCount)
		}
	}
	fmt.Printf("verified %d blocks, %d transactions in the 20-block activity sample\n", len(blocks), txs)
	return nil
}
