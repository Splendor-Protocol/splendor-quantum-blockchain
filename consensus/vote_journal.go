package consensus

import (
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"time"

	"github.com/splendor-protocol/splendor-quantum-blockchain/core/block"
	qcrypto "github.com/splendor-protocol/splendor-quantum-blockchain/core/crypto"
	"github.com/splendor-protocol/splendor-quantum-blockchain/core/persist"
	"github.com/splendor-protocol/splendor-quantum-blockchain/core/types"
)

// ErrDoubleSign is returned when a vote would contradict one this validator
// already signed: a different block at the same height (any round), or any
// vote for a height or round this validator has already moved past.
var ErrDoubleSign = errors.New("refusing to sign a vote that contradicts one already signed")

// VoteJournal is the durable record of the last vote this validator signed.
//
// The engine's in-memory lock protects a running process from voting twice in
// one round. It does not survive a restart: a validator that crashed after
// voting for block A at (h, r) and came back before the height committed
// would happily vote for block B at the same (h, r), and two conflicting
// certificates for one height is the thing BFT exists to prevent. The journal
// is written and fsynced (file and parent directory) BEFORE the vote is
// signed, so whatever the process finds on disk after a restart is at least
// as far along as anything it ever put on the wire.
type VoteJournal struct {
	mu   sync.Mutex
	path string
	last *journalEntry // nil until the first vote
	// lastPrevote records the most recent PREVOTE this validator signed,
	// separately from the value lock (last). A prevote at a view must not
	// survive that view's round advancing; a value lock survives the height.
	// Keeping them apart lets a restart resume at the round after a prevote
	// that never reached a precommit, without turning a prevote into the
	// permanent per-height value commitment.
	lastPrevote *prevoteEntry
	// cert is the persisted POL (proof-of-lock) certificate: the prevote
	// quorum this node witnessed that justifies its lock. It is a separate
	// file because a POL is evidence a future leader verifies vote-by-vote,
	// not a value commitment this node itself signed.
	cert *certEntry
}

type journalEntry struct {
	Height    uint64 `json:"height"`
	Round     uint32 `json:"round"`
	BlockHash string `json:"block_hash"`
	POLRound  uint32 `json:"pol_round,omitempty"`
}

type prevoteEntry struct {
	Height    uint64 `json:"height"`
	Round     uint32 `json:"round"`
	BlockHash string `json:"block_hash"`
}

// certEntry is the on-disk form of a POL certificate: the prevote quorum that
// justifies a locked value, plus the height/round/hash it locks. Votes are
// ML-DSA-65 prevotes, each re-verified against the live validator set on load.
type certEntry struct {
	Height    uint64       `json:"height"`
	Round     uint32       `json:"round"`
	BlockHash string       `json:"block_hash"`
	Votes     []*Vote      `json:"votes"`
	Proposal  *types.Block `json:"proposal,omitempty"`
}

// Bound the certificate and the accompanying block body read from disk.
const (
	maxPOLVotes     = 1024
	maxPOLFileBytes = block.MaxBlockWireBytes + (8 << 20)
)

// OpenVoteJournal loads the journal at path, creating the parent directory.
// A missing file is an empty journal; a corrupt one is an error, because
// guessing is exactly what this file exists to avoid.
func OpenVoteJournal(path string) (*VoteJournal, error) {
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return nil, fmt.Errorf("vote journal: %w", err)
	}
	j := &VoteJournal{path: path}
	b, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		if err := j.loadSidecars(); err != nil {
			return nil, err
		}
		return j, nil
	}
	if err != nil {
		return nil, fmt.Errorf("vote journal: %w", err)
	}
	if len(b) == 0 {
		if err := j.loadSidecars(); err != nil {
			return nil, err
		}
		return j, nil
	}
	var e journalEntry
	if err := json.Unmarshal(b, &e); err != nil {
		return nil, fmt.Errorf("vote journal %s is corrupt: %w", path, err)
	}
	if _, err := hex.DecodeString(e.BlockHash); err != nil || len(e.BlockHash) != 64 {
		return nil, fmt.Errorf("vote journal %s is corrupt: bad block hash", path)
	}
	j.last = &e
	if err := j.loadSidecars(); err != nil {
		return nil, err
	}
	return j, nil
}

