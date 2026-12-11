package consensus

import (
	"testing"
	"time"

	"github.com/splendor-protocol/splendor-quantum-blockchain/core/types"
)

func TestJunkVotesDoNotFillVoteCh(t *testing.T) {
	set, keys := testSet(t, 3)
	eng, err := NewBFTEngine(BFTConfig{
		LocalAddr: set[0].Address, LocalPubKey: set[0].PublicKey, LocalPrivKey: keys[0],
		RoundTimeout: time.Hour,
	})
	if err != nil {
		t.Fatal(err)
	}
	eng.UpdateValidatorSet(set)

	for i := 0; i < 500; i++ {
		eng.SubmitVote(&Vote{
			Height: 1, Round: 0, BlockHash: [32]byte{1},
			ValidatorAddr: set[1].Address, Timestamp: int64(i),
			// no signature
		})
	}
	unknown := [32]byte{0xEE}
	var unknownAddr [32]byte
	copy(unknownAddr[:], unknown[:])
	for i := 0; i < 500; i++ {
		eng.SubmitVote(&Vote{
			Height: 1, Round: 0, BlockHash: [32]byte{2},
			ValidatorAddr: unknownAddr, Timestamp: int64(i),
		})
	}
	if n := eng.voteQueueLen(); n != 0 {
		t.Fatalf("junk votes occupied %d voteCh slots", n)
	}

	good := &Vote{
		Height: 1, Round: 0, BlockHash: [32]byte{3},
		ValidatorAddr: set[1].Address, Timestamp: 1,
	}
	if err := good.Sign(keys[1]); err != nil {
		t.Fatal(err)
	}
	eng.SubmitVote(good)
	if n := eng.voteQueueLen(); n != 1 {
		t.Fatalf("authenticated vote queue len = %d, want 1", n)
	}
}

func TestJunkRoundChangeDoesNotFillQueue(t *testing.T) {
	set, keys := testSet(t, 3)
	eng, err := NewBFTEngine(BFTConfig{
		LocalAddr: set[0].Address, LocalPubKey: set[0].PublicKey, LocalPrivKey: keys[0],
	})
	if err != nil {
		t.Fatal(err)
	}
	eng.UpdateValidatorSet(set)
	for i := 0; i < 300; i++ {
		eng.SubmitRoundChange(&RoundChange{
			Height: 1, Round: 1, ValidatorAddr: set[1].Address, Timestamp: int64(i),
		})
	}
	if n := len(eng.rcCh); n != 0 {
		t.Fatalf("junk round-changes occupied %d rcCh slots", n)
	}
}

func TestHardenedEngineEnforcesTheVoteModeAtEachHeight(t *testing.T) {
	set, keys := testSet(t, 3)
	eng, err := NewBFTEngine(BFTConfig{
		LocalAddr: set[0].Address, LocalPubKey: set[0].PublicKey, LocalPrivKey: keys[0],
		ValidatorHardeningV1: func(height uint64) bool { return height >= 2 },
		RoundsV1:             func(height uint64) bool { return height >= 3 },
	})
	if err != nil {
		t.Fatal(err)
	}
	eng.UpdateValidatorSet(set)
	for _, tc := range []struct {
		height uint64
		kind   string
		want   bool
	}{
		{1, types.VoteKindPrevote, true}, // Legacy vote handling.
		{2, types.VoteKindPrevote, false},
		{2, types.VoteKindPrecommit, false},
		{2, "", true},
		{3, "", false},
		{3, types.VoteKindPrevote, true},
		{3, types.VoteKindPrecommit, true},
	} {
		vote := &Vote{Height: tc.height, Kind: tc.kind, BlockHash: [32]byte{1}, ValidatorAddr: set[1].Address}
		if err := vote.Sign(keys[1]); err != nil {
			t.Fatal(err)
		}
		eng.SubmitVote(vote)
		select {
		case <-eng.voteCh:
			if !tc.want {
				t.Fatalf("queued vote kind %q at height %d", tc.kind, tc.height)
			}
		default:
			if tc.want {
				t.Fatalf("dropped vote kind %q at height %d", tc.kind, tc.height)
			}
		}
	}

	block := &types.Block{
		Header: types.BlockHeader{Height: 2, ValidatorAddr: set[1].Address},
		Hash:   [32]byte{2},
	}
	tagged := &Vote{
		Height: 2, ValidatorAddr: set[1].Address, BlockHash: block.Hash, Kind: types.VoteKindPrevote,
	}
	if err := tagged.Sign(keys[1]); err != nil {
		t.Fatal(err)
	}
	untagged := *tagged
	untagged.Kind = ""
	if err := untagged.Sign(keys[1]); err != nil {
		t.Fatal(err)
	}
	if _, err := eng.proposalRound(&pendingProposal{block: block, vote: tagged}); err == nil {
		t.Fatal("single-vote proposal accepted a bundled prevote")
	}
	if _, err := eng.proposalRound(&pendingProposal{block: block, vote: &untagged}); err != nil {
		t.Fatalf("single-vote proposal rejected its bundled untagged vote: %v", err)
	}

	eng.SetHeight(2)
	eng.handleVote(tagged)
	if eng.pendingVoteCount() != 0 {
		t.Fatal("wrong-phase vote was buffered at a single-vote height")
	}
	eng.bufferVote(tagged)
	eng.voteSet = NewVoteSet(2, 0, block.Hash, len(set))
	eng.drainPendingVotes()
	if eng.voteSet.VoteCount() != 0 || eng.pendingVoteCount() != 0 {
		t.Fatal("draining an early wrong-phase vote counted or retained it")
	}

	for _, height := range []uint64{2, 3} {
		rc := &RoundChange{Height: height, Round: 1, ValidatorAddr: set[1].Address}
		if err := rc.Sign(keys[1]); err != nil {
			t.Fatal(err)
		}
		eng.SubmitRoundChange(rc)
		select {
		case <-eng.rcCh:
			if height == 2 {
				t.Fatal("round-change message queued in single-vote mode")
			}
		default:
			if height == 3 {
				t.Fatal("round-change message dropped in two-phase mode")
			}
		}
	}
}

func TestEarlyVotesAreRecheckedAfterMembershipChanges(t *testing.T) {
	set, keys := testSet(t, 3)
	eng, err := NewBFTEngine(BFTConfig{
		LocalAddr: set[0].Address, LocalPubKey: set[0].PublicKey, LocalPrivKey: keys[0],
	})
	if err != nil {
		t.Fatal(err)
	}
	eng.UpdateValidatorSet(set)
	eng.SetHeight(1)
	hash := [32]byte{1}
	for _, member := range []int{1, 2} {
		vote := &Vote{Height: 2, BlockHash: hash, ValidatorAddr: set[member].Address}
		if err := vote.Sign(keys[member]); err != nil {
			t.Fatal(err)
		}
		eng.handleVote(vote)
	}
	if n := eng.pendingVoteCount(); n != 2 {
		t.Fatalf("buffered votes = %d, want 2", n)
	}

	eng.UpdateValidatorSet([]ValidatorInfo{set[0], set[2]})
	eng.SetHeight(2)
	eng.voteSet = NewVoteSet(2, 0, hash, 2)
	eng.drainPendingVotes()
	if n := eng.voteSet.VoteCount(); n != 1 || eng.voteSet.HasQuorum() {
		t.Fatalf("buffered votes counted = %d, want only the current member's vote", n)
	}
	if _, ok := eng.voteSet.votes[set[2].Address]; !ok {
		t.Fatal("the current validator's early vote was dropped")
	}
}
