package consensus

import (
	"context"
	"sync/atomic"
	"testing"
	"time"

	"github.com/splendor-protocol/splendor-quantum-blockchain/core/types"
)

// threeOfFour runs members 0, 1 and 3 of a four-member set, quorum 3, at
// height 1, whose rounds 0, 1 and 2 belong to members 1, 2 and 3: member 2 is
// offline. Every node proposes when a round it leads begins, except holding.
// start runs each node, and the test fails unless all three commit.
func threeOfFour(t *testing.T, holding int, start func(run func(me int))) {
	t.Helper()
	set, keys := testSet(t, 4)
	engines := make(map[int]*BFTEngine)
	committed := make(chan int, 16)
	running := make([]atomic.Bool, 4)
	others := func(me int, deliver func(*BFTEngine)) {
		for i, e := range engines {
			if i != me && running[i].Load() {
				deliver(e)
			}
		}
	}
	propose := func(me int, h uint64, r uint32) {
		if e := engines[me]; me != holding && e.IsLeader(h, r) {
			e.ProposeBlock(proposalAt(t, set, keys, h, r, 1).Block)
		}
	}
	for _, me := range []int{0, 1, 3} {
		engines[me] = twoPhaseFor(t, set, keys, me, BFTConfig{
			RoundTimeout: 500 * time.Millisecond,
			OnCommit:     func(*types.Block) error { committed <- me; return nil },
			Broadcast: func(v *Vote) {
				others(me, func(e *BFTEngine) { cp := *v; e.SubmitVote(&cp) })
			},
			BroadcastProposal: func(m *ProposalMsg) {
				others(me, func(e *BFTEngine) { e.SubmitProposal(m) })
			},
			BroadcastRoundChange: func(rc *RoundChange) {
				others(me, func(e *BFTEngine) { cp := *rc; e.SubmitRoundChange(&cp) })
			},
			OnViewChange: func(h uint64, r uint32) { propose(me, h, r) },
		})
		engines[me].SetHeight(1)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	start(func(me int) {
		running[me].Store(true)
		go func() { _ = engines[me].Run(ctx) }()
		propose(me, 1, 0)
	})
	for range engines {
		select {
		case <-committed:
		case <-time.After(20 * time.Second):
			t.Fatalf("height 1 never committed with three of four online: rounds %d, %d and %d",
				engines[0].Round(), engines[1].Round(), engines[3].Round())
		}
	}
}

// A leader that holds its proposal (--vote-only, not synced, or missing the
// body it is locked to) leaves its round like everyone else. With two-phase
// rounds its round-change is part of the quorum: while it kept the round to
// itself, three of four online could never reach the next leader.
func TestLeaderThatHoldsItsProposalLeavesTheRound(t *testing.T) {
	threeOfFour(t, 1, func(run func(int)) { run(0); run(1); run(3) })
}

// Validators do not start in the same second. One that waits alone for several
// round timeouts must still be at a round the others can reach. All rounds last
// the same here, so a lead never shrinks by itself.
func TestValidatorsThatStartApartMeetAtARound(t *testing.T) {
	threeOfFour(t, -1, func(run func(int)) {
		run(0)
		time.Sleep(2250 * time.Millisecond)
		run(1)
		run(3)
	})
}

// A validator that restarts at round 0 while the others are far ahead climbs
// after them. Their round-changes are too far ahead to act on, but they still
// say that a quorum has passed the rounds in between.
func TestRestartedValidatorClimbsToAFarRound(t *testing.T) {
	set, keys := testSet(t, 4)
	sent := 0
	eng := twoPhaseFor(t, set, keys, 0, BFTConfig{BroadcastRoundChange: func(*RoundChange) { sent++ }})
	eng.SetHeight(1)
	if !eng.expireRound(1, 0) || eng.expireRound(1, 1) {
		t.Fatalf("alone: at round %d, want to leave round 0 and wait at round 1", eng.Round())
	}
	if sent != 2 {
		t.Fatalf("%d round-changes sent, want one on entering round 1 and one again while waiting", sent)
	}
	for _, other := range []int{1, 3} {
		rc := &RoundChange{Height: 1, Round: 2 * MaxRoundAdvance, LockedRound: -1, ValidatorAddr: set[other].Address, Timestamp: 1}
		if err := rc.Sign(keys[other]); err != nil {
			t.Fatal(err)
		}
		eng.handleRoundChange(rc)
	}
	for r := uint32(1); r < 2*MaxRoundAdvance; r++ {
		if !eng.expireRound(1, r) {
			t.Fatalf("stuck at round %d with two others at round %d", r, 2*MaxRoundAdvance)
		}
	}
	eng.SetHeight(2)
	if !eng.expireRound(2, 0) || eng.expireRound(2, 1) {
		t.Fatal("round-changes of height 1 counted at height 2")
	}
}
