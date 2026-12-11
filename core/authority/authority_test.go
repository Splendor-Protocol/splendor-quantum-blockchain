package authority

import (
	"encoding/hex"
	"errors"
	"strings"
	"testing"

	qcrypto "github.com/splendor-protocol/splendor-quantum-blockchain/core/crypto"
)

type labKeys struct {
	genesis     *qcrypto.PublicKey
	replacement *qcrypto.PublicKey
	other       *qcrypto.PublicKey
}

func newLabKeys(t *testing.T) labKeys {
	t.Helper()
	var k labKeys
	for _, p := range []**qcrypto.PublicKey{&k.genesis, &k.replacement, &k.other} {
		pub, _, err := qcrypto.GenerateKeypair()
		if err != nil {
			t.Fatal(err)
		}
		*p = pub
	}
	return k
}

func labSpec(k labKeys) Spec {
	return Spec{
		Network:          "lab",
		ChainID:          "splendor-quantum-lab-1",
		GenesisHash:      strings.Repeat("11", 32),
		GenesisValidator: qcrypto.DeriveAddress(k.genesis).String(),
		Height:           40,
		BlockHash:        strings.Repeat("22", 32),
		StateRoot:        strings.Repeat("33", 32),
		VotesHash:        strings.Repeat("44", 32),
		Validators:       []string{hex.EncodeToString(k.replacement.Bytes())},
	}
}

// The boundary every caller relies on: H itself is still historical.
func TestGovernsStartsAboveTheCheckpoint(t *testing.T) {
	a, err := Parse(labSpec(newLabKeys(t)))
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		height uint64
		want   bool
	}{{0, false}, {a.Height - 1, false}, {a.Height, false}, {a.Height + 1, true}, {a.Height + 1000, true}} {
		if got := a.Governs(tc.height); got != tc.want {
			t.Fatalf("Governs(%d) = %v, want %v", tc.height, got, tc.want)
		}
	}
	var none *Amendment
	if none.Governs(a.Height + 1) {
		t.Fatal("a nil amendment governs nothing")
	}
}

func TestParseRefusesMissingAndInconsistentValues(t *testing.T) {
	k := newLabKeys(t)
	genesisPK := hex.EncodeToString(k.genesis.Bytes())
	otherPK := hex.EncodeToString(k.other.Bytes())
	cases := []struct {
		name       string
		mutate     func(*Spec)
		incomplete bool
		want       string
	}{
		{"no chain id", func(s *Spec) { s.ChainID = "" }, true, "chain_id"},
		{"no genesis hash", func(s *Spec) { s.GenesisHash = "" }, true, "genesis_hash"},
		{"no height", func(s *Spec) { s.Height = 0 }, true, "height"},
		{"placeholder block hash", func(s *Spec) { s.BlockHash = "REPLACE_WITH_BLOCK_HASH_AT_H" }, true, "block_hash"},
		{"no state root", func(s *Spec) { s.StateRoot = "" }, true, "state_root"},
		{"placeholder validator", func(s *Spec) { s.Validators = []string{"REPLACE_WITH_NEW_VALIDATOR_PUBKEY_HEX"} }, true, "validators[0]"},
		{"validator not a key", func(s *Spec) { s.Validators = []string{"abcd"} }, false, "not an ML-DSA-65 public key"},
		{"retired key in the set", func(s *Spec) { s.Validators = append(s.Validators, genesisPK) }, false, "genesis validator"},
		{"duplicate member", func(s *Spec) { s.Validators = []string{otherPK, otherPK} }, false, "repeats"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			s := labSpec(k)
			tc.mutate(&s)
			_, err := Parse(s)
			if err == nil {
				t.Fatal("accepted")
			}
			if errors.Is(err, ErrIncomplete) != tc.incomplete {
				t.Fatalf("ErrIncomplete = %v, want %v: %v", errors.Is(err, ErrIncomplete), tc.incomplete, err)
			}
			if !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("error %q does not mention %q", err, tc.want)
			}
		})
	}
}

