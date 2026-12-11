package consensus

import (
	"context"
	"path/filepath"
	"testing"
	"time"

	"github.com/splendor-protocol/splendor-quantum-blockchain/core/types"
)

// The previous process voted at (h, 0) and died before h committed. The
// journal refuses any other block at (h, 0), and a fresh proposal always has
// a fresh hash, so the restarted engine must resume at round 1 — not sit at
// round 0 proposing blocks it can never vote for.
func TestRestartResumesAtTheRoundAfterTheJournaledVote(t *testing.T) {
	set, keys := testSet(t, 1)
	path := filepath.Join(t.TempDir(), "vote-journal.json")
	j1, err := OpenVoteJournal(path)
	if err != nil {
		t.Fatal(err)
	}
	first := engineFor(t, set, keys, 0, BFTConfig{VoteJournal: j1})
	blockA := proposalAt(t, set, keys, 5, 0, 1).Block
	if _, err := first.castVote(blockA, 0); err != nil {
		t.Fatalf("first vote: %v", err)
	}

	j2, err := OpenVoteJournal(path)
	if err != nil {
		t.Fatal(err)
	}
	second := engineFor(t, set, keys, 0, BFTConfig{VoteJournal: j2})
	second.SetHeight(5)
	if r := second.Round(); r != 1 {
		t.Fatalf("restarted engine at height 5 is on round %d, want 1 (round 0 is spent in the journal)", r)
	}
	if _, err := second.castVote(proposalAt(t, set, keys, 5, 1, 2).Block, second.Round()); err == nil {
		t.Fatal("restarted engine signed a different block at the resumed round")
	}
	if _, err := second.castVote(blockA, second.Round()); err != nil {
		t.Fatalf("re-signing A at the resumed round: %v", err)
	}
	// A later height starts at round 0 as before.
	second.SetHeight(6)
	if r := second.Round(); r != 0 {
		t.Fatalf("height 6 started at round %d, want 0", r)
	}
}

// End to end through the engine loop: a sole validator that restarts with a
// journaled vote at the height it resumes must still seal that height.
func TestSoleValidatorSealsAfterRestartMidHeight(t *testing.T) {
	set, keys := testSet(t, 1)
	path := filepath.Join(t.TempDir(), "vote-journal.json")
	j1, err := OpenVoteJournal(path)
	if err != nil {
		t.Fatal(err)
	}
	blockA := proposalAt(t, set, keys, 1, 0, 1).Block
	if err := j1.Record(1, 0, blockA.Hash); err != nil {
		t.Fatal(err)
	}

	j2, err := OpenVoteJournal(path)
	if err != nil {
		t.Fatal(err)
	}
	committed := make(chan *types.Block, 1)
	eng := engineFor(t, set, keys, 0, BFTConfig{
		VoteJournal: j2,
		OnCommit: func(b *types.Block) error {
			committed <- b
			return nil
		},
	})
	eng.SetHeight(1)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go func() { _ = eng.Run(ctx) }()

	eng.ProposeBlock(blockA)
	select {
	case got := <-committed:
		if got.Hash != blockA.Hash {
			t.Fatalf("committed %x, want %x", got.Hash[:4], blockA.Hash[:4])
		}
	case <-time.After(3 * time.Second):
		t.Fatal("the restarted sole validator never sealed the height it resumed at")
	}
}

func TestTwoPhaseRestartSkipsAnAlreadyPrevotedRound(t *testing.T) {
	set, keys := testSet(t, 1)
	path := filepath.Join(t.TempDir(), "vote-journal.json")
	j, err := OpenVoteJournal(path)
	if err != nil {
		t.Fatal(err)
	}
	old := proposalAt(t, set, keys, 5, 0, 1).Block
	if err := j.RecordPrevote(5, 0, old.Hash); err != nil {
		t.Fatal(err)
	}
	j, err = OpenVoteJournal(path)
	if err != nil {
		t.Fatal(err)
	}
	eng := twoPhaseFor(t, set, keys, 0, BFTConfig{VoteJournal: j})
	eng.SetHeight(5)
	if eng.Round() != 1 || eng.VoteLockedAt(5) {
		t.Fatalf("restarted view = %d, locked = %t; want round 1 without a certified lock", eng.Round(), eng.VoteLockedAt(5))
	}
	next := proposalAt(t, set, keys, 5, 1, 2).Block
	eng.handleProposal(&pendingProposal{block: next, local: true})
	select {
	case got := <-eng.CommitCh():
		if got.Hash != next.Hash || len(got.Votes) != 1 || got.Votes[0].Round != 1 {
			t.Fatalf("restarted validator committed the wrong block or round: %+v", got)
		}
	default:
		t.Fatal("single validator did not finalize after leaving its spent prevote round")
	}
}