// Last returns the last recorded vote, or ok=false when none.
func (j *VoteJournal) Last() (height uint64, round uint32, hash [32]byte, ok bool) {
	j.mu.Lock()
	defer j.mu.Unlock()
	if j.last == nil {
		return 0, 0, [32]byte{}, false
	}
	b, _ := hex.DecodeString(j.last.BlockHash)
	copy(hash[:], b)
	return j.last.Height, j.last.Round, hash, true
}

// LastPrevote returns the most recently recorded PREVOTE, or ok=false.
// A prevote is a per-view (height, round) commitment: it is what must survive
// a restart only long enough to resume past the view it already voted in.
func (j *VoteJournal) LastPrevote() (height uint64, round uint32, hash [32]byte, ok bool) {
	j.mu.Lock()
	defer j.mu.Unlock()
	if j.lastPrevote == nil {
		return 0, 0, [32]byte{}, false
	}
	b, _ := hex.DecodeString(j.lastPrevote.BlockHash)
	copy(hash[:], b)
	return j.lastPrevote.Height, j.lastPrevote.Round, hash, true
}

// RecordPrevote admits and persists a prevote for (height, round, blockHash).
// It guards per-view equivocation: a different hash at the SAME (height, round)
// is refused. A different hash at a later round is a round change's new view
// and is allowed — the value lock (Record/RecordWithPOL) decides whether the
// height can change value, not the prevote.
func (j *VoteJournal) RecordPrevote(height uint64, round uint32, blockHash [32]byte) error {
	j.mu.Lock()
	defer j.mu.Unlock()
	want := hex.EncodeToString(blockHash[:])
	if p := j.lastPrevote; p != nil {
		switch {
		case height < p.Height:
			return fmt.Errorf("%w: already prevoted at height %d, asked to prevote at %d", ErrDoubleSign, p.Height, height)
		case height == p.Height && round < p.Round:
			return fmt.Errorf("%w: already prevoted at height %d round %d, asked to prevote at round %d", ErrDoubleSign, p.Height, p.Round, round)
		case height == p.Height && round == p.Round && p.BlockHash != want:
			return fmt.Errorf("%w: already prevoted %s at height %d round %d, asked to prevote %s", ErrDoubleSign, p.BlockHash[:8], height, round, want[:8])
		case height == p.Height && round == p.Round:
			return nil // identical prevote, nothing new to record
		}
	}
	e := &prevoteEntry{Height: height, Round: round, BlockHash: want}
	if err := j.writePrevote(e); err != nil {
		return fmt.Errorf("vote journal prevote: %w", err)
	}
	j.lastPrevote = e
	return nil
}

// Record admits a vote for (height, round, blockHash) and persists it, or
// returns ErrDoubleSign. Re-recording the identical vote is allowed (a retry
// of the same decision is not a second decision).
func (j *VoteJournal) Record(height uint64, round uint32, blockHash [32]byte) error {
	j.mu.Lock()
	defer j.mu.Unlock()
	want := hex.EncodeToString(blockHash[:])
	if l := j.last; l != nil {
		switch {
		case height < l.Height:
			return fmt.Errorf("%w: already voted at height %d, asked to vote at %d", ErrDoubleSign, l.Height, height)
		case height == l.Height && l.BlockHash != want:
			return fmt.Errorf("%w: already voted for %s at height %d, asked to vote for %s at round %d",
				ErrDoubleSign, l.BlockHash[:8], height, want[:8], round)
		case height == l.Height && round < l.Round:
			return fmt.Errorf("%w: already voted at height %d round %d, asked to vote at round %d", ErrDoubleSign, l.Height, l.Round, round)
		case height == l.Height && round == l.Round:
			return nil // identical vote, nothing new to record
		}
	}
	e := &journalEntry{Height: height, Round: round, BlockHash: want}
	if err := j.write(e); err != nil {
		return fmt.Errorf("vote journal: %w", err)
	}
	j.last = e
	return nil
}

