package authority

// compiled is every amendment this build carries. A node whose chain matches
// one of them applies it; a node whose chain matches none keeps the historical
// rules.
//
// MAINNET VALUES ARE PLACEHOLDERS. The chain identity below is mainnet's own
// (genesis_hash and the genesis validator address as /status reports them),
// so a mainnet node on a build that still carries the placeholders refuses to
// start rather than run without the amendment. Fill in the five values only
// once the sole producer has stopped at H and they have been read from its
// data directory (`sqc-node export-checkpoint` prints height, block_hash,
// votes_hash and state_root), and cross-checked against at least one
// independent follower.
var compiled = []Spec{
	{
		Network:          "mainnet",
		ChainID:          "splendor-quantum-1",
		GenesisHash:      "d865193d3bd88fb4446626940e63b5658275342a0153638079cf9e962332a257",
		GenesisValidator: "SQ:442e905612311035b942f3362ea9d4efa632c1d2581d36356afd2f281afacf7e",
		Height:           0,                                                 // REPLACE: H, the producer's final head under the retired key
		BlockHash:        "REPLACE_WITH_BLOCK_HASH_AT_H",                    // REPLACE: block H's hash (hex)
		StateRoot:        "REPLACE_WITH_STATE_ROOT_AT_H",                    // REPLACE: block H's state root (hex)
		VotesHash:        "REPLACE_WITH_VOTES_HASH_AT_H",                    // REPLACE: block H's certificate commitment (hex)
		Validators:       []string{"REPLACE_WITH_NEW_VALIDATOR_PUBKEY_HEX"}, // REPLACE: replacement public key(s)
	},
}

// Compiled returns a copy of the amendments this build carries.
func Compiled() []Spec {
	out := make([]Spec, len(compiled))
	for i, s := range compiled {
		s.Validators = append([]string(nil), s.Validators...)
		out[i] = s
	}
	return out
}
