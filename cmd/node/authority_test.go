//go:build !authoritylab

package main

import (
	"encoding/hex"
	"errors"
	"path/filepath"
	"strings"
	"testing"

	"github.com/splendor-protocol/splendor-quantum-blockchain/core/authority"
	"github.com/splendor-protocol/splendor-quantum-blockchain/core/block"
	qcrypto "github.com/splendor-protocol/splendor-quantum-blockchain/core/crypto"
	"github.com/splendor-protocol/splendor-quantum-blockchain/core/forks"
	"github.com/splendor-protocol/splendor-quantum-blockchain/core/state"
)

func authorityTestExecutor(t *testing.T) *block.Executor {
	t.Helper()
	dir := t.TempDir()
	sdb, err := state.NewStateDB(filepath.Join(dir, "state"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = sdb.Close() })
	ex, err := block.NewExecutor(sdb, filepath.Join(dir, "chain"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ex.Close() })
	ex.WithForks(forks.Schedule{forks.MultiValidator: 1})
	return ex
}

func mainnetGenesis(t *testing.T) *[32]byte {
	t.Helper()
	for _, s := range authority.Compiled() {
		if s.Network == "mainnet" {
			raw, err := hex.DecodeString(s.GenesisHash)
			if err != nil {
				t.Fatal(err)
			}
			var g [32]byte
			copy(g[:], raw)
			return &g
		}
	}
	t.Fatal("no mainnet record")
	return nil
}

// A mainnet node on a build that still carries the placeholder values must
// refuse to start, never run without the amendment.
func TestMainnetRefusesToStartOnPlaceholderAmendment(t *testing.T) {
	_, err := installAuthority(authorityTestExecutor(t), "splendor-quantum-1", mainnetGenesis(t), "", nil, "")
	if !errors.Is(err, authority.ErrIncomplete) {
		t.Fatalf("mainnet on placeholder values = %v, want ErrIncomplete", err)
	}
}

func TestAuthorityNetworkAssertion(t *testing.T) {
	other := [32]byte{42}
	if a, err := installAuthority(authorityTestExecutor(t), "splendor-quantum-1", &other, "", nil, ""); err != nil || a != nil {
		t.Fatalf("a chain no record covers = %v, %v; want the historical rules", a, err)
	}
	if _, err := installAuthority(authorityTestExecutor(t), "splendor-quantum-1", &other, "", nil, "mainnet"); err == nil ||
		!strings.Contains(err.Error(), "carries no amendment") {
		t.Fatalf("--authority-network on a chain without a record: %v", err)
	}
	// Neither the genesis nor the genesis validator is known: the assertion
	// cannot be confirmed, so the node does not start.
	if _, err := installAuthority(authorityTestExecutor(t), "", nil, "", nil, "mainnet"); err == nil {
		t.Fatal("--authority-network accepted with no chain identity")
	}
	// A trusted key that is not mainnet's selects nothing.
	pub, _, _ := qcrypto.GenerateKeypair()
	if a, err := installAuthority(authorityTestExecutor(t), "", nil, hex.EncodeToString(pub.Bytes()), nil, ""); err != nil || a != nil {
		t.Fatalf("unrelated trusted key = %v, %v", a, err)
	}
}

// A release binary reads compiled amendments only. The lab variable is a
// reason to refuse, not to ignore.
func TestReleaseBuildRefusesTheLabProfileVariable(t *testing.T) {
	t.Setenv(labAuthorityEnv, filepath.Join(t.TempDir(), "lab.json"))
	other := [32]byte{42}
	if _, err := installAuthority(authorityTestExecutor(t), "", &other, "", nil, ""); err == nil ||
		!strings.Contains(err.Error(), "authoritylab") {
		t.Fatalf("release build with %s set: %v", labAuthorityEnv, err)
	}
}
