//go:build !authoritylab

package main

import (
	"encoding/hex"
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

var mainnetGenesis = func() *[32]byte {
	raw, _ := hex.DecodeString("d865193d3bd88fb4446626940e63b5658275342a0153638079cf9e962332a257")
	var g [32]byte
	copy(g[:], raw)
	return &g
}()

// An ordinary build carries no mainnet record: a mainnet node keeps the
// historical rules, unless it is configured for the switch, in which case it
// refuses to start without the complete record.
func TestOrdinaryBuildRunsMainnetUnlessConfiguredForTheSwitch(t *testing.T) {
	if len(authority.Compiled()) > 0 {
		t.Skip("this is a cutover build: it carries a record")
	}
	if a, err := installAuthority(authorityTestExecutor(t), "splendor-quantum-1", mainnetGenesis, "", nil, ""); err != nil || a != nil {
		t.Fatalf("ordinary start on mainnet = %v, %v; want the historical rules", a, err)
	}
	if _, err := installAuthority(authorityTestExecutor(t), "splendor-quantum-1", mainnetGenesis, "", nil, "mainnet"); err == nil ||
		!strings.Contains(err.Error(), "carries no amendment") {
		t.Fatalf("--authority-network mainnet without the record: %v", err)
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
	t.Setenv(labAuthorityEnv, "") // set, even empty, is refused
	other := [32]byte{42}
	if _, err := installAuthority(authorityTestExecutor(t), "", &other, "", nil, ""); err == nil ||
		!strings.Contains(err.Error(), "authoritylab") {
		t.Fatalf("release build with %s set: %v", labAuthorityEnv, err)
	}
}