// RecordWithPOL records a precommit. A different hash at the same height is
// admitted only when polRound is strictly later than the last locked round
// (an authenticated prevote QC the caller already verified).
func (j *VoteJournal) RecordWithPOL(height uint64, round uint32, blockHash [32]byte, polRound uint32) error {
	j.mu.Lock()
	defer j.mu.Unlock()
	if polRound > round {
		return fmt.Errorf("%w: prevote quorum round %d is after the precommit round %d", ErrDoubleSign, polRound, round)
	}
	want := hex.EncodeToString(blockHash[:])
	if l := j.last; l != nil {
		switch {
		case height < l.Height:
			return fmt.Errorf("%w: already voted at height %d, asked to vote at %d", ErrDoubleSign, l.Height, height)
		case height == l.Height && round < l.Round:
			return fmt.Errorf("%w: already precommitted at height %d round %d, asked to vote at round %d", ErrDoubleSign, l.Height, l.Round, round)
		case height == l.Height && l.BlockHash != want && polRound <= l.Round:
			return fmt.Errorf("%w: conflicting precommit without a later POL", ErrDoubleSign)
		case height == l.Height && l.BlockHash == want && round == l.Round:
			return nil
		}
	}
	e := &journalEntry{Height: height, Round: round, BlockHash: want, POLRound: polRound}
	if err := j.write(e); err != nil {
		return fmt.Errorf("vote journal: %w", err)
	}
	j.last = e
	return nil
}

// write replaces the journal atomically: temp file, fsync, rename, then
// fsync the parent directory so the new directory entry survives power loss.
func (j *VoteJournal) write(e *journalEntry) error {
	b, err := json.Marshal(e)
	if err != nil {
		return err
	}
	return persist.WriteFileAtomic(j.path, b, 0o600)
}

func (j *VoteJournal) prevotePath() string { return j.path + ".prevote" }

func (j *VoteJournal) polPath() string { return j.path + ".pol" }

// writePrevote persists the per-view prevote alongside the journal. It is a
// second file, not the journal entry: a prevote is not the value lock, and
// backing it into journalEntry would let a crash-recovery path confuse a
// view-level prevote for a height-level precommit lock.
func (j *VoteJournal) writePrevote(e *prevoteEntry) error {
	b, err := json.Marshal(e)
	if err != nil {
		return err
	}
	return persist.WriteFileAtomic(j.prevotePath(), b, 0o600)
}

// loadSidecars reads the per-view prevote and the POL certificate back. It is
// called wherever the journal is opened, so a restart recovers both the
// per-view commitment and the prevote quorum that justifies a lock.
func (j *VoteJournal) loadSidecars() error {
	if err := j.loadPrevote(); err != nil {
		return err
	}
	return j.loadPOL()
}

// SavePOL persists the prevote quorum (POL) that justifies a lock, so a
// restart can re-attach it to a round-change instead of losing the lock — and
// the ability to unlock peers — with the in-memory copy. The votes are an
// already-verified quorum; the caller guarantees they cover (height, round,
// hash). It is a third file, not a journalEntry field, for the same reason the
// prevote is: a POL is evidence a future leader verifies vote-by-vote, not a
// value commitment this node itself signed.
func (j *VoteJournal) SavePOL(height uint64, round uint32, hash [32]byte, votes []*Vote) error {
	return j.savePOL(height, round, hash, votes, nil)
}

// savePOL writes the quorum and its proposal together before precommit. A
// restart between those phases can restore the body without the vote record.
func (j *VoteJournal) savePOL(height uint64, round uint32, hash [32]byte, votes []*Vote, proposal *types.Block) error {
	if j == nil {
		return nil
	}
	j.mu.Lock()
	defer j.mu.Unlock()
	if len(votes) == 0 {
		return fmt.Errorf("vote journal: refusing to persist an empty POL")
	}
	e := &certEntry{Height: height, Round: round, BlockHash: hex.EncodeToString(hash[:]), Votes: votes, Proposal: proposal}
	b, err := json.Marshal(e)
	if err != nil {
		return err
	}
	if len(votes) > maxPOLVotes || len(b) > maxPOLFileBytes {
		return fmt.Errorf("vote journal: POL exceeds persisted size limits")
	}
	if err := persist.WriteFileAtomic(j.polPath(), b, 0o600); err != nil {
		return err
	}
	j.cert = e
	return nil
}

