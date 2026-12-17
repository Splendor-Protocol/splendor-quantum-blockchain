package block

import (
	"encoding/json"
	"errors"
	"fmt"

	"github.com/rs/zerolog/log"

	"github.com/splendor-protocol/splendor-quantum-blockchain/core/authority"
	qcrypto "github.com/splendor-protocol/splendor-quantum-blockchain/core/crypto"
	"github.com/splendor-protocol/splendor-quantum-blockchain/core/forks"
	"github.com/splendor-protocol/splendor-quantum-blockchain/core/types"
	"github.com/splendor-protocol/splendor-quantum-blockchain/vm"
)

// AuthorityResolver selects the amendment for a genesis hash the executor has
// just learned (authority.Resolve over the compiled records).
type AuthorityResolver func(genesis [32]byte) (*authority.Amendment, error)

// authorityState is immutable once published. amendment is the record in force
// (nil = historical rules only); err is a configuration fault, under which
// every block is refused until restart; bound is true once the amendment has
// been checked against this node's own genesis hash. Until then a record
// selected by the genesis validator key already applies, the safe direction.
type authorityState struct {
	amendment *authority.Amendment
	err       error
	bound     bool
	resolve   AuthorityResolver
}

// WithAuthority installs the validator authority amendment for this chain, or
// nil for none, plus a resolver for a genesis hash learned after start-up.
func (e *Executor) WithAuthority(a *authority.Amendment, resolve AuthorityResolver) error {
	if err := checkAuthoritySchedule(a, e.schedule()); err != nil {
		return err
	}
	e.authority.Store(&authorityState{amendment: a, resolve: resolve})
	_, err := e.Authority() // binds now when the genesis hash is known
	return err
}

// checkAuthoritySchedule refuses an amendment whose replacement set could never
// seal: every block above H carries a certificate, so multi_validator must be
// in force from H+1. A joiner may have no schedule yet; see
// RecheckAuthorityChain.
func checkAuthoritySchedule(a *authority.Amendment, sched forks.Schedule) error {
	if a == nil || sched == nil || sched.Active(forks.MultiValidator, a.Height+1) {
		return nil
	}
	return fmt.Errorf("authority amendment %s needs %s in force at height %d: the replacement set seals every block above %d through BFT",
		a.Network, forks.MultiValidator, a.Height+1, a.Height)
}

// checkAuthorityGenesisValidator compares the record's retired address with
// the signer of the stored block 0, which the genesis hash authenticates. A
// record naming the wrong address would leave the real genesis key its
// powers. Nodes without block 0 (snapshot joiners) cannot check it here.
func (e *Executor) checkAuthorityGenesisValidator(a *authority.Amendment) error {
	g, err := e.GetBlockByHeight(0)
	if err != nil || g == nil || g.Header.ValidatorAddr == a.GenesisValidator {
		return nil
	}
	return fmt.Errorf("authority amendment %s retires %s, but block 0 of this chain was sealed by %s",
		a.Network, a.GenesisValidator, g.Header.ValidatorAddr)
}

// RecheckAuthorityChain re-judges the amendment against a genesis document
// adopted after start-up: its chain id, and the fork schedule it installed. A
// mismatch is latched: block apply stops and the node shuts down.
func (e *Executor) RecheckAuthorityChain(chainID string) error {
	a, err := e.Authority()
	if err != nil || a == nil {
		return err
	}
	if a.ChainID != chainID {
		err = fmt.Errorf("authority amendment %s is for chain %q, the genesis document names %q", a.Network, a.ChainID, chainID)
	} else {
		err = checkAuthoritySchedule(a, e.schedule())
	}
	if err != nil {
		e.authority.Store(&authorityState{amendment: a, err: err})
	}
	return err
}

