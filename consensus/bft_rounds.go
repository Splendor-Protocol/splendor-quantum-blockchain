package consensus

import (
	"bytes"
	"fmt"
	"math"
	"slices"
	"time"

	"github.com/rs/zerolog/log"

	qcrypto "github.com/splendor-protocol/splendor-quantum-blockchain/core/crypto"
	"github.com/splendor-protocol/splendor-quantum-blockchain/core/types"
)

func (e *BFTEngine) roundsV1(height uint64) bool {
	return e.roundsActive != nil && e.roundsActive(height)
}

func (e *BFTEngine) handleProposalTwoPhase(p *pendingProposal) bool {
	b := p.block
	if e.refreshSet != nil {
		e.refreshSet()
	}
	nValidators := e.activeCount()
	if nValidators == 0 {
		log.Error().Uint64("height", b.Header.Height).
			Msg("BFT: no validator set, cannot form a quorum for this proposal")
		return false
	}
	if e.isMember() && e.canProgress != nil && !e.canProgress() {
		log.Warn().Uint64("height", b.Header.Height).
			Msg("BFT: refusing to vote while apply is halted pending state reconciliation")
		return false
	}
	if b.Header.Height < e.currentHeight {
		return false
	}

	if p.local {
		if !e.IsLeader(b.Header.Height, e.currentRound) {
			log.Debug().Uint64("height", b.Header.Height).Uint32("round", e.currentRound).
				Msg("BFT: not the envelope leader, holding the local proposal")
			return false
		}
		if e.currentRound > 0 && e.rcQCRound != int32(e.currentRound) {
			if nValidators > 1 {
				log.Debug().Uint32("round", e.currentRound).
					Msg("BFT: waiting for a round-change QC before proposing")
				return false
			}
			e.ensureSoloRoundChangeQCLocked()
		}
		if locked, _, ok := e.lockAt(b.Header.Height); ok && b.Hash != locked {
			log.Warn().Hex("locked", locked[:8]).Hex("proposed", b.Hash[:8]).
				Msg("BFT: refusing to mint a value other than the locked body")
			return false
		}
		if err := e.signLocalEnvelope(p); err != nil {
			log.Error().Err(err).Msg("BFT: failed to sign proposal envelope")
			return false
		}
	}

	round, err := e.proposalRoundTwoPhase(p)
	if err != nil {
		log.Warn().Err(err).Uint64("height", b.Header.Height).Msg("BFT: two-phase proposal rejected")
		return false
	}

	// A view owns exactly one value.
	//
	// Replacing the value at a round this node has already prevoted in means
	// signing a second, conflicting prevote at that (height, round) — and
	// seenVotes is keyed validator|height|round|kind, so every peer answers
	// the second one by dropping that validator's prevotes for the rest of the
	// round ("equivocation — conflicting votes dropped"). An honest node did
	// this to itself: MultiValidator.propose mints a fresh body on every tick
	// until a prevote QC gives it something to lock to, so at a contended
	// height the leader handed the engine a second, different block at the
	// round it had already voted in. Every peer shown that block did the same.
	// A few ticks in, nobody's prevotes counted anywhere and the height was
	// finished. Replacing a value is what a round change is for.
	if b.Header.Height == e.currentHeight && round == e.currentRound && e.proposal != nil {
		if e.proposal.Hash != b.Hash {
			log.Warn().Uint64("height", b.Header.Height).Uint32("round", round).
				Hex("holding", e.proposal.Hash[:8]).Hex("offered", b.Hash[:8]).
				Bool("local", p.local).
				Msg("BFT: a second value at a view this node has already voted in; refused until a round change")
			return false
		}
		return e.answerDuplicateProposalLocked(p)
	}

	if !p.local {
		if err := e.admitRemoteValue(p, round); err != nil {
			log.Warn().Err(err).Uint64("height", b.Header.Height).Uint32("round", round).
				Msg("BFT: two-phase proposal rejected")
			return false
		}
	}

	if b.Header.Height != e.currentHeight {
		e.currentHeight = b.Header.Height
		e.currentRound = round
		e.clearRoundChangeLocked()
	} else if round != e.currentRound {
		e.enterTwoPhaseRoundLocked(round)
	}
	e.proposal = b
	e.voteSet = newVoteSet(b.Header.Height, round, b.Hash, nValidators, types.VoteKindPrevote)
	e.precommits = newVoteSet(b.Header.Height, round, b.Hash, nValidators, types.VoteKindPrecommit)
	e.countProposalPrevoteLocked(p)

	var ownPrevote *Vote
	if e.isMember() {
		vote, verr := e.castPrevote(b, round)
		if verr != nil {
			log.Error().Err(verr).Msg("BFT: failed to prevote")
			return false
		}
		ownPrevote = vote
		if _, addErr := e.voteSet.AddVote(vote); addErr != nil {
			logVoteAddFailure(addErr, "own prevote")
		}
		if e.broadcast != nil {
			e.broadcast(vote)
		}
	}

	if p.local && e.broadcastP != nil {
		e.broadcastP(&ProposalMsg{Block: b, Vote: ownPrevote, Envelope: p.envelope, POL: e.attachedPOL(p, b)})
	}

	e.drainPendingVotes()
	e.advanceProposalQuorumsLocked(b, round)
	return true
}