// LoadPOL returns the persisted POL certificate, or ok=false. The votes are
// returned exactly as persisted; the caller must re-verify them against the
// live validator set, because the journal holds no public keys.
func (j *VoteJournal) LoadPOL() (height uint64, round uint32, hash [32]byte, votes []*Vote, ok bool) {
	height, round, hash, votes, _, ok = j.loadPOLWithProposal()
	return
}

func (j *VoteJournal) loadPOLWithProposal() (height uint64, round uint32, hash [32]byte, votes []*Vote, proposal *types.Block, ok bool) {
	if j == nil {
		return 0, 0, [32]byte{}, nil, nil, false
	}
	j.mu.Lock()
	defer j.mu.Unlock()
	if j.cert == nil {
		return 0, 0, [32]byte{}, nil, nil, false
	}
	b, _ := hex.DecodeString(j.cert.BlockHash)
	var h [32]byte
	copy(h[:], b)
	return j.cert.Height, j.cert.Round, h, j.cert.Votes, j.cert.Proposal, true
}

// loadPOL reads the POL certificate back. A missing or empty file is a no-op;
// a corrupt one is an error. It is structural validation only (byte-limit,
// hash format, vote count, and that every vote is a prevote for this
// certificate's height/round/hash): signature verification happens in the
// engine, which holds the validator keys.
func (j *VoteJournal) loadPOL() error {
	b, err := os.ReadFile(j.polPath())
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("vote journal pol: %w", err)
	}
	if len(b) == 0 {
		return nil
	}
	if len(b) > maxPOLFileBytes {
		return fmt.Errorf("vote journal pol %s is corrupt: %d bytes", j.polPath(), len(b))
	}
	var e certEntry
	if err := json.Unmarshal(b, &e); err != nil {
		return fmt.Errorf("vote journal pol %s is corrupt: %w", j.polPath(), err)
	}
	if _, err := hex.DecodeString(e.BlockHash); err != nil || len(e.BlockHash) != 64 {
		return fmt.Errorf("vote journal pol %s is corrupt: bad block hash", j.polPath())
	}
	if len(e.Votes) == 0 || len(e.Votes) > maxPOLVotes {
		return fmt.Errorf("vote journal pol %s is corrupt: %d votes", j.polPath(), len(e.Votes))
	}
	raw, _ := hex.DecodeString(e.BlockHash)
	var h [32]byte
	copy(h[:], raw)
	for _, v := range e.Votes {
		if v == nil || v.Kind != types.VoteKindPrevote ||
			v.Height != e.Height || v.Round != e.Round || v.BlockHash != h {
			return fmt.Errorf("vote journal pol %s is corrupt: a vote does not match the certificate", j.polPath())
		}
	}
	j.cert = &e
	return nil
}

// loadPrevote reads the prevote record back. A missing or empty file is a
// no-op; a corrupt one is an error, for the same reason the journal itself is.
func (j *VoteJournal) loadPrevote() error {
	b, err := os.ReadFile(j.prevotePath())
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("vote journal prevote: %w", err)
	}
	if len(b) == 0 {
		return nil
	}
	var e prevoteEntry
	if err := json.Unmarshal(b, &e); err != nil {
		return fmt.Errorf("vote journal prevote %s is corrupt: %w", j.prevotePath(), err)
	}
	if _, err := hex.DecodeString(e.BlockHash); err != nil || len(e.BlockHash) != 64 {
		return fmt.Errorf("vote journal prevote %s is corrupt: bad block hash", j.prevotePath())
	}
	j.lastPrevote = &e
	return nil
}

// Clear removes the durable vote lock, backing up the file first.
//
// Operators use this after a split vote-lock stall once the peer mesh is
// healthy — never as a substitute for fixing connectivity. Clearing while a
// prior vote may still form a QC with other nodes can produce conflicting
// certificates; coordinate the clear across every conflicting validator and
// bounce them together.
//
// backupPath is the renamed journal (empty when there was nothing on disk).
func (j *VoteJournal) Clear() (backupPath string, err error) {
	j.mu.Lock()
	defer j.mu.Unlock()
	return j.clearLocked(0, false)
}