// Authority returns the amendment in force, or nil, binding it to this node's
// genesis hash the first time that hash is known. A non-nil error means the
// node is misconfigured and must not apply blocks.
func (e *Executor) Authority() (*authority.Amendment, error) {
	st := e.authority.Load()
	if st == nil {
		return nil, nil
	}
	if st.bound || st.err != nil {
		return st.amendment, st.err
	}
	g, known := e.GenesisHash()
	if !known {
		return st.amendment, nil
	}
	next := &authorityState{amendment: st.amendment, bound: true}
	if next.amendment == nil && st.resolve != nil {
		next.amendment, next.err = st.resolve(g)
	}
	if a := next.amendment; a != nil && next.err == nil {
		if a.GenesisHash != g {
			next.err = fmt.Errorf("authority amendment %s is for genesis %x, this node's chain is %x: refusing every block",
				a.Network, a.GenesisHash[:8], g[:8])
		} else if next.err = checkAuthoritySchedule(a, e.schedule()); next.err == nil {
			next.err = e.checkAuthorityGenesisValidator(a)
		}
	}
	if !e.authority.CompareAndSwap(st, next) {
		return e.Authority()
	}
	if next.err != nil {
		log.Error().Err(next.err).Msg("validator authority amendment: refusing to apply blocks")
	} else if next.amendment != nil && st.amendment == nil {
		log.Info().Str("network", next.amendment.Network).Uint64("checkpoint", next.amendment.Height).
			Msg("Validator authority amendment installed on learning the genesis hash")
	}
	return next.amendment, next.err
}

// governingAuthority returns the amendment and whether it decides who may
// seal height.
func (e *Executor) governingAuthority(height uint64) (*authority.Amendment, bool, error) {
	a, err := e.Authority()
	return a, a.Governs(height), err
}

// ProducerKeyAt is the one producer rule for every ingress that authenticates
// a block, proposal, vote or round-change before the executor. governed=false
// means the amendment has nothing to say about height and the caller keeps its
// historical rule. governed=true with a nil key means addr may not seal, vote
// or certify at height; a configuration fault answers that for every height,
// because the node cannot tell where the historical rules end.
func (e *Executor) ProducerKeyAt(height uint64, addr qcrypto.Address) (key []byte, governed bool) {
	a, governed, err := e.governingAuthority(height)
	if err != nil || !governed {
		return nil, err != nil
	}
	return a.Key(addr), true
}

// SetAdmissionRules fills in who may approve and revoke validators at
// ctx.Height when the amendment governs it; see vm.ModuleContext. The executor
// and the mempool preflight both use it, so they cannot disagree.
func (e *Executor) SetAdmissionRules(ctx *vm.ModuleContext) error {
	a, governed, err := e.governingAuthority(ctx.Height)
	if err != nil || !governed {
		return err
	}
	ctx.RetiredValidator = a.GenesisValidator
	for _, m := range a.Members() {
		ctx.Admitters = append(ctx.Admitters, m.Address)
	}
	return nil
}

// verifyAuthorityBlock is verifyProducerAndQC for a height the amendment
// governs. The registry is not consulted: an empty, small, stale or
// unreadable registry can neither shrink the replacement set nor bring the
// retired key back. A certificate is required of every committed block,
// including from a one-member set.
func (e *Executor) verifyAuthorityBlock(b *types.Block, a *authority.Amendment, requireQC bool) (int, error) {
	h := b.Header.Height
	if b.Header.ChainID != a.ChainID {
		return 0, fmt.Errorf("authority amendment %s is for chain %q, block %d names %q", a.Network, a.ChainID, h, b.Header.ChainID)
	}
	if h == a.Height+1 && b.Header.PrevHash != a.BlockHash {
		return 0, fmt.Errorf("authority amendment %s: block %d must extend the pinned block %x at height %d, it names %x",
			a.Network, h, a.BlockHash[:8], a.Height, b.Header.PrevHash[:8])
	}
	if err := b.Validate(); err != nil {
		return 0, err
	}
	key := a.Key(b.Header.ValidatorAddr)
	if len(key) == 0 {
		what := "is not in the replacement validator set"
		if b.Header.ValidatorAddr == a.GenesisValidator {
			what = "is the retired genesis validator"
		}
		return 0, fmt.Errorf("authority amendment %s: producer %s %s at height %d (the set seals every block above %d)",
			a.Network, b.Header.ValidatorAddr, what, h, a.Height)
	}
	if err := b.VerifySignature(key); err != nil {
		return 0, err
	}
	hasCert := len(b.Header.QCRoot) > 0 || len(b.Votes) > 0
	if !requireQC && !hasCert {
		return 0, nil // a proposal: its certificate does not exist yet
	}
	if len(b.Header.QCRoot) == 0 || len(b.Votes) == 0 {
		return 0, fmt.Errorf("authority amendment %s: block %d requires a quorum certificate", a.Network, h)
	}
	// The set has no history to stay compatible with, so its certificates are
	// always judged strictly (one round, one vote kind, well-formed votes).
	strict := cloneSchedule(e.schedule())
	strict[forks.QCRoundV1] = 1
	need := a.Quorum()
	if err := verifyCertificateVotes(b, a.Keys(), need, strict); err != nil {
		return 0, fmt.Errorf("authority amendment %s: %w", a.Network, err)
	}
	return need, nil
}