// The signed envelope does not cover the optional vote. Authenticate it as
// a vote from the envelope leader before counting it, including on re-proposals
// where the leader and the original block producer are different validators.
func (e *BFTEngine) countProposalPrevoteLocked(p *pendingProposal) {
	vote := p.vote
	if vote == nil || vote.Kind != types.VoteKindPrevote || p.envelope == nil ||
		vote.ValidatorAddr != p.envelope.LeaderAddr {
		return
	}
	if err := e.admitVote(vote); err != nil {
		log.Debug().Err(err).Msg("BFT: proposer's prevote could not be authenticated")
		return
	}
	if _, err := e.voteSet.AddVote(vote); err != nil {
		log.Debug().Err(err).Msg("BFT: proposer's prevote not counted")
	}
}

// A certificate can arrive before the proposal. Process either phase as
// soon as the buffered votes have a value to attach to.
func (e *BFTEngine) advanceProposalQuorumsLocked(b *types.Block, round uint32) {
	if e.precommits != nil && e.precommits.HasQuorum() {
		e.recordQuorum(b)
		e.commitBlock(b)
		return
	}
	hasCurrentPOL := e.hasPOL && e.polHeight == b.Header.Height && e.polRound == round && e.polHash == b.Hash
	if e.voteSet != nil && e.voteSet.HasQuorum() && !hasCurrentPOL {
		e.onPrevoteQuorum(b, round)
	}
}

// answerDuplicateProposalLocked handles a repeat of the proposal this node has
// already adopted at its current view — the leader's periodic rebroadcast of
// the body it is locked to.
//
// It re-sends the votes this node already signed there. The SAME votes: their
// bytes are unchanged, so a peer that has them counts a duplicate, and a peer
// that lost the first copy finally hears it. Signing fresh ones would change
// nothing but the timestamp, and re-opening the vote sets would throw away
// every prevote collected since.
//
// It reports the proposal as not newly adopted, which is what keeps the round
// deadline where it is: a leader that rebroadcasts faster than the round
// timeout must not be able to hold the view change off for ever.
func (e *BFTEngine) answerDuplicateProposalLocked(p *pendingProposal) bool {
	// Snapshot the value: commitBlock below can clear e.proposal, so reading
	// the field again after it would dereference nil.
	held := e.proposal
	round := e.currentRound
	e.countProposalPrevoteLocked(p)
	prevote := e.voteSet.VoteFrom(e.localAddr)
	precommit := e.precommits.VoteFrom(e.localAddr)
	if p.local && e.broadcastP != nil {
		e.broadcastP(&ProposalMsg{Block: held, Vote: prevote, Envelope: p.envelope, POL: e.attachedPOL(p, held)})
	}
	if e.broadcast != nil {
		if prevote != nil {
			e.broadcast(prevote)
		}
		if precommit != nil {
			e.broadcast(precommit)
		}
	}
	// A vote that overtook this copy on the wire still belongs to the set.
	e.drainPendingVotes()
	e.advanceProposalQuorumsLocked(held, round)
	log.Debug().Uint64("height", held.Header.Height).Uint32("round", round).
		Hex("hash", held.Hash[:8]).
		Msg("BFT: duplicate proposal at the current view; re-sent this node's votes")
	return false
}

