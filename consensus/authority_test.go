package consensus

import (
	"path/filepath"
	"testing"
	"time"

	qcrypto "github.com/splendor-protocol/splendor-quantum-blockchain/core/crypto"
	"github.com/splendor-protocol/splendor-quantum-blockchain/core/types"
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

// A journal locked above the checkpoint on a block the replacement set did not
// seal (a data directory copied from the retired validator, or a body whose
// signature does not verify) is refused; the replacement's own signed lock
// passes, with or without its saved body.
func TestVoteJournalAboveTheCheckpointMustBeTheReplacementSets(t *testing.T) {
	const checkpoint = 5
	set, keys := testSet(t, 2)
	replacement := set[1]
	keyAt := func(h uint64, a qcrypto.Address) []byte {
		if a == replacement.Address {
			return replacement.PublicKey
		}
		return nil
	}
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
	if err := lockOn(1, true).CheckAuthority(checkpoint, keyAt); err != nil {
		t.Fatalf("the replacement's own lock: %v", err)
	}
	if err := lockOn(1, false).CheckAuthority(checkpoint, keyAt); err != nil {
		t.Fatalf("a lock whose body is missing: %v", err)
	}
	if err := lockOn(0, true).CheckAuthority(checkpoint, keyAt); err == nil {
		t.Fatal("a lock on the retired key's block was accepted")
	}
}

// The body is staged under its own hash before the lock: a refused
// conflicting vote leaves the lock's body intact, and a crash between the
// lock and the promotion still finds the body.
func TestStagedBodyNeverReplacesTheLockedOne(t *testing.T) {
	j, err := OpenVoteJournal(filepath.Join(t.TempDir(), "vote-journal.json"))
	if err != nil {
		t.Fatal(err)
	}
	block := func(h uint64, tag byte) *types.Block {
		return &types.Block{Header: types.BlockHeader{Height: h}, Hash: [32]byte{tag}}
	}
	vote := func(b *types.Block, promote bool) error {
		if err := j.StageProposal(b); err != nil {
			return err
		}
		if err := j.Record(b.Header.Height, 0, b.Hash); err != nil {
			j.DropStaged(b.Hash)
			return err
		}
		if promote {
			if err := j.SaveProposal(b); err != nil {
				return err
			}
			j.DropStaged(b.Hash)
		}
		return nil
	}
	a := block(7, 1)
	if err := vote(a, true); err != nil {
		t.Fatal(err)
	}
	if err := vote(block(7, 2), true); err == nil {
		t.Fatal("a conflicting lock at the same height and round was recorded")
	}
	if got, ok := j.LoadProposal(); !ok || got.Hash != a.Hash {
		t.Fatal("the refused vote replaced the locked body")
	}
	c := block(8, 3)
	if err := vote(c, false); err != nil { // crash before promotion
		t.Fatal(err)
	}
	if got, ok := j.LoadProposal(); !ok || got.Hash != c.Hash {
		t.Fatal("the staged body of the recorded lock was not found")
	}
}