// checkAuthorityCheckpoint holds blocks to the record before anything is
// stored: block 0 is the record's genesis sealed by the retired key, block 1
// names it, block H is the pinned block, and H+1 is applied or built only on
// the complete pinned state at H.
func (e *Executor) checkAuthorityCheckpoint(b *types.Block) error {
	a, err := e.Authority()
	if err != nil {
		return err
	}
	if a == nil {
		return nil
	}
	switch h := b.Header.Height; {
	case h == 0:
		computed, err := b.ComputeHash()
		if err != nil {
			return fmt.Errorf("hash genesis block: %w", err)
		}
		if computed != a.GenesisHash || b.Hash != a.GenesisHash || b.Header.ValidatorAddr != a.GenesisValidator {
			return fmt.Errorf("authority amendment %s: block 0 (hash %x, sealed by %s) is not this network's genesis (%x, sealed by %s)",
				a.Network, computed[:8], b.Header.ValidatorAddr, a.GenesisHash[:8], a.GenesisValidator)
		}
	case h == 1 && b.Header.PrevHash != a.GenesisHash:
		return fmt.Errorf("authority amendment %s: block 1 names parent %x, this network's genesis is %x",
			a.Network, b.Header.PrevHash[:8], a.GenesisHash[:8])
	case h == a.Height:
		return e.checkpointVerdict(a, b)
	case h == a.Height+1:
		return e.requireCheckpointState(a)
	}
	return nil
}

// requireCheckpointState refuses block H+1 unless the committed state is the
// complete pinned state at H: an interrupted checkpoint import stores block H
// before all its leaves, and H+1 sealed on that is one every other node refuses.
func (e *Executor) requireCheckpointState(a *authority.Amendment) error {
	view := e.state.CommittedView()
	if !view.HeightKnown || view.Height != a.Height || view.Root != a.StateRoot {
		return fmt.Errorf("authority amendment %s: block %d needs the complete pinned state at %d (state root %x); "+
			"committed state is at height %d (known=%v) with root %x",
			a.Network, a.Height+1, a.Height, a.StateRoot[:8], view.Height, view.HeightKnown, view.Root[:8])
	}
	return nil
}

// ErrSnapshotOutsideCheckpoint refuses a state snapshot on an amended chain
// that is not the pinned checkpoint. Peers serve their live head, so retrying
// cannot help: the node must import the checkpoint archive.
var ErrSnapshotOutsideCheckpoint = errors.New("state snapshot is not the pinned authority checkpoint")

// ErrSnapshotBelowCheckpoint refuses a state snapshot of a head below the
// checkpoint. Unlike the one above it is worth a retry with a new download: the
// peer may have reached the checkpoint by then.
var ErrSnapshotBelowCheckpoint = errors.New("state snapshot is below the authority checkpoint")