// attachedPOL returns the prevote quorum to attach to a locally broadcast
// proposal. A wire-provided POL (a re-proposal from a peer) is kept as-is; a
// locally built proposal for a value this node holds a POL for gets the
// retained quorum, so a peer locked to another value can verify and unlock. A
// round-change-selected value gets the certificate carried by its round-change.
func (e *BFTEngine) attachedPOL(p *pendingProposal, b *types.Block) []*Vote {
	if p != nil && len(p.pol) > 0 {
		return p.pol
	}
	if e.hasPOL && e.polHeight == b.Header.Height && e.polHash == b.Hash {
		return e.polVotes
	}
	if e.rcValueSet && b.Header.Height == e.currentHeight && b.Hash == e.rcValueHash {
		return e.rcValueVotes
	}
	return nil
}

func (e *BFTEngine) signLocalEnvelope(p *pendingProposal) error {
	if p.envelope != nil {
		return nil
	}
	env := &ProposalEnvelope{
		Height:     p.block.Header.Height,
		Round:      e.currentRound,
		BlockHash:  p.block.Hash,
		LeaderAddr: e.localAddr,
		POLRound:   -1,
		Timestamp:  time.Now().Unix(),
	}
	if hash, round, ok := e.lockAt(p.block.Header.Height); ok {
		env.POLRound = int32(round)
		env.POLHash = hash
	}
	if err := env.Sign(e.localPrivKey); err != nil {
		return err
	}
	p.envelope = env
	return nil
}

func (e *BFTEngine) proposalRoundTwoPhase(p *pendingProposal) (uint32, error) {
	if p.local {
		return e.currentRound, nil
	}
	env := p.envelope
	if env == nil {
		return 0, fmt.Errorf("bft_rounds_v1 proposal missing envelope")
	}
	b := p.block
	if env.Height != b.Header.Height || env.BlockHash != b.Hash {
		return 0, fmt.Errorf("envelope does not match the proposed block")
	}
	leader, ok := e.LeaderAddress(env.Height, env.Round)
	if !ok || env.LeaderAddr != leader {
		return 0, fmt.Errorf("envelope leader %s is not scheduled for height %d round %d",
			env.LeaderAddr, env.Height, env.Round)
	}
	pk := e.keyAt(env.Height, env.LeaderAddr)
	if pk == nil {
		return 0, fmt.Errorf("envelope leader %s is not in this node's validator set", env.LeaderAddr)
	}
	if err := env.Verify(pk); err != nil {
		return 0, err
	}
	if env.Round > e.currentRound+MaxRoundAdvance {
		return 0, fmt.Errorf("proposal is at round %d, this node is at %d (max advance %d)",
			env.Round, e.currentRound, MaxRoundAdvance)
	}
	if b.Header.Height == e.currentHeight && env.Round < e.currentRound {
		return 0, fmt.Errorf("proposal is at round %d, this node has already left it for %d",
			env.Round, e.currentRound)
	}
	return env.Round, nil
}

func (e *BFTEngine) admitRemoteValue(p *pendingProposal, round uint32) error {
	b := p.block
	pk := e.keyAt(b.Header.Height, b.Header.ValidatorAddr)
	if pk == nil {
		return fmt.Errorf("no key for the original producer %s", b.Header.ValidatorAddr)
	}
	if err := b.VerifySignature(pk); err != nil {
		return fmt.Errorf("block signature invalid: %w", err)
	}
	if e.validateProposal != nil {
		if err := e.validateProposal(b); err != nil {
			return err
		}
	}
	if locked, lockRound, ok := e.lockAt(b.Header.Height); ok && b.Hash != locked {
		env := p.envelope
		if env == nil || env.POLRound < 0 || env.POLHash != b.Hash {
			return fmt.Errorf("locked to %x, proposal is %x with no later POL", locked[:8], b.Hash[:8])
		}
		if uint32(env.POLRound) <= lockRound || !e.verifyPOL(b.Header.Height, uint32(env.POLRound), b.Hash, p.pol) {
			return fmt.Errorf("proposal POL does not unlock the locked value")
		}
	}
	_ = round
	return nil
}

