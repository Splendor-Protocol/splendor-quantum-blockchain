package main

import (
	"encoding/hex"
	"fmt"
	"strings"

	"github.com/rs/zerolog/log"

	"github.com/splendor-protocol/splendor-quantum-blockchain/core/authority"
	"github.com/splendor-protocol/splendor-quantum-blockchain/core/block"
	genesiscfg "github.com/splendor-protocol/splendor-quantum-blockchain/genesis"
)

// labAuthorityEnv names the lab amendment file. Only a -tags authoritylab
// binary reads it; any other refuses to start when it is set.
const labAuthorityEnv = "SQC_AUTHORITY_LAB_FILE"

// installAuthority selects this chain's validator authority amendment, from the
// compiled records plus a lab profile in a -tags authoritylab binary, and
// installs it on the executor.
//
// The record is chosen by the chain's genesis hash when the node knows it, and
// otherwise by trustedKeyHex (--validator-pubkey-hex) or candidates, further
// keys this node treats as the genesis validator, so a joiner is held to the
// record from its first block. A genesis hash learned later is checked against
// the record, or selects one, inside the executor.
//
// expectNetwork is --authority-network: when set, the node refuses to start
// unless this binary carries a complete record for exactly that network and
// this node's chain matches it.
func installAuthority(executor *block.Executor, chainID string, genesisPin *[32]byte, trustedKeyHex string, candidates [][]byte, expectNetwork string) (*authority.Amendment, error) {
	lab, err := labAuthoritySpecs()
	if err != nil {
		return nil, err
	}
	specs := append(authority.Compiled(), lab...)
	key, err := hex.DecodeString(strings.TrimPrefix(trustedKeyHex, "0x"))
	if err != nil {
		return nil, fmt.Errorf("--validator-pubkey-hex: %w", err)
	}
	id := authority.Identity{ChainID: chainID, GenesisHash: genesisPin, GenesisHashPinned: genesisPin != nil,
		GenesisValidatorKey: key, CandidateKeys: candidates,
		StoredBlock: func(h uint64) ([32]byte, bool) {
			b, err := executor.GetBlockByHeight(h)
			if err != nil || b == nil {
				return [32]byte{}, false
			}
			return b.Hash, true
		}}
	resolve := func(g [32]byte) (*authority.Amendment, error) {
		known := id
		known.GenesisHash = &g
		return authority.Resolve(known, specs)
	}
	if g, ok := executor.GenesisHash(); ok {
		id.GenesisHash = &g
	}
	a, err := authority.Resolve(id, specs)
	if err == nil {
		err = executor.WithAuthority(a, resolve)
	}
	if err != nil {
		return nil, fmt.Errorf("validator authority amendment: %w", err)
	}
	if expectNetwork != "" {
		switch {
		case a == nil:
			return nil, fmt.Errorf("--authority-network %q: this binary carries no amendment for this node's chain "+
				"(or the chain is not known yet: pin --genesis-hash or --validator-pubkey-hex)", expectNetwork)
		case a.Network != expectNetwork:
			return nil, fmt.Errorf("--authority-network %q: this node's chain matches the %q amendment", expectNetwork, a.Network)
		}
	}
	if a != nil {
		log.Info().Str("network", a.Network).Uint64("checkpoint_height", a.Height).
			Str("checkpoint_block", fmt.Sprintf("%x", a.BlockHash[:8])).Int("replacement_validators", a.Size()).
			Str("retired_validator", a.GenesisValidator.String()).
			Msg("Validator authority amendment in force: from the block after the checkpoint only the replacement set seals and certifies")
	}
	return a, nil
}

// authorityCandidateKeys lists the keys, other than --validator-pubkey-hex,
// that name this chain's genesis validator as far as this node knows: its own
// wallet when it runs as a validator without a trusted key (it treats itself
// as the chain's minter), and the key of a local genesis document.
func authorityCandidateKeys(trustedKeyHex string, ownKey []byte, genesisPath string) [][]byte {
	var out [][]byte
	if trustedKeyHex == "" && len(ownKey) > 0 {
		out = append(out, ownKey)
	}
	if genesisPath != "" {
		if doc, err := genesiscfg.LoadFile(genesisPath); err == nil {
			if k, err := hex.DecodeString(strings.TrimPrefix(doc.ValidatorPubKeyHex, "0x")); err == nil && len(k) > 0 {
				out = append(out, k)
			}
		}
	}
	return out
}