// checkSnapshotAuthority admits a state snapshot on an amended chain only at
// the pinned checkpoint: a head below it rests on the retired key alone, and
// above it the node must verify every block and certificate itself.
func (e *Executor) checkSnapshotAuthority(b *types.Block) error {
	a, err := e.Authority()
	if err != nil {
		return err
	}
	if a == nil {
		return nil
	}
	if b.Header.Height < a.Height {
		return fmt.Errorf("%w: amendment %s, snapshot at %d, checkpoint %d", ErrSnapshotBelowCheckpoint, a.Network, b.Header.Height, a.Height)
	}
	if err := e.checkpointVerdict(a, b); err != nil {
		return fmt.Errorf("%w: a state snapshot is accepted only at the pinned checkpoint; "+
			"import the checkpoint archive exported at height %d and sync forward from it: %v",
			ErrSnapshotOutsideCheckpoint, a.Height, err)
	}
	return nil
}

// checkpointVerdict is the one checkpoint check, used on apply, crash replay,
// start-up and snapshot import or recovery: b is block H, with the pinned hash,
// state root and certificate (which the block hash does not cover).
func (e *Executor) checkpointVerdict(a *authority.Amendment, b *types.Block) error {
	if err := b.Validate(); err != nil {
		return fmt.Errorf("authority amendment %s: checkpoint block %d: %w", a.Network, b.Header.Height, err)
	}
	if b.Header.Height != a.Height || b.Hash != a.BlockHash || b.Header.StateRoot != a.StateRoot {
		return fmt.Errorf("authority amendment %s: block %d (hash %x, state root %x) is not the pinned checkpoint %d (hash %x, state root %x)",
			a.Network, b.Header.Height, b.Hash[:8], b.Header.StateRoot[:8], a.Height, a.BlockHash[:8], a.StateRoot[:8])
	}
	// The proof archive import uses. A block that carries no producer key is
	// judged under the key this node knows for that address.
	sealed := *b
	if len(sealed.ValidatorPubKey) == 0 {
		sealed.ValidatorPubKey = e.knownProducerKey(b.Header.ValidatorAddr)
	}
	if err := verifyCheckpointProof(&sealed, a.VotesHash); err != nil {
		return fmt.Errorf("authority amendment %s: block %d is not the pinned checkpoint: %w", a.Network, b.Header.Height, err)
	}
	return nil
}

// knownProducerKey is the key this node knows for addr without trusting a
// block: block 0's (or the configured genesis key) when addr sealed block 0,
// otherwise addr's committed registry entry. Callers may hold e.mu.
func (e *Executor) knownProducerKey(addr qcrypto.Address) []byte {
	if gk := e.genesisProducerKey(); len(gk) > 0 {
		if pub, err := qcrypto.PublicKeyFromBytes(gk); err == nil && qcrypto.DeriveAddress(pub) == addr {
			return gk
		}
	}
	rec, err := vm.NewStakingContract(e.state, vm.DeployStaking(nil)).CommittedView().GetValidator(addr)
	if err != nil || rec == nil {
		return nil
	}
	return rec.PublicKey
}

// ErrAuthorityCheckpoint marks a database that cannot prove the pinned
// checkpoint. The node must not start on it.
var ErrAuthorityCheckpoint = errors.New("authority checkpoint not proven")

// keyAuthorityVerified records how far above the checkpoint every stored block
// has been verified under the amendment it names: applied by ExecuteBlock
// (written in the same batch as the block) or checked at start-up. It lets a
// restart skip those without trusting blocks some other binary stored.
const keyAuthorityVerified = "authority-verified"

type authorityVerified struct {
	Fingerprint [32]byte `json:"fingerprint"`
	Height      uint64   `json:"height"`
	Hash        [32]byte `json:"hash"`
}

func verifiedRecord(a *authority.Amendment, height uint64, hash [32]byte) []byte {
	data, _ := json.Marshal(authorityVerified{Fingerprint: a.Fingerprint(), Height: height, Hash: hash}) // plain values: cannot fail
	return data
}

func (e *Executor) readAuthorityVerified(a *authority.Amendment) (authorityVerified, bool) {
	data, err := e.chainDB.Get([]byte(keyAuthorityVerified), nil)
	if err != nil {
		return authorityVerified{}, false
	}
	var v authorityVerified
	if json.Unmarshal(data, &v) != nil || v.Fingerprint != a.Fingerprint() || v.Height <= a.Height {
		return authorityVerified{}, false
	}
	return v, true
}