func (e *BFTEngine) verifyPOL(height uint64, round uint32, hash [32]byte, votes []*Vote) bool {
	n := e.activeCount()
	if n == 0 {
		return false
	}
	need := (n*2)/3 + 1
	seen := make(map[qcrypto.Address]struct{})
	ok := 0
	for _, v := range votes {
		if v == nil || v.Kind != types.VoteKindPrevote || v.Height != height || v.Round != round || v.BlockHash != hash {
			return false
		}
		pk := e.keyAt(v.Height, v.ValidatorAddr)
		if pk == nil || v.Verify(pk) != nil {
			return false
		}
		if _, dup := seen[v.ValidatorAddr]; dup {
			return false
		}
		seen[v.ValidatorAddr] = struct{}{}
		ok++
	}
	return ok >= need
}

func (e *BFTEngine) castPrevote(b *types.Block, round uint32) (*Vote, error) {
	// A prevote is not the value lock. Record it separately so a restart can
	// refuse a conflicting prevote at the SAME (height, round) without carrying
	// a bare prevote as a permanent per-height commitment.
	if e.journal != nil {
		if err := e.journal.RecordPrevote(b.Header.Height, round, b.Hash); err != nil {
			return nil, err
		}
	}
	vote := &Vote{
		Height:        b.Header.Height,
		Round:         round,
		BlockHash:     b.Hash,
		ValidatorAddr: e.localAddr,
		Timestamp:     time.Now().Unix(),
		Kind:          types.VoteKindPrevote,
	}
	if err := vote.Sign(e.localPrivKey); err != nil {
		return nil, err
	}
	return vote, nil
}

func (e *BFTEngine) castPrecommit(b *types.Block, round uint32, polRound uint32) (*Vote, error) {
	if e.journal != nil {
		record := func() error { return e.journal.RecordWithPOL(b.Header.Height, round, b.Hash, polRound) }
		if err := e.journal.lockBody(b, record); err != nil {
			return nil, err
		}
	}
	vote := &Vote{
		Height:        b.Header.Height,
		Round:         round,
		BlockHash:     b.Hash,
		ValidatorAddr: e.localAddr,
		Timestamp:     time.Now().Unix(),
		Kind:          types.VoteKindPrecommit,
	}
	if err := vote.Sign(e.localPrivKey); err != nil {
		return nil, err
	}
	e.signedHeight, e.signedRound, e.hasSigned = b.Header.Height, round, true
	e.votedHash, e.votedHeight, e.votedRound, e.hasVoted = b.Hash, b.Header.Height, round, true
	e.lockedProposal = b
	if e.journal != nil {
		if err := e.journal.SaveProposal(b); err != nil {
			log.Warn().Err(err).Uint64("height", b.Header.Height).
				Msg("BFT: failed to persist locked proposal body for rebroadcast")
		}
	}
	return vote, nil
}

func (e *BFTEngine) onPrevoteQuorum(b *types.Block, round uint32) {
	e.hasPOL = true
	e.polHash = b.Hash
	e.polRound = round
	e.polHeight = b.Header.Height
	// Retain the quorum itself so a later leader (or this node re-proposing the
	// locked body) can attach the authenticated prevote certificate. Merely
	// naming a later POL round in an envelope is not enough for a peer locked to
	// a different value: it needs the actual votes to verify.
	if e.voteSet != nil {
		e.polVotes = e.voteSet.Votes()
	}
	// Persist the certificate so a restart can re-attach it to a round-change
	// instead of losing the lock — and the ability to unlock peers — with the
	// in-memory copy. Gated on the fork: the single-vote path has no POL.
	if e.roundsV1(b.Header.Height) && e.journal != nil {
		if err := e.journal.savePOL(b.Header.Height, round, b.Hash, e.polVotes, b); err != nil {
			log.Warn().Err(err).Uint64("height", b.Header.Height).
				Msg("BFT: failed to persist the POL certificate")
		}
	}
	e.lockedProposal = b
	if !e.isMember() {
		return
	}
	pc, err := e.castPrecommit(b, round, round)
	if err != nil {
		log.Error().Err(err).Msg("BFT: failed to precommit after POL")
		return
	}
	if e.precommits == nil {
		e.precommits = newVoteSet(b.Header.Height, round, b.Hash, e.activeCount(), types.VoteKindPrecommit)
	}
	if _, addErr := e.precommits.AddVote(pc); addErr != nil {
		log.Debug().Err(addErr).Msg("BFT: own precommit not counted")
	}
	if e.broadcast != nil {
		e.broadcast(pc)
	}
	e.drainPendingVotes()
	if e.precommits.HasQuorum() {
		e.recordQuorum(b)
		e.commitBlock(b)
	}
}

