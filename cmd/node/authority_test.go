//go:build !authoritylab

package main

import (
	"encoding/hex"
	"path/filepath"
	"slices"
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

// A build without a record keeps the historical rules on every chain, unless it
// is configured for the switch: then it refuses to start. A cutover build does
// the same on every chain but its own.
func TestNodeWithoutAMatchingRecord(t *testing.T) {
	var mainnet [32]byte
	_, _ = hex.Decode(mainnet[:], []byte("d865193d3bd88fb4446626940e63b5658275342a0153638079cf9e962332a257"))
	other := [32]byte{42}
	pub, _, _ := qcrypto.GenerateKeypair()
	for name, tc := range map[string]struct {
		genesis      *[32]byte
		key, network string
	}{
		"mainnet":                     {genesis: &mainnet},
		"another chain":               {genesis: &other},
		"unrelated trusted key":       {key: hex.EncodeToString(pub.Bytes())},
		"mainnet, asserted":           {genesis: &mainnet, network: "mainnet"},
		"another chain, asserted":     {genesis: &other, network: "mainnet"},
		"no chain identity, asserted": {network: "mainnet"},
	} {
		if tc.genesis == &mainnet && slices.ContainsFunc(authority.Compiled(), func(s authority.Spec) bool { return s.Network == "mainnet" }) {
			continue
		}
		a, err := installAuthority(authorityTestExecutor(t), "splendor-quantum-1", tc.genesis, tc.key, nil, tc.network)
		if a != nil || (err != nil) != (tc.network != "") || err != nil && !strings.Contains(err.Error(), "carries no amendment") {
			t.Errorf("%s: %v, %v", name, a, err)
		}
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