func TestTwoPhaseRestartAnnouncesItsRoundChange(t *testing.T) {
	set, keys := testSet(t, 3)
	rcs := make(chan *RoundChange, 1)
	eng := twoPhaseFor(t, set, keys, 2, BFTConfig{
		RoundTimeout: time.Hour,
		BroadcastRoundChange: func(rc *RoundChange) {
			rcs <- rc
		},
	})
	if err := eng.journal.RecordPrevote(4, 0, [32]byte{1}); err != nil {
		t.Fatal(err)
	}
	eng.SetHeight(4)
	rt := newRoundTimer()
	t.Cleanup(rt.disarm)
	eng.syncRoundTimer(rt, false)
	if !rt.armed || rt.round != 1 {
		t.Fatal("the restored leader must have a timeout while waiting for its round-change quorum")
	}
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	go func() { _ = eng.Run(ctx) }()
	select {
	case rc := <-rcs:
		if rc.Height != 4 || rc.Round != 1 || rc.ValidatorAddr != set[2].Address ||
			rc.LockedRound != -1 || rc.Verify(set[2].PublicKey) != nil {
			t.Fatalf("unexpected restart round change: %+v", rc)
		}
	case <-time.After(time.Second):
		t.Fatal("validator did not announce its restored round at startup")
	}
}

// Defence in depth: if the engine somehow proposes at a round the journal has
// already spent, the refusal must advance the round and trigger the view
// change, not leave the engine re-proposing at the same round for ever.
func TestRefusedOwnVoteAdvancesTheRound(t *testing.T) {
	set, keys := testSet(t, 1)
	j, err := OpenVoteJournal(filepath.Join(t.TempDir(), "vote-journal.json"))
	if err != nil {
		t.Fatal(err)
	}
	viewChanged := make(chan [2]uint64, 1)
	eng := engineFor(t, set, keys, 0, BFTConfig{
		VoteJournal:  j,
		OnViewChange: func(h uint64, r uint32) { viewChanged <- [2]uint64{h, uint64(r)} },
	})
	eng.SetHeight(5) // journal empty here, so round 0
	// Now the journal learns of a vote at (5, 0) behind the engine's back.
	if err := j.Record(5, 0, proposalAt(t, set, keys, 5, 0, 1).Block.Hash); err != nil {
		t.Fatal(err)
	}
	blockB := proposalAt(t, set, keys, 5, 0, 2).Block
	eng.handleProposal(&pendingProposal{block: blockB, local: true})
	if r := eng.Round(); r != 1 {
		t.Fatalf("after a refused own vote the engine is on round %d, want 1", r)
	}
	select {
	case hr := <-viewChanged:
		if hr != [2]uint64{5, 1} {
			t.Fatalf("view change for %v, want height 5 round 1", hr)
		}
	case <-time.After(time.Second):
		t.Fatal("no view change after the refused own vote")
	}
}

// A journal AHEAD of the engine (data dir restored from an older snapshot
// while the journal survived) must not turn into a round-bumping loop: the
// refusal is logged and the round is left to the timer, as before.
func TestJournalAheadOfEngineDoesNotSpinTheRound(t *testing.T) {
	set, keys := testSet(t, 1)
	j, err := OpenVoteJournal(filepath.Join(t.TempDir(), "vote-journal.json"))
	if err != nil {
		t.Fatal(err)
	}
	if err := j.Record(9, 0, proposalAt(t, set, keys, 9, 0, 1).Block.Hash); err != nil {
		t.Fatal(err)
	}
	viewChanged := make(chan struct{}, 4)
	eng := engineFor(t, set, keys, 0, BFTConfig{
		VoteJournal:  j,
		OnViewChange: func(uint64, uint32) { viewChanged <- struct{}{} },
	})
	eng.SetHeight(5)
	eng.handleProposal(&pendingProposal{block: proposalAt(t, set, keys, 5, 0, 2).Block, local: true})
	if r := eng.Round(); r != 0 {
		t.Fatalf("journal ahead of the engine bumped the round to %d", r)
	}
	select {
	case <-viewChanged:
		t.Fatal("journal ahead of the engine triggered a view change")
	case <-time.After(200 * time.Millisecond):
	}
}

// A tick that re-proposes at a round THIS process already voted in (peers
// still voting on the first block) is refused as before and must not abandon
// the round: only a vote a previous process cast is the restart shape.
func TestOwnInProcessDuplicateProposalKeepsTheRound(t *testing.T) {
	set, keys := testSet(t, 2)
	j, err := OpenVoteJournal(filepath.Join(t.TempDir(), "vote-journal.json"))
	if err != nil {
		t.Fatal(err)
	}
	viewChanged := make(chan struct{}, 4)
	eng := engineFor(t, set, keys, 0, BFTConfig{
		VoteJournal:  j,
		OnViewChange: func(uint64, uint32) { viewChanged <- struct{}{} },
	})
	eng.SetHeight(4) // (4+0) % 2 == 0: this node leads round 0
	first := proposalAt(t, set, keys, 4, 0, 1).Block
	eng.handleProposal(&pendingProposal{block: first, local: true})
	if n := eng.voteSet.VoteCount(); n != 1 {
		t.Fatalf("first proposal: %d own vote(s), want 1", n)
	}
	second := proposalAt(t, set, keys, 4, 0, 2).Block
	eng.handleProposal(&pendingProposal{block: second, local: true})
	if r := eng.Round(); r != 0 {
		t.Fatalf("an in-process duplicate proposal bumped the round to %d", r)
	}
	select {
	case <-viewChanged:
		t.Fatal("an in-process duplicate proposal triggered a view change")
	case <-time.After(200 * time.Millisecond):
	}
}