func (e *BFTEngine) handleVoteTwoPhase(vote *Vote) {
	pubKey := e.keyAt(vote.Height, vote.ValidatorAddr)
	if pubKey == nil {
		log.Warn().Str("from", vote.ValidatorAddr.String()).Msg("BFT: vote from unknown validator")
		return
	}
	if err := vote.Verify(pubKey); err != nil {
		log.Warn().Err(err).Str("from", vote.ValidatorAddr.String()).Msg("BFT: invalid vote signature")
		return
	}
	if vote.Kind != types.VoteKindPrevote && vote.Kind != types.VoteKindPrecommit {
		log.Debug().Str("kind", vote.Kind).Msg("BFT: ignoring non two-phase vote under bft_rounds_v1")
		return
	}

	key := voteSeenKey(vote)
	if prev, ok := e.seenVotes[key]; ok {
		if prev.BlockHash != vote.BlockHash {
			log.Warn().
				Str("from", vote.ValidatorAddr.String()).
				Str("kind", vote.Kind).
				Uint64("height", vote.Height).
				Msg("BFT: equivocation — conflicting votes dropped")
			return
		}
	} else {
		if len(e.seenVotes) >= maxSeenVotes {
			e.pruneSeenVotes(e.currentHeight)
		}
		if len(e.seenVotes) < maxSeenVotes {
			cp := *vote
			e.seenVotes[key] = &cp
		}
	}

	switch vote.Kind {
	case types.VoteKindPrevote:
		if e.voteSet == nil || vote.Height != e.currentHeight || vote.Round != e.currentRound {
			if vote.Height >= e.currentHeight {
				e.bufferVote(vote)
			}
			return
		}
		reached, err := e.voteSet.AddVote(vote)
		if err != nil {
			log.Debug().Err(err).Msg("BFT: rejected prevote")
			return
		}
		if reached && e.proposal != nil {
			e.onPrevoteQuorum(e.proposal, vote.Round)
		}
	case types.VoteKindPrecommit:
		if e.precommits == nil || vote.Height != e.currentHeight || vote.Round != e.currentRound {
			if vote.Height >= e.currentHeight {
				e.bufferVote(vote)
			}
			return
		}
		reached, err := e.precommits.AddVote(vote)
		if err != nil {
			log.Debug().Err(err).Msg("BFT: rejected precommit")
			return
		}
		if reached && e.proposal != nil {
			e.recordQuorum(e.proposal)
			e.commitBlock(e.proposal)
		}
	}
}

// quorumReachedRoundLocked reports whether a quorum is known to be at the
// current round or beyond it. Until then the timer keeps this node here: one
// that ran ahead alone (started first, or cut off) keeps most of its lead over
// the others, and no round collects its quorum until they have caught up.
func (e *BFTEngine) quorumReachedRoundLocked() bool {
	if e.currentRound == 0 || e.proposal != nil {
		return true // nothing to wait for, or the round's leader had its quorum
	}
	here := e.rcByRound[e.currentRound]
	n := len(here)
	for addr, rc := range e.futureRoundChange {
		if here[addr] == nil && rc.Round >= e.currentRound {
			n++
		}
	}
	return n >= (e.activeCount()*2)/3+1
}