// ClearIfHeight clears only when the newest journal record is at height h.
// If the journal is empty, it is a no-op. If it holds a different height,
// it returns an error and leaves the file untouched — so an operator who
// mistypes the stalled height cannot wipe a live lock by accident.
func (j *VoteJournal) ClearIfHeight(h uint64) (backupPath string, err error) {
	j.mu.Lock()
	defer j.mu.Unlock()
	return j.clearLocked(h, true)
}

func (j *VoteJournal) clearLocked(h uint64, requireHeight bool) (string, error) {
	if requireHeight {
		var newest uint64
		if j.last != nil {
			newest = j.last.Height
		}
		if j.lastPrevote != nil {
			newest = max(newest, j.lastPrevote.Height)
		}
		if j.cert != nil {
			newest = max(newest, j.cert.Height)
		}
		if (j.last != nil || j.lastPrevote != nil || j.cert != nil) && newest != h {
			return "", fmt.Errorf("vote journal clear: journal is at height %d, not %d — refusing to clear", newest, h)
		}
	}
	if j.last == nil {
		// Still remove a stray empty/corrupt-looking file if present, plus the
		// sidecars (prevote, POL) so a clear leaves no lock state behind.
		if err := os.Remove(j.path); err != nil && !errors.Is(err, os.ErrNotExist) {
			return "", fmt.Errorf("vote journal clear: %w", err)
		}
		j.clearPrevoteLocked()
		j.clearPOLLocked()
		return "", nil
	}
	backup := fmt.Sprintf("%s.bak-%d", j.path, time.Now().Unix())
	if err := os.Rename(j.path, backup); err != nil {
		if errors.Is(err, os.ErrNotExist) {
			j.last = nil
			j.removeProposalFile()
			return "", nil
		}
		return "", fmt.Errorf("vote journal clear: backup: %w", err)
	}
	if err := persist.SyncDir(filepath.Dir(j.path)); err != nil {
		return "", fmt.Errorf("vote journal clear: sync dir: %w", err)
	}
	j.last = nil
	j.removeProposalFile()
	return backup, nil
}

func (j *VoteJournal) proposalPath() string { return j.path + ".proposal" }

// SaveProposal persists the block body this validator locked onto, so a
// restart (or a round timeout that dropped the in-memory proposal) can
// rebroadcast the SAME hash instead of minting a conflicting one.
// StageProposal durably writes the body of the block this node is about to
// lock on, under its own hash and BEFORE the lock is recorded, so a lock found
// after a crash always has its body. It never touches the current lock's
// body: if the lock is then refused, the staged copy is dropped and nothing
// else changed. LoadProposal falls back to the staged copy of the locked hash.
func (j *VoteJournal) StageProposal(b *types.Block) error {
	if j == nil || b == nil {
		return nil
	}
	raw, err := json.Marshal(b)
	if err != nil {
		return err
	}
	return persist.WriteFileAtomic(j.stagedPath(hex.EncodeToString(b.Hash[:])), raw, 0o600)
}

// DropStaged removes the staged body for hash, once it was promoted by
// SaveProposal or its lock was refused.
func (j *VoteJournal) DropStaged(hash [32]byte) {
	if j != nil {
		_ = os.Remove(j.stagedPath(hex.EncodeToString(hash[:])))
	}
}

func (j *VoteJournal) stagedPath(hashHex string) string { return j.proposalPath() + "." + hashHex }

func (j *VoteJournal) SaveProposal(b *types.Block) error {
	if j == nil || b == nil {
		return nil
	}
	j.mu.Lock()
	defer j.mu.Unlock()
	if j.last == nil || j.last.BlockHash != hex.EncodeToString(b.Hash[:]) {
		return fmt.Errorf("vote journal: refusing to save proposal that does not match the locked hash")
	}
	raw, err := json.Marshal(b)
	if err != nil {
		return err
	}
	return persist.WriteFileAtomic(j.proposalPath(), raw, 0o600)
}

