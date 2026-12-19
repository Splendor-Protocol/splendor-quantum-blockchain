package consensus

import (
	"testing"
)

func TestActiveRosterExcludesInactiveValidators(t *testing.T) {
	set, keys := testSet(t, 3)
	set[2].IsActive = false
	eng, err := NewBFTEngine(BFTConfig{LocalAddr: set[0].Address, LocalPubKey: set[0].PublicKey, LocalPrivKey: keys[0]})
	if err != nil {
		t.Fatal(err)
	}
	eng.UpdateValidatorSet(set)
	if got := eng.ValidatorCount(); got != 2 {
		t.Fatalf("active count = %d, want 2", got)
	}
	if eng.findValidatorPubKey(set[2].Address) != nil {
		t.Fatal("inactive validator key was used for vote authentication")
	}
	if eng.findValidatorPubKey(set[0].Address) == nil {
		t.Fatal("active validator key was not found")
	}
	leader, ok := eng.LeaderAddress(1, 0)
	if !ok {
		t.Fatal("active roster produced no leader")
	}
	if leader == set[2].Address {
		t.Fatal("inactive validator was selected as leader")
	}
}

func TestEmptyActiveRosterStaysEmpty(t *testing.T) {
	set, keys := testSet(t, 2)
	set[0].IsActive = false
	set[1].IsActive = false
	eng, err := NewBFTEngine(BFTConfig{LocalAddr: set[0].Address, LocalPubKey: set[0].PublicKey, LocalPrivKey: keys[0]})
	if err != nil {
		t.Fatal(err)
	}
	eng.UpdateValidatorSet(set)
	if got := eng.ValidatorCount(); got != 0 {
		t.Fatalf("all-inactive roster count = %d, want 0", got)
	}
	if _, ok := eng.LeaderAddress(1, 0); ok {
		t.Fatal("all-inactive roster selected a leader")
	}
	if eng.findValidatorPubKey(set[0].Address) != nil {
		t.Fatal("inactive key was accepted from an empty active roster")
	}
}

func TestGenesisOnlyRosterRemainsEligible(t *testing.T) {
	set, keys := testSet(t, 1)
	eng, err := NewBFTEngine(BFTConfig{LocalAddr: set[0].Address, LocalPubKey: set[0].PublicKey, LocalPrivKey: keys[0]})
	if err != nil {
		t.Fatal(err)
	}
	eng.UpdateValidatorSet(set)
	if got := eng.ValidatorCount(); got != 1 {
		t.Fatalf("genesis-only count = %d, want 1", got)
	}
	leader, ok := eng.LeaderAddress(4, 0)
	if !ok || leader != set[0].Address {
		t.Fatalf("genesis-only leader = %s ok=%v", leader, ok)
	}
}
