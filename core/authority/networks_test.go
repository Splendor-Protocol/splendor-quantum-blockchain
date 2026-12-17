package authority

import (
	"encoding/hex"
	"testing"
)

// Every network that has switched resolves to its own record, and a chain
// without one keeps its historical rules.
func TestCompiledRecordsBelongToTheirOwnChain(t *testing.T) {
	const other = "1111111111111111111111111111111111111111111111111111111111111111"
	want := map[string]struct {
		height     uint64
		validators int
	}{"devnet": {6139085, 4}, "testnet": {7768427, 1}, "mainnet": {5908121, 1}}
	resolve := func(genesis string) *Amendment {
		t.Helper()
		var id Identity
		id.GenesisHash = new([32]byte)
		if _, err := hex.Decode(id.GenesisHash[:], []byte(genesis)); err != nil {
			t.Fatal(err)
		}
		a, err := Resolve(id, Compiled())
		if err != nil {
			t.Fatalf("genesis %s: %v", genesis[:8], err)
		}
		return a
	}
	if len(Compiled()) != len(want) {
		t.Fatalf("%d records, want %d", len(Compiled()), len(want))
	}
	for _, s := range Compiled() {
		w, ok := want[s.Network]
		if !ok || s.Height != w.height || len(s.Validators) != w.validators {
			t.Errorf("%s: height %d with %d validators", s.Network, s.Height, len(s.Validators))
		}
		if a := resolve(s.GenesisHash); a == nil || a.Network != s.Network {
			t.Errorf("%s resolves to %+v", s.Network, a)
		}
	}
	if a := resolve(other); a != nil {
		t.Errorf("a chain without a record resolves to %s", a.Network)
	}
}
