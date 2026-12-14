package consensus

import (
	"context"
	"testing"
	"time"

	"github.com/splendor-protocol/splendor-quantum-blockchain/core/types"
)

// A leader that holds its proposal (--vote-only, not synced, or missing the
// body it is locked to) leaves its round like everyone else. With two-phase
// rounds its round-change is part of the quorum: while it kept the round to
// itself, three of four online could never reach the next leader.
func TestLeaderThatHoldsItsProposalLeavesTheRound(t *testing.T) {
	set, keys := testSet(t, 4)
	const holding, offline, next = 1, 2, 3 // height 1: rounds 0, 1 and 2
	engines := make(map[int]*BFTEngine)
	committed := make(chan int, 16)
	others := func(me int, deliver func(*BFTEngine)) {
		for i, e := range engines {
			if i != me {
				deliver(e)
			}
		}
	}
	for _, me := range []int{0, holding, next} {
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
			OnViewChange: func(h uint64, r uint32) {
				if e := engines[me]; me != holding && e.IsLeader(h, r) {
					e.ProposeBlock(proposalAt(t, set, keys, h, r, 1).Block)
				}
			},
		})
		engines[me].SetHeight(1)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	for _, e := range engines {
		go func() { _ = e.Run(ctx) }()
	}
	for range engines {
		select {
		case <-committed:
		case <-time.After(30 * time.Second):
			t.Fatalf("height 1 never committed with three of four online: the holding leader is at round %d, the others at %d and %d",
				engines[holding].Round(), engines[0].Round(), engines[next].Round())
		}
	}
}