func (e *BFTEngine) viewChangeTwoPhaseLocked() bool {
	e.startTwoPhaseRoundLocked(e.currentRound + 1)
	h, r := e.currentHeight, e.currentRound
	log.Warn().Uint64("height", h).Uint32("round", r).
		Msg("BFT: round timeout, two-phase view change")
	cb := e.onViewChange
	if cb != nil {
		go cb(h, r)
	}
	return true
}

func (e *BFTEngine) startTwoPhaseRoundLocked(round uint32) {
	e.enterTwoPhaseRoundLocked(round)
	e.voteSet = nil
	e.precommits = nil
	e.proposal = nil
	e.broadcastLocalRoundChangeLocked()
}

func (e *BFTEngine) broadcastLocalRoundChangeLocked() {
	if !e.isMember() {
		return
	}
	rc, err := e.signRoundChange(e.currentHeight, e.currentRound)
	if err != nil {
		log.Error().Err(err).Msg("BFT: failed to sign round-change")
		return
	}
	e.addRoundChangeLocked(rc)
	if e.broadcastRC != nil {
		e.broadcastRC(rc)
	}
}

func (e *BFTEngine) signRoundChange(height uint64, round uint32) (*RoundChange, error) {
	rc := &RoundChange{
		Height:        height,
		Round:         round,
		LockedRound:   -1,
		ValidatorAddr: e.localAddr,
		Timestamp:     time.Now().Unix(),
	}
	if hash, lr, ok := e.lockAt(height); ok {
		rc.LockedHash = hash
		rc.LockedRound = int32(lr)
		// Carry the certificate (POL) that justifies the lock, so the next
		// leader can re-propose the highest locked value with its quorum even
		// if it never witnessed that quorum itself.
		if e.hasPOL && e.polHeight == height && e.polRound == lr && e.polHash == hash {
			rc.POLVotes = e.polVotes
		}
	}
	if err := rc.Sign(e.localPrivKey); err != nil {
		return nil, err
	}
	return rc, nil
}

func (e *BFTEngine) clearRoundChangeLocked() {
	e.rcByRound = make(map[uint32]map[qcrypto.Address]*RoundChange)
	e.futureRoundChange = nil
	e.resetRoundChangeSelectionLocked()
}

func (e *BFTEngine) resetRoundChangeSelectionLocked() {
	e.rcQCRound = -1
	e.rcValueHash = [32]byte{}
	e.rcValueRound = 0
	e.rcValueVotes = nil
	e.rcValueSet = false
}

func (e *BFTEngine) enterTwoPhaseRoundLocked(round uint32) {
	e.currentRound = round
	for older := range e.rcByRound {
		if older < round {
			delete(e.rcByRound, older)
		}
	}
	e.pruneStalePendingVotesLocked()
	e.resetRoundChangeSelectionLocked()
	e.updateRoundChangeQuorumLocked()
}

func (e *BFTEngine) addRoundChangeLocked(rc *RoundChange) {
	if e.rcByRound == nil {
		e.rcByRound = make(map[uint32]map[qcrypto.Address]*RoundChange)
	}
	m := e.rcByRound[rc.Round]
	if m == nil {
		m = make(map[qcrypto.Address]*RoundChange)
		e.rcByRound[rc.Round] = m
	}
	m[rc.ValidatorAddr] = rc
	if rc.Round == e.currentRound {
		e.updateRoundChangeQuorumLocked()
	}
}

func (e *BFTEngine) updateRoundChangeQuorumLocked() {
	m := e.rcByRound[e.currentRound]
	need := (e.activeCount()*2)/3 + 1
	if len(m) >= need {
		e.rcQCRound = int32(e.currentRound)
		e.selectJustifiedValueLocked(m)
	}
}