// LoadProposal returns the persisted locked block when it matches Last().
func (j *VoteJournal) LoadProposal() (*types.Block, bool) {
	if j == nil {
		return nil, false
	}
	j.mu.Lock()
	defer j.mu.Unlock()
	if j.last == nil {
		return nil, false
	}
	for _, path := range []string{j.proposalPath(), j.stagedPath(j.last.BlockHash)} {
		raw, err := os.ReadFile(path)
		if err != nil {
			continue
		}
		var b types.Block
		if json.Unmarshal(raw, &b) == nil && hex.EncodeToString(b.Hash[:]) == j.last.BlockHash {
			return &b, true
		}
	}
	return nil, false
}

func (j *VoteJournal) removeProposalFile() {
	_ = os.Remove(j.proposalPath())
	_ = os.Remove(j.proposalPath() + ".tmp")
	j.clearPrevoteLocked()
	j.clearPOLLocked()
}

// clearPrevoteLocked drops the in-memory and on-disk prevote record. Caller
// holds j.mu.
func (j *VoteJournal) clearPrevoteLocked() {
	_ = os.Remove(j.prevotePath())
	_ = os.Remove(j.prevotePath() + ".tmp")
	j.lastPrevote = nil
}

// clearPOLLocked drops the in-memory and on-disk POL certificate. Caller holds
// j.mu.
func (j *VoteJournal) clearPOLLocked() {
	_ = os.Remove(j.polPath())
	_ = os.Remove(j.polPath() + ".tmp")
	j.cert = nil
}

// CheckAuthority refuses a journal whose value lock above an authority
// amendment's checkpoint is for a block, or a proof-of-lock, that the
// replacement set did not produce. authorized(height, addr) is the
// amendment's rule: true when addr may seal and vote at height.
//
// The journal records no signer. A data directory copied from the retired
// validator to the replacement one (the simplest way to give the replacement
// the chain up to H) carries the retired validator's journal, and with it a
// lock at H+1 on a block the retired key proposed but did not commit. The
// replacement would restore that lock as its own, rebroadcast a block no
// node accepts and stall, or, on two-phase chains, vote for it. A journal the
// replacement wrote itself only ever locks blocks the replacement set sealed.
func (j *VoteJournal) CheckAuthority(checkpoint uint64, keyAt func(height uint64, addr qcrypto.Address) []byte) error {
	if j == nil || keyAt == nil {
		return nil
	}
	refuse := func(h uint64, what string) error {
		return fmt.Errorf("vote journal %s holds a lock at height %d, above the authority checkpoint %d, %s: "+
			"it was written under another validator key (a data directory copied from the retired validator?). "+
			"Start once with --clear-vote-journal-at-height %d if this validator never signed at that height",
			j.path, h, checkpoint, what, h)
	}
	// A body is trusted only when its hash binds its header and the
	// replacement key for its producer signed it.
	sealed := func(h uint64, b *types.Block) bool {
		key := keyAt(h, b.Header.ValidatorAddr)
		return len(key) > 0 && b.Validate() == nil && b.VerifySignature(key) == nil
	}
	// A lock without its body is left alone: an honest node stopped between
	// writing the lock and the body has one, and the engine holds on it until
	// the body arrives from peers.
	if h, _, hash, ok := j.Last(); ok && h > checkpoint {
		if body, has := j.LoadProposal(); has && body.Header.Height == h && body.Hash == hash && !sealed(h, body) {
			return refuse(h, fmt.Sprintf("on a block not sealed by the replacement set (producer %s)", body.Header.ValidatorAddr))
		}
	}
	if h, _, hash, votes, body, ok := j.loadPOLWithProposal(); ok && h > checkpoint {
		if body != nil && body.Hash == hash && !sealed(h, body) {
			return refuse(h, fmt.Sprintf("with a proof-of-lock for a block not sealed by the replacement set (producer %s)", body.Header.ValidatorAddr))
		}
		for _, v := range votes {
			if v == nil {
				continue
			}
			if key := keyAt(h, v.ValidatorAddr); len(key) == 0 || v.Verify(key) != nil {
				return refuse(h, fmt.Sprintf("with a proof-of-lock vote from %s", v.ValidatorAddr))
			}
		}
	}
	return nil
}
