package consensus

import (
	"context"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/splendor-protocol/splendor-quantum-blockchain/core/types"
)

// Three of four validators are online and must commit one block, wherever their
// rounds begin. Rounds 0, 1 and 2 of height 1 belong to members 1, 2 and 3, and
// member 2 is offline. All rounds last the same here, so a lead over the others
// never shrinks by itself. The clock is simulated.
func TestThreeOfFourMeetAtARound(t *testing.T) {
	for _, tc := range []struct {
		name    string
		holding int           // this member never proposes; -1 for none
		first   int           // this member starts first
		lead    time.Duration // and waits alone for this long
		rounds  [4]int        // the round each member starts at
		legacy  bool          // without bft_rounds_v1
	}{
		// Not synced, --vote-only, or missing the body it is locked to.
		{name: "a leader holds its proposal", holding: 1},
		{name: "a leader holds its proposal at a round that has its quorum", holding: 1, rounds: [4]int{4, 4, 0, 4}},
		{name: "one starts early", holding: -1, lead: 13 * time.Second},
		{name: "one is far behind, one far ahead", holding: -1, rounds: [4]int{0, 200, 0, 600}},
		{name: "one is far ahead", holding: -1, rounds: [4]int{600, 2, 0, 3}},
		// Nothing calls a leader back to a round it left, so it must not leave.
		{name: "a leader holds its proposal, single vote", holding: 1, first: 1, lead: 13 * time.Second, legacy: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				set, keys := testSet(t, 4)
				engines := make(map[int]*BFTEngine)
				running := make([]atomic.Bool, 4)
				committed := make(chan *types.Block, 16)
				others := func(me int, deliver func(*BFTEngine)) {
					for i, e := range engines {
						if i != me && running[i].Load() {
							deliver(e)
						}
					}
				}
				propose := func(me int, h uint64, r uint32) {
					if e := engines[me]; me != tc.holding && e.IsLeader(h, r) {
						e.ProposeBlock(proposalAt(t, set, keys, h, r, 1).Block)
					}
				}
				for _, me := range []int{0, 1, 3} {
					cfg := BFTConfig{
						RoundTimeout: 5 * time.Second,
						OnCommit:     func(b *types.Block) error { committed <- b; return nil },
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
					}
					if tc.legacy {
						engines[me] = engineFor(t, set, keys, me, cfg)
					} else {
						engines[me] = twoPhaseFor(t, set, keys, me, cfg)
					}
					engines[me].SetHeight(1)
					for r := 1; r <= tc.rounds[me]; r++ {
						engines[me].enterTwoPhaseRoundLocked(uint32(r))
					}
				}
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				run := func(me int) {
					running[me].Store(true)
					go func() { _ = engines[me].Run(ctx) }()
					propose(me, 1, 0)
				}
				run(tc.first)
				time.Sleep(tc.lead)
				for me := range engines {
					if me != tc.first {
						run(me)
					}
				}
				var hash [32]byte
				for i := range engines {
					select {
					case b := <-committed:
						if hash == ([32]byte{}) {
							hash = b.Hash
						}
						if b.Hash != hash {
							t.Fatal("two different blocks committed at one height")
						}
					case <-time.After(2 * time.Hour):
						t.Fatalf("%d: not committed with three of four online: rounds %d, %d and %d",
							i, engines[0].Round(), engines[1].Round(), engines[3].Round())
					}
				}
			})
		})
	}
}

// Above round 0 the timer moves a node on only once a quorum, three of four, is
// known to be at its round or beyond, or the round's leader has proposed.
func TestRoundTimeoutWaitsForAQuorumAtTheRound(t *testing.T) {
	set, keys := testSet(t, 4)
	sent := 0
	eng := twoPhaseFor(t, set, keys, 0, BFTConfig{BroadcastRoundChange: func(*RoundChange) { sent++ }})
	eng.SetHeight(1)
	announce := func(member int, round uint32) {
		t.Helper()
		rc := &RoundChange{Height: 1, Round: round, LockedRound: -1, ValidatorAddr: set[member].Address}
		if err := rc.Sign(keys[member]); err != nil {
			t.Fatal(err)
		}
		eng.handleRoundChange(rc)
	}
	expire := func(round uint32, want bool, why string) {
		t.Helper()
		if eng.expireRound(1, round) != want {
			t.Fatalf("%s: at round %d, want to leave round %d: %t", why, eng.Round(), round, want)
		}
	}
	expire(0, true, "alone at round 0")
	expire(1, false, "alone")
	if sent != 2 {
		t.Fatalf("%d round-changes sent, want one on entering round 1 and one while waiting", sent)
	}
	announce(1, 1)
	expire(1, false, "two of four")
	announce(3, 2)
	expire(1, true, "two here and one beyond")

	const far = 2 * MaxRoundAdvance
	announce(1, far) // too far ahead to count for a quorum now
	eng.startTwoPhaseRoundLocked(far)
	expire(far, false, "two of four")
	announce(3, far)
	expire(far, true, "one of them announced this round long ago")
	expire(far+1, false, "alone again")
	eng.proposal = proposalAt(t, set, keys, 1, far+1, 1).Block
	expire(far+1, true, "the leader of this round had its quorum")
}