// authorityVerifiedAfter is the record to store with block b, which was just
// verified under the amendment: only when b extends a verified prefix, so the
// record never covers a block nobody checked.
func (e *Executor) authorityVerifiedAfter(b *types.Block) []byte {
	a, governed, err := e.governingAuthority(b.Header.Height)
	if err != nil || !governed {
		return nil
	}
	if b.Header.Height != a.Height+1 {
		prev, ok := e.readAuthorityVerified(a)
		if !ok || prev.Height != b.Header.Height-1 || prev.Hash != b.Header.PrevHash {
			return nil
		}
	}
	return verifiedRecord(a, b.Header.Height, b.Hash)
}

// VerifyAuthorityCheckpoint is the start-up proof: when the head is at or
// above H, block H and the head match the pin, and every stored block above H
// links to its parent and carries a replacement-set certificate (blocks this
// binary already verified, per keyAuthorityVerified, are skipped). Call it
// after ReconcileState and before the node serves or seals.
func (e *Executor) VerifyAuthorityCheckpoint() error {
	e.mu.Lock()
	defer e.mu.Unlock()
	a, err := e.Authority()
	if err != nil {
		return err
	}
	if a == nil || e.HasIncompleteSnapshotImport() {
		return nil
	}
	head, err := e.readChainHead()
	if err != nil {
		return fmt.Errorf("authority checkpoint: read chain head: %w", err)
	}
	if head.Hash == "" || head.Height < a.Height {
		return nil
	}
	fail := func(format string, args ...any) error {
		return fmt.Errorf("%w: amendment %s, checkpoint %d, head %d: %s",
			ErrAuthorityCheckpoint, a.Network, a.Height, head.Height, fmt.Sprintf(format, args...))
	}
	pinned, err := e.GetBlockByHeight(a.Height)
	if err != nil {
		return fail("this database holds no block at the checkpoint height (%v); rebuild it from the checkpoint archive", err)
	}
	if err := e.checkpointVerdict(a, pinned); err != nil {
		return fail("%v; rebuild this node from the checkpoint archive", err)
	}
	if committed := e.state.CommittedView(); committed.HeightKnown && committed.Height == a.Height && committed.Root != a.StateRoot {
		return fail("committed state at the checkpoint has root %x, the pin is %x", committed.Root[:8], a.StateRoot[:8])
	}
	from, prevHash := a.Height+1, a.BlockHash
	if v, ok := e.readAuthorityVerified(a); ok && v.Height <= head.Height {
		if b, err := e.GetBlockByHeight(v.Height); err == nil && b.Hash == v.Hash {
			from, prevHash = v.Height+1, v.Hash
		}
	}
	for h := from; h <= head.Height; h++ {
		b, err := e.GetBlockByHeight(h)
		if err != nil {
			return fail("cannot read stored block %d: %v", h, err)
		}
		if b.Header.Height != h || b.Header.PrevHash != prevHash {
			return fail("stored block %d does not extend the verified chain below it", h)
		}
		if _, err := e.verifyAuthorityBlock(b, a, true); err != nil {
			return fail("stored block %d was not sealed and certified by the replacement set (%v). "+
				"This database applied blocks past the checkpoint under the old rules; rebuild it from the checkpoint archive", h, err)
		}
		prevHash = b.Hash
	}
	if fmt.Sprintf("%x", prevHash[:]) != head.Hash {
		return fail("the block indexed at the head height is not the recorded head")
	}
	if err := e.chainDB.Put([]byte(keyAuthorityVerified), verifiedRecord(a, head.Height, prevHash), nil); err != nil {
		return fmt.Errorf("authority checkpoint: record verified head: %w", err)
	}
	if from <= head.Height {
		log.Info().Uint64("from", from).Uint64("to", head.Height).
			Msg("authority checkpoint: verified stored blocks above the checkpoint")
	}
	return nil
}