// selectJustifiedValueLocked picks the value with the highest locked round from
// the round-change quorum and retains its certificate. Called with stateMu held.
//
// A lock is only treated as "justified" when the round-change carries a prevote
// quorum (POL) that VERIFIES for the advertised (height, round, hash). A signed
// round-change can name any lock round; without a matching quorum a fabricated
// high round must not steer selection. A bare lock — no POL, or a POL that does
// not verify — is retained only as a fallback so the leader is still constrained
// by some validator's vote, but it never out-ranks a lower round that IS
// justified.
func (e *BFTEngine) selectJustifiedValueLocked(m map[qcrypto.Address]*RoundChange) {
	var (
		justified *RoundChange
		bare      *RoundChange
	)
	for _, rc := range m {
		if rc == nil || rc.LockedRound < 0 {
			continue
		}
		if len(rc.POLVotes) > 0 && e.verifyPOL(rc.Height, uint32(rc.LockedRound), rc.LockedHash, rc.POLVotes) {
			if justified == nil || rc.LockedRound > justified.LockedRound ||
				(rc.LockedRound == justified.LockedRound && bytes.Compare(rc.LockedHash[:], justified.LockedHash[:]) > 0) {
				justified = rc
			}
			continue
		}
		if bare == nil || rc.LockedRound > bare.LockedRound ||
			(rc.LockedRound == bare.LockedRound && bytes.Compare(rc.LockedHash[:], bare.LockedHash[:]) > 0) {
			bare = rc
		}
	}

	switch {
	case justified != nil:
		e.rcValueHash = justified.LockedHash
		e.rcValueRound = uint32(justified.LockedRound)
		e.rcValueVotes = justified.POLVotes
		e.rcValueSet = true
	case bare != nil:
		// A bare vote still constrains the leader (safety) even without a
		// quorum: it cannot be silently replaced by a fresh block.
		e.rcValueHash = bare.LockedHash
		e.rcValueRound = uint32(bare.LockedRound)
		e.rcValueVotes = nil
		e.rcValueSet = true
	default:
		e.rcValueSet = false
		e.rcValueVotes = nil
	}
}

// JustifiedValue returns the value selected from the current round-change quorum
// (the highest locked round) and its certificate, if one has been selected.
func (e *BFTEngine) JustifiedValue() (hash [32]byte, round uint32, votes []*Vote, ok bool) {
	e.stateMu.Lock()
	defer e.stateMu.Unlock()
	if !e.rcValueSet {
		return [32]byte{}, 0, nil, false
	}
	return e.rcValueHash, e.rcValueRound, e.rcValueVotes, true
}

func (e *BFTEngine) ensureSoloRoundChangeQCLocked() {
	if e.activeCount() != 1 {
		return
	}
	if e.rcQCRound == int32(e.currentRound) {
		return
	}
	rc, err := e.signRoundChange(e.currentHeight, e.currentRound)
	if err != nil {
		return
	}
	e.addRoundChangeLocked(rc)
}

func (e *BFTEngine) handleRoundChange(rc *RoundChange) {
	e.stateMu.Lock()
	defer e.stateMu.Unlock()
	if rc == nil || rc.Height != e.currentHeight || rc.Round < e.currentRound ||
		rc.Round > math.MaxInt32 || !e.roundChangeAllowed(rc.Height) {
		return
	}
	e.validatorsMu.RLock()
	active := e.activeLocked()
	e.validatorsMu.RUnlock()
	sender := func(v ValidatorInfo) bool { return v.Address == rc.ValidatorAddr }
	pk := e.keyAt(rc.Height, rc.ValidatorAddr)
	if pk == nil || !slices.ContainsFunc(active, sender) {
		return
	}
	if err := rc.Verify(pk); err != nil {
		log.Warn().Err(err).Msg("BFT: invalid round-change")
		return
	}
	if rc.Round > e.currentRound {
		if e.roundsV1(rc.Height) {
			e.trackFutureRoundChangeLocked(rc, active)
		}
		if rc.Round < e.currentRound || rc.Round-e.currentRound > MaxRoundAdvance {
			return
		}
	}
	e.addRoundChangeLocked(rc)
	if rc.Round == e.currentRound && e.rcQCRound == int32(e.currentRound) && e.IsLeader(e.currentHeight, e.currentRound) {
		if cb := e.onViewChange; cb != nil {
			h, r := e.currentHeight, e.currentRound
			go cb(h, r)
		}
	}
}

