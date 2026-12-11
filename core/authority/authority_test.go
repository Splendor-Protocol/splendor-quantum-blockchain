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

func TestParseAcceptsACompleteRecord(t *testing.T) {
	k := newLabKeys(t)
	a, err := Parse(labSpec(k))
	if err != nil {
		t.Fatal(err)
	}
	if a.Size() != 1 || a.Quorum() != 1 {
		t.Fatalf("size %d quorum %d, want 1 and 1", a.Size(), a.Quorum())
	}
	repl := qcrypto.DeriveAddress(k.replacement)
	if got := a.Key(repl); string(got) != string(k.replacement.Bytes()) {
		t.Fatal("replacement key not resolved")
	}
	if a.Key(qcrypto.DeriveAddress(k.genesis)) != nil {
		t.Fatal("the retired key resolved as a member")
	}
	if !a.Retired(qcrypto.DeriveAddress(k.genesis)) || a.Retired(repl) {
		t.Fatal("Retired names the wrong address")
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
		{"no network", func(s *Spec) { s.Network = "" }, true, "network"},
		{"no chain id", func(s *Spec) { s.ChainID = "" }, true, "chain_id"},
		{"no genesis hash", func(s *Spec) { s.GenesisHash = "" }, true, "genesis_hash"},
		{"zero genesis hash", func(s *Spec) { s.GenesisHash = strings.Repeat("00", 32) }, true, "genesis_hash"},
		{"short genesis hash", func(s *Spec) { s.GenesisHash = "1111" }, false, "genesis_hash is 2 bytes"},
		{"no genesis validator", func(s *Spec) { s.GenesisValidator = "" }, true, "genesis_validator"},
		{"no height", func(s *Spec) { s.Height = 0 }, true, "height"},
		{"placeholder block hash", func(s *Spec) { s.BlockHash = "REPLACE_WITH_BLOCK_HASH_AT_H" }, true, "block_hash"},
		{"no state root", func(s *Spec) { s.StateRoot = "" }, true, "state_root"},
		{"block hash is genesis", func(s *Spec) { s.BlockHash = s.GenesisHash }, false, "equals the genesis hash"},
		{"no validators", func(s *Spec) { s.Validators = nil }, true, "validators"},
		{"placeholder validator", func(s *Spec) { s.Validators = []string{"REPLACE_WITH_NEW_VALIDATOR_PUBKEY_HEX"} }, true, "validators[0]"},
		{"validator not hex", func(s *Spec) { s.Validators = []string{"zz"} }, false, "not hex"},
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

// The compiled mainnet record carries placeholders. A mainnet node on such a
// build must refuse to start, never run without the amendment; every other
// chain is untouched by it.
func TestCompiledMainnetRecordRefusesUntilFilledIn(t *testing.T) {
	specs := Compiled()
	var mainnet *Spec
	for i := range specs {
		if specs[i].Network == "mainnet" {
			mainnet = &specs[i]
		}
	}
	if mainnet == nil {
		t.Fatal("no mainnet record compiled in")
	}
	genesis, err := parseHash32("genesis_hash", mainnet.GenesisHash)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := Resolve(Identity{ChainID: "splendor-quantum-1", GenesisHash: &genesis}, specs); !errors.Is(err, ErrIncomplete) {
		t.Fatalf("mainnet with placeholder values: %v, want ErrIncomplete", err)
	}
	other := [32]byte{1}
	if a, err := Resolve(Identity{ChainID: "splendor-quantum-1", GenesisHash: &other}, specs); err != nil || a != nil {
		t.Fatalf("a chain with the mainnet chain id but another genesis: %v, %v", a, err)
	}
	// Compiled returns a copy.
	specs[0].Validators[0] = "changed"
	if Compiled()[0].Validators[0] == "changed" {
		t.Fatal("Compiled exposes the registry")
	}
}

func TestMembersAndKeysAreCopies(t *testing.T) {
	a, err := Parse(labSpec(newLabKeys(t)))
	if err != nil {
		t.Fatal(err)
	}
	m := a.Members()
	m[0].PublicKey[0] ^= 0xff
	for addr, key := range a.Keys() {
		key[0] ^= 0xff
		if a.Key(addr)[0] == key[0] {
			t.Fatal("Keys exposes the amendment's key")
		}
	}
	if a.Members()[0].PublicKey[0] == m[0].PublicKey[0] {
		t.Fatal("Members exposes the amendment's key")
	}
	b, _ := Parse(labSpec(newLabKeys(t)))
	if a.Equal(b) || !a.Equal(a) {
		t.Fatal("Equal is wrong")
	}
	if strings.Contains(a.String(), hex.EncodeToString(a.Members()[0].PublicKey)[:32]) {
		t.Fatal("String prints key material")
	}
}
