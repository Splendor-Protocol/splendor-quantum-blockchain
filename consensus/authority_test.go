package consensus

import (
	"path/filepath"
	"testing"
	"time"

	qcrypto "github.com/splendor-protocol/splendor-quantum-blockchain/core/crypto"
	"github.com/splendor-protocol/splendor-quantum-blockchain/core/types"
)

// onlyAbove is the rule of a one-member replacement set above checkpoint.
func onlyAbove(checkpoint uint64, member ValidatorInfo) func(uint64, qcrypto.Address) ([]byte, bool) {
	return func(height uint64, addr qcrypto.Address) ([]byte, bool) {
		if height > checkpoint && addr == member.Address {
			return member.PublicKey, true
		}
		return nil, height > checkpoint
	}
}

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
		AuthorityKey: onlyAbove(checkpoint, replacement),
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

// A round-change counts only from an active member of the engine's set, and
// above the checkpoint only under a key the amendment allows.
func TestRoundChangeNeedsAnActiveMemberAndTheHeightsKey(t *testing.T) {
	const checkpoint = 20
	set, keys := testSet(t, 4)
	set[2].IsActive = false
	for _, tc := range []struct {
		height uint64
		member int
		counts bool
	}{
		{checkpoint, 1, true},
		{checkpoint, 2, false},     // not active
		{checkpoint + 1, 1, false}, // retired
		{checkpoint + 1, 3, true},
	} {
		eng := twoPhaseFor(t, set, keys, 0, BFTConfig{AuthorityKey: onlyAbove(checkpoint, set[3])})
		eng.SetHeight(tc.height)
		rc := &RoundChange{Height: tc.height, Round: 1, LockedRound: -1, ValidatorAddr: set[tc.member].Address}
		if err := rc.Sign(keys[tc.member]); err != nil {
			t.Fatal(err)
		}
		eng.handleRoundChange(rc)
		if got := eng.rcByRound[1][set[tc.member].Address] != nil; got != tc.counts {
			t.Errorf("height %d, member %d: counted %t, want %t", tc.height, tc.member, got, tc.counts)
		}
	}
}

// A journal locked above the checkpoint on a block the replacement set did not
// seal (a data directory copied from the retired validator, or a body whose
// signature does not verify) is refused; the replacement's own signed lock
// passes, with or without its saved body.
func TestVoteJournalAboveTheCheckpointMustBeTheReplacementSets(t *testing.T) {
	const checkpoint = 5
	set, keys := testSet(t, 2)
	lockOn := func(signer int, withBody bool) *VoteJournal {
		j, err := OpenVoteJournal(filepath.Join(t.TempDir(), "vote-journal.json"))
		if err != nil {
			t.Fatal(err)
		}
		merkle, _ := types.ComputeTxMerkleRoot(nil)
		b := &types.Block{Header: types.BlockHeader{Height: checkpoint + 1, ValidatorAddr: set[signer].Address,
			TxMerkleRoot: merkle, AlgID: qcrypto.AlgMLDSA65}}
		if b.Hash, err = b.ComputeHash(); err != nil {
			t.Fatal(err)
		}
		if err := b.SignBlock(keys[signer]); err != nil {
			t.Fatal(err)
		}
		if err := j.Record(b.Header.Height, 0, b.Hash); err != nil {
			t.Fatal(err)
		}
		if withBody {
			if err := j.SaveProposal(b); err != nil {
				t.Fatal(err)
			}
		}
		return j
	}
	if err := lockOn(1, true).CheckAuthority(onlyAbove(checkpoint, set[1])); err != nil {
		t.Fatalf("the replacement's own lock: %v", err)
	}
	if err := lockOn(1, false).CheckAuthority(onlyAbove(checkpoint, set[1])); err != nil {
		t.Fatalf("a lock whose body is missing: %v", err)
	}
	if err := lockOn(0, true).CheckAuthority(onlyAbove(checkpoint, set[1])); err == nil {
		t.Fatal("a lock on the retired key's block was accepted")
	}
}
