package authority

// compiled is every amendment this build carries. Ordinary builds carry none,
// so every chain keeps its historical rules. Only the cutover release adds the
// complete, reviewed record for its network, for example:
//
//	{
//		Network:          "mainnet",
//		ChainID:          "splendor-quantum-1",
//		GenesisHash:      "d865193d3bd88fb4446626940e63b5658275342a0153638079cf9e962332a257",
//		GenesisValidator: "SQ:442e905612311035b942f3362ea9d4efa632c1d2581d36356afd2f281afacf7e",
//		Height:           H,              // from export-checkpoint on the stopped producer
//		BlockHash:        "<block_hash>", // same
//		StateRoot:        "<state_root>", // same
//		VotesHash:        "<votes_hash>", // same
//		Validators:       []string{"<new validator public key hex>"},
//	},
//
// A node started with --authority-network NAME refuses to start unless this
// list holds a complete record for NAME matching its chain.
var compiled = []Spec{}

// Compiled returns a copy of the amendments this build carries.
func Compiled() []Spec {
	out := make([]Spec, len(compiled))
	for i, s := range compiled {
		s.Validators = append([]string(nil), s.Validators...)
		out[i] = s
	}
	return out
}