// A round fence bounds proposal and vote buffering. A lagging node still needs
// to hear authenticated round changes: f+1 active validators at or beyond a
// round imply at least one honest validator has entered it. Keep a nearby view
// that already has a quorum until its timer fires. Proposing at the new round
// still requires a full round-change quorum. The existing POL and durable
// vote-lock checks still govern voting.
func (e *BFTEngine) trackFutureRoundChangeLocked(rc *RoundChange, active []ValidatorInfo) {
	if e.futureRoundChange == nil {
		e.futureRoundChange = make(map[qcrypto.Address]*RoundChange)
	}
	if previous := e.futureRoundChange[rc.ValidatorAddr]; previous == nil || rc.Round > previous.Round {
		e.futureRoundChange[rc.ValidatorAddr] = rc
	}
	rounds := make([]uint32, 0, len(active))
	for _, member := range active {
		if latest := e.futureRoundChange[member.Address]; latest != nil && latest.Round > e.currentRound {
			rounds = append(rounds, latest.Round)
		}
	}
	needed := (len(active)-1)/3 + 1
	if len(rounds) < needed {
		return
	}
	slices.Sort(rounds)
	target := rounds[len(rounds)-needed]
	if target-e.currentRound <= MaxRoundAdvance && e.rcQCRound == int32(e.currentRound) {
		return
	}
	for _, member := range active {
		if latest := e.futureRoundChange[member.Address]; latest != nil && latest.Round == target {
			e.addRoundChangeLocked(latest)
		}
	}
	log.Info().Uint64("height", rc.Height).Uint32("from_round", e.currentRound).Uint32("round", target).
		Msg("BFT: catching up to authenticated peer rounds")
	e.startTwoPhaseRoundLocked(target)
}

// restorePOLOnceLocked re-hydrates the POL certificate this node witnessed in a
// previous process from the journal, so a crash does not lose the lock (or the
// ability to attach a verifiable certificate to a round-change). It runs once
// per height; the certificate is re-verified against the LIVE validator set
// before it is trusted, so one that no longer matches the set is dropped rather
// than used to unlock peers. Caller holds stateMu.
func (e *BFTEngine) restorePOLOnceLocked(height uint64) {
	if !e.roundsV1(height) || e.hasPOL || e.journal == nil || e.polRestoredHeight == height || e.activeCount() == 0 {
		return
	}
	e.polRestoredHeight = height
	h, r, hash, votes, body, ok := e.journal.loadPOLWithProposal()
	if !ok || h != height {
		return
	}
	if !e.verifyPOL(h, r, hash, votes) {
		log.Warn().Uint64("height", h).Uint32("round", r).
			Msg("BFT: dropping a journaled POL that does not verify against the current validator set")
		return
	}
	e.hasPOL = true
	e.polHeight = h
	e.polRound = r
	e.polHash = hash
	e.polVotes = votes
	if body != nil && body.Header.Height == h && body.Hash == hash && body.Validate() == nil {
		if key := e.keyAt(body.Header.Height, body.Header.ValidatorAddr); key != nil && body.VerifySignature(key) == nil {
			if !e.hasVoted || e.votedHeight != h || e.votedRound <= r {
				e.lockedProposal = body
			}
		}
	}
}

func (e *BFTEngine) lockAt(height uint64) (hash [32]byte, round uint32, ok bool) {
	e.restorePOLOnceLocked(height)
	if e.hasVoted && e.votedHeight == height {
		hash, round, ok = e.votedHash, e.votedRound, true
	} else if e.journal != nil {
		if jh, jr, jhash, jok := e.journal.Last(); jok && jh == height {
			hash, round, ok = jhash, jr, true
		}
	}
	if e.hasPOL && e.polHeight == height && (!ok || e.polRound > round) {
		return e.polHash, e.polRound, true
	}
	return hash, round, ok
}

// CanPropose reports whether a two-phase leader may issue a proposal now.
func (e *BFTEngine) CanPropose() bool {
	e.stateMu.Lock()
	defer e.stateMu.Unlock()
	if !e.roundsV1(e.currentHeight) {
		return true
	}
	if e.currentRound == 0 {
		return true
	}
	return e.rcQCRound == int32(e.currentRound)
}
