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

// authoritySpecs is every amendment this binary may apply: the compiled
// records, plus a lab profile in a binary built with -tags authoritylab.
func authoritySpecs() ([]authority.Spec, error) {
	specs := authority.Compiled()
	lab, err := labAuthoritySpecs()
	if err != nil {
		return nil, err
	}
	return append(specs, lab...), nil
}

// installAuthority selects this chain's validator authority amendment and
// installs it on the executor.
//
// The amendment is chosen by the chain's genesis hash when the node knows it
// (block 0 stored, or --genesis-hash), and otherwise by the genesis validator
// key given with --validator-pubkey-hex, so a joiner that pins only that key
// is held to the amendment from its first block. A genesis hash learned later
// is checked against the record, or selects one, inside the executor.
//
// expectNetwork is --authority-network: when set, the node refuses to start
// unless this binary carries a complete amendment for exactly that network and
// this node's chain matches it.
//
// candidates are further keys this node treats as the genesis validator (a
// validator's own wallet when it pins no trusted key, the key a local genesis
// document names): they select a record while the genesis hash is unknown and
// refuse a database whose genesis is another chain's.
func installAuthority(executor *block.Executor, chainID string, genesisPin *[32]byte, trustedKeyHex string, candidates [][]byte, expectNetwork string) (*authority.Amendment, error) {
	specs, err := authoritySpecs()
	if err != nil {
		return nil, err
	}
	var key []byte
	if trustedKeyHex != "" {
		key, err = hex.DecodeString(strings.TrimPrefix(trustedKeyHex, "0x"))
		if err != nil {
			return nil, fmt.Errorf("--validator-pubkey-hex: %w", err)
		}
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
	if g, ok := executor.GenesisHash(); ok {
		if genesisPin != nil && *genesisPin != g {
			return nil, fmt.Errorf("--genesis-hash %x differs from this database's genesis %x", genesisPin[:8], g[:8])
		}
		id.GenesisHash = &g
	}
	a, err := authority.Resolve(id, specs)
	if err != nil {
		return nil, fmt.Errorf("validator authority amendment: %w", err)
	}
	resolve := func(g [32]byte) (*authority.Amendment, error) {
		return authority.Resolve(authority.Identity{ChainID: chainID, GenesisHash: &g, GenesisHashPinned: genesisPin != nil,
			GenesisValidatorKey: key, CandidateKeys: candidates}, specs)
	}
	if err := executor.WithAuthority(a, resolve); err != nil {
		return nil, fmt.Errorf("validator authority amendment: %w", err)
	}
	if a, err = executor.Authority(); err != nil {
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