func TestResolveSelectsByGenesisThenByKey(t *testing.T) {
	k := newLabKeys(t)
	spec := labSpec(k)
	specs := []Spec{spec}
	genesis, _ := parseHash32("genesis_hash", spec.GenesisHash)
	other := [32]byte{9}

	a, err := Resolve(Identity{ChainID: spec.ChainID, GenesisHash: &genesis}, specs)
	if err != nil || a == nil || a.Network != "lab" {
		t.Fatalf("by genesis: %v, %v", a, err)
	}
	a, err = Resolve(Identity{GenesisValidatorKey: k.genesis.Bytes()}, specs)
	if err != nil || a == nil {
		t.Fatalf("by genesis validator key with no genesis known: %v, %v", a, err)
	}
	if a, err = Resolve(Identity{GenesisHash: &other}, specs); err != nil || a != nil {
		t.Fatalf("another chain matched: %v, %v", a, err)
	}
	// Same key, another genesis: allowed only when the operator pinned that
	// other genesis on purpose; a database alone must not opt out.
	if a, err = Resolve(Identity{GenesisHash: &other, GenesisHashPinned: true, GenesisValidatorKey: k.genesis.Bytes()}, specs); err != nil || a != nil {
		t.Fatalf("pinned separate chain: %v, %v", a, err)
	}
	if _, err = Resolve(Identity{GenesisHash: &other, CandidateKeys: [][]byte{k.genesis.Bytes()}}, specs); err == nil {
		t.Fatal("a database with another genesis escaped the record of its retired key")
	}
	if a, err = Resolve(Identity{GenesisValidatorKey: k.other.Bytes()}, specs); err != nil || a != nil {
		t.Fatalf("another key matched: %v, %v", a, err)
	}
	if _, err = Resolve(Identity{GenesisHash: &genesis, GenesisValidatorKey: k.other.Bytes()}, specs); err == nil ||
		!strings.Contains(err.Error(), "trusted key derives to") {
		t.Fatalf("a trusted key contradicting the record was accepted: %v", err)
	}
	if _, err = Resolve(Identity{ChainID: "splendor-quantum-other", GenesisHash: &genesis}, specs); err == nil ||
		!strings.Contains(err.Error(), "is for chain") {
		t.Fatalf("chain id mismatch accepted: %v", err)
	}
	dup := spec
	dup.Network = "lab-copy"
	if _, err = Resolve(Identity{GenesisHash: &genesis}, []Spec{spec, dup}); err == nil || !strings.Contains(err.Error(), "both match") {
		t.Fatalf("double match accepted: %v", err)
	}
	// No genesis and no key known: a stored block equal to the pinned
	// checkpoint selects the record (a snapshot joiner restarted bare).
	pinned, _ := parseHash32("block_hash", spec.BlockHash)
	stored := func(want [32]byte) func(uint64) ([32]byte, bool) {
		return func(h uint64) ([32]byte, bool) { return want, h == spec.Height }
	}
	if a, err = Resolve(Identity{StoredBlock: stored(pinned)}, specs); err != nil || a == nil {
		t.Fatalf("by stored checkpoint: %v, %v", a, err)
	}
	if a, err = Resolve(Identity{StoredBlock: stored(other)}, specs); err != nil || a != nil {
		t.Fatalf("another stored block matched: %v, %v", a, err)
	}
	if _, err = Resolve(Identity{StoredBlock: stored(pinned), GenesisValidatorKey: k.other.Bytes()}, specs); err == nil {
		t.Fatal("a trusted key contradicting the record passed through the stored checkpoint")
	}
	broken := spec
	broken.StateRoot = ""
	if _, err = Resolve(Identity{GenesisHash: &genesis}, []Spec{broken}); !errors.Is(err, ErrIncomplete) {
		t.Fatalf("incomplete matching record must refuse start: %v", err)
	}
	unreadable := spec
	unreadable.GenesisHash = "REPLACE"
	if _, err = Resolve(Identity{GenesisHash: &other}, []Spec{unreadable}); err == nil ||
		!strings.Contains(err.Error(), "unreadable chain identity") {
		t.Fatalf("record without a readable identity accepted: %v", err)
	}
}

// Every compiled record must be complete: a release never ships one that
// would stop the nodes it matches.
func TestCompiledRecordsAreComplete(t *testing.T) {
	for _, s := range Compiled() {
		if _, err := Parse(s); err != nil {
			t.Errorf("compiled record %q: %v", s.Network, err)
		}
	}
}
