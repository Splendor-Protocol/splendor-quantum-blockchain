package consensus

import (
	"testing"
	"time"

	qcrypto "github.com/splendor-protocol/splendor-quantum-blockchain/core/crypto"
)

// An engine whose set is still the retired genesis key (it has not refreshed
// for the height after the checkpoint yet) must already refuse that key's
// votes and round-changes there, and admit the replacement key's. At the
// checkpoint and below, the engine's own set still decides.
func TestEngineAppliesTheAuthorityAmendmentPerHeight(t *testing.T) {
	const checkpoint = 20
	set, keys := testSet(t, 2)
	retired, replacement := set[0], set[1]
	eng, err := NewBFTEngine(BFTConfig{
		LocalAddr: retired.Address, LocalPubKey: retired.PublicKey, LocalPrivKey: keys[0],
		RoundTimeout: time.Hour,
		AuthorityKey: func(height uint64, addr qcrypto.Address) ([]byte, bool) {
			if height <= checkpoint {
				return nil, false
			}
			if addr == replacement.Address {
				return replacement.PublicKey, true
			}
			return nil, true
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	eng.UpdateValidatorSet([]ValidatorInfo{retired}) // stale: the historical set

	vote := func(height uint64, idx int) *Vote {
		v := &Vote{Height: height, BlockHash: [32]byte{byte(height)}, ValidatorAddr: set[idx].Address, Timestamp: 1}
		if err := v.Sign(keys[idx]); err != nil {
			t.Fatal(err)
		}
		return v
	}
	if err := eng.admitVote(vote(checkpoint, 0)); err != nil {
		t.Fatalf("retired key's vote at the checkpoint (historical): %v", err)
	}
	if err := eng.admitVote(vote(checkpoint, 1)); err == nil {
		t.Fatal("replacement key voted at the checkpoint")
	}
	if err := eng.admitVote(vote(checkpoint+1, 0)); err == nil {
		t.Fatal("retired key's vote above the checkpoint was admitted")
	}
	if err := eng.admitVote(vote(checkpoint+1, 1)); err != nil {
		t.Fatalf("replacement key's vote above the checkpoint: %v", err)
	}

	rc := func(height uint64, idx int) *RoundChange {
		r := &RoundChange{Height: height, Round: 1, LockedRound: -1, ValidatorAddr: set[idx].Address, Timestamp: 1}
		if err := r.Sign(keys[idx]); err != nil {
			t.Fatal(err)
		}
		return r
	}
	eng.SubmitRoundChange(rc(checkpoint+1, 0))
	if n := len(eng.rcCh); n != 0 {
		t.Fatalf("retired key's round-change above the checkpoint queued (%d)", n)
	}
	eng.SubmitRoundChange(rc(checkpoint+1, 1))
	if n := len(eng.rcCh); n != 1 {
		t.Fatalf("replacement key's round-change above the checkpoint: queue %d, want 1", n)
	}
	if k := eng.keyAt(checkpoint+1, retired.Address); k != nil {
		t.Fatal("keyAt resolved the retired key above the checkpoint")
	}
}
