package block

import (
	"bytes"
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
// just learned. It is consulted at most once, when the genesis hash first
// becomes known; cmd/node wires it to authority.Resolve over the compiled
// records.
type AuthorityResolver func(genesis [32]byte) (*authority.Amendment, error)

// authorityState is immutable once published.
//
//   - amendment is the record in force (nil = historical rules only).
//   - err is a configuration fault: every block is refused until restart.
//   - bound is true once the amendment has been checked against this node's
//     own genesis hash. Before that, a record selected by the genesis
//     validator key is already applied (the safe direction), and is checked
//     as soon as the genesis hash is known.
type authorityState struct {
	amendment *authority.Amendment
	err       error
	bound     bool
	resolve   AuthorityResolver
}

// WithAuthority installs the validator authority amendment for this chain, or
// nil for none, plus a resolver for a genesis hash learned after start-up.
//
// It refuses an amendment whose replacement set could never seal a block: the
// set is BFT-only (every block above H carries a certificate), so
// multi_validator must be in force from H+1.
func (e *Executor) WithAuthority(a *authority.Amendment, resolve AuthorityResolver) error {
	if a != nil {
		if err := checkAuthoritySchedule(a, e.schedule()); err != nil {
			return err
		}
	}
	st := &authorityState{amendment: a, resolve: resolve}
	if g, ok := e.GenesisHash(); ok {
		st.bound = true
		if a != nil && a.GenesisHash != g {
			return fmt.Errorf("authority amendment %s is for genesis %x, this node's chain is %x",
				a.Network, a.GenesisHash[:8], g[:8])
		}
		if a == nil && resolve != nil {
			resolved, err := resolve(g)
			if err != nil {
				return err
			}
			if resolved != nil {
				if err := checkAuthoritySchedule(resolved, e.schedule()); err != nil {
					return err
				}
			}
			st.amendment = resolved
		}
	}
	if err := e.checkAuthorityGenesisValidator(st.amendment); err != nil {
		return err
	}
	e.authority.Store(st)
	if st.amendment != nil {
		log.Info().Str("network", st.amendment.Network).Uint64("checkpoint", st.amendment.Height).Bool("genesis_confirmed", st.bound).
			Msg("Validator authority amendment installed")
	}
	return nil
}

// checkAuthoritySchedule is skipped while no schedule is installed (a joiner
// whose genesis document arrives from a peer); SetForks does not revisit it,
// but such a schedule can only make the replacement set unable to seal, never
// let anyone else seal.
func checkAuthoritySchedule(a *authority.Amendment, sched forks.Schedule) error {
	if sched == nil {
		return nil
	}
	if !sched.Active(forks.MultiValidator, a.Height+1) {
		return fmt.Errorf("authority amendment %s needs %s in force at height %d: the replacement set seals every block above %d through BFT",
			a.Network, forks.MultiValidator, a.Height+1, a.Height)
	}
	return nil
}

// checkAuthorityGenesisValidator compares the record's retired address with
// the signer of the stored block 0, which the genesis hash authenticates. A
// record naming the wrong address would leave the real genesis key its
// powers. Nodes without block 0 (snapshot joiners) cannot check it here.
func (e *Executor) checkAuthorityGenesisValidator(a *authority.Amendment) error {
	if a == nil {
		return nil
	}
	g, err := e.GetBlockByHeight(0)
	if err != nil || g == nil {
		return nil
	}
	if g.Header.ValidatorAddr != a.GenesisValidator {
		return fmt.Errorf("authority amendment %s retires %s, but block 0 of this chain was sealed by %s",
			a.Network, a.GenesisValidator, g.Header.ValidatorAddr)
	}
	return nil
}

// recheckAuthority re-judges the amendment after the fork schedule changed
// (a joiner learns it from a peer's genesis document after start-up). A
// schedule under which the replacement set could not seal halts block apply.
func (e *Executor) recheckAuthority() {
	st := e.authority.Load()
	if st == nil || st.amendment == nil || st.err != nil {
		return
	}
	if err := checkAuthoritySchedule(st.amendment, e.schedule()); err != nil {
		next := *st
		next.err = err
		e.authority.CompareAndSwap(st, &next)
		log.Error().Err(err).Msg("validator authority amendment: refusing to apply blocks")
	}
}

// CheckAuthorityChain reports an error when an amendment is in force for a
// chain other than chainID, or the node cannot apply blocks under it. The
// node calls it when it adopts a genesis document after start-up.
func (e *Executor) CheckAuthorityChain(chainID string) error {
	a, err := e.currentAuthority()
	if err != nil || a == nil {
		return err
	}
	if a.ChainID != chainID {
		err := fmt.Errorf("authority amendment %s is for chain %q, the genesis document names %q", a.Network, a.ChainID, chainID)
		if st := e.authority.Load(); st != nil {
			next := *st
			next.err = err
			e.authority.Store(&next) // latched: block apply stops and the node shuts down
		}
		return err
	}
	return nil
}

// Authority returns the amendment in force, or nil. A non-nil error means the
// node is misconfigured and must not apply blocks.
func (e *Executor) Authority() (*authority.Amendment, error) {
	return e.currentAuthority()
}

// currentAuthority returns the amendment in force, binding it to this node's
// genesis hash the first time that hash is known.
func (e *Executor) currentAuthority() (*authority.Amendment, error) {
	st := e.authority.Load()
	if st != nil && (st.bound || st.err != nil) {
		return st.amendment, st.err
	}
	g, known := e.GenesisHash()
	if !known {
		if st == nil {
			return nil, nil
		}
		return st.amendment, st.err
	}
	next := &authorityState{bound: true}
	if st != nil {
		next.resolve = st.resolve
		next.amendment = st.amendment
	}
	switch {
	case next.amendment != nil:
		if next.amendment.GenesisHash != g {
			next.err = fmt.Errorf("authority amendment %s is for genesis %x, this node's chain is %x: refusing every block",
				next.amendment.Network, next.amendment.GenesisHash[:8], g[:8])
		}
	case next.resolve != nil:
		next.amendment, next.err = next.resolve(g)
		if next.err == nil && next.amendment != nil {
			next.err = checkAuthoritySchedule(next.amendment, e.schedule())
		}
	}
	if next.err == nil {
		next.err = e.checkAuthorityGenesisValidator(next.amendment)
	}
	if !e.authority.CompareAndSwap(st, next) {
		cur := e.authority.Load()
		return cur.amendment, cur.err
	}
	if next.err != nil {
		log.Error().Err(next.err).Msg("validator authority amendment: refusing to apply blocks")
	} else if next.amendment != nil && (st == nil || st.amendment == nil) {
		log.Info().Str("network", next.amendment.Network).Uint64("checkpoint", next.amendment.Height).
			Msg("Validator authority amendment installed on learning the genesis hash")
	}
	return next.amendment, next.err
}

// governingAuthority returns the amendment and whether it decides who may
// seal height. A configuration fault governs every height: the node cannot
// tell where the historical rules end, so it judges nothing.
func (e *Executor) governingAuthority(height uint64) (*authority.Amendment, bool, error) {
	a, err := e.currentAuthority()
	if err != nil {
		return nil, true, err
	}
	return a, a.Governs(height), nil
}

// ProducerKeyAt is the height-aware producer rule for every ingress that
// authenticates a block, proposal, vote or round-change before the executor
// sees it. governed=false means the amendment has nothing to say about height
// and the caller keeps its historical rule. governed=true with a nil key
// means addr may not seal, vote or certify at height.
func (e *Executor) ProducerKeyAt(height uint64, addr qcrypto.Address) (key []byte, governed bool) {
	a, governed, err := e.governingAuthority(height)
	if err != nil {
		return nil, true
	}
	if !governed {
		return nil, false
	}
	return a.Key(addr), true
}

// authorityVoters is the replacement set as registry records, in the order
// the amendment lists them.
func authorityVoters(a *authority.Amendment) []vm.ValidatorRecord {
	members := a.Members()
	out := make([]vm.ValidatorRecord, 0, len(members))
	for _, m := range members {
		out = append(out, vm.ValidatorRecord{Address: m.Address, PublicKey: m.PublicKey, Status: vm.ValidatorActive})
	}
	return out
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
		if a.Retired(b.Header.ValidatorAddr) {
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
	need := a.Quorum()
	if err := verifyCertificateVotesStrict(b, a.Keys(), need, e.schedule(), true); err != nil {
		return 0, fmt.Errorf("authority amendment %s: %w", a.Network, err)
	}
	return need, nil
}

// checkAuthorityCheckpoint holds blocks to the record before anything is
// stored: block 0 is the record's genesis sealed by the retired key, block 1
// names it, block H is the pinned block, and H+1 is applied or built only on
// the complete pinned state at H.
func (e *Executor) checkAuthorityCheckpoint(b *types.Block) error {
	a, err := e.currentAuthority()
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

// requireCheckpointState refuses to build or apply block H+1 unless the
// committed state is the complete pinned state at H. An interrupted
// checkpoint import stores block H before all its leaves; sealing H+1 on that
// would certify a block every complete node refuses.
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
// that is not the pinned checkpoint. No peer serving its live head can offer
// one, so a node that gets it must import the checkpoint archive instead of
// retrying.
var ErrSnapshotOutsideCheckpoint = errors.New("state snapshot is not the pinned authority checkpoint")

// checkSnapshotAuthority admits a state snapshot on an amended chain only at
// the pinned checkpoint. Below it, a snapshot head is authenticated by the
// retired key alone, which no longer proves anything; above it, the node must
// verify every block and certificate from the checkpoint up.
func (e *Executor) checkSnapshotAuthority(b *types.Block) error {
	a, err := e.currentAuthority()
	if err != nil {
		return err
	}
	if a == nil {
		return nil
	}
	if b.Header.Height < a.Height {
		// Peers still below H will reach it; this is worth a retry.
		return fmt.Errorf("authority amendment %s: snapshot at %d is below the checkpoint %d", a.Network, b.Header.Height, a.Height)
	}
	if err := e.checkpointVerdict(a, b); err != nil {
		return fmt.Errorf("%w: a state snapshot is accepted only at the pinned checkpoint; "+
			"import the checkpoint archive exported at height %d and sync forward from it: %v",
			ErrSnapshotOutsideCheckpoint, a.Height, err)
	}
	return nil
}

// checkpointVerdict is the one checkpoint check, used on apply, crash replay,
// start-up and snapshot import or recovery: b is block H, its hash binds its
// header, and its hash, state root and certificate are the pinned ones. The
// certificate sits outside the block hash, so it is pinned separately.
func (e *Executor) checkpointVerdict(a *authority.Amendment, b *types.Block) error {
	if err := b.Validate(); err != nil {
		return fmt.Errorf("authority amendment %s: checkpoint block %d: %w", a.Network, b.Header.Height, err)
	}
	votes := types.ComputeQCRoot(b.Votes)
	if b.Header.Height != a.Height || b.Hash != a.BlockHash || b.Header.StateRoot != a.StateRoot || votes != a.VotesHash {
		return fmt.Errorf("authority amendment %s: block %d (hash %x, state root %x, certificate %x) is not the pinned checkpoint "+
			"%d (hash %x, state root %x, certificate %x)", a.Network, b.Header.Height, b.Hash[:8], b.Header.StateRoot[:8], votes[:8],
			a.Height, a.BlockHash[:8], a.StateRoot[:8], a.VotesHash[:8])
	}
	if len(b.Votes) > 0 && !bytes.Equal(b.Header.QCRoot, votes[:]) {
		return fmt.Errorf("authority amendment %s: block %d is not the pinned checkpoint: its qc_root does not cover its votes", a.Network, b.Header.Height)
	}
	// The producer's seal, under the key the block carries or, when it
	// carries none, the key this node knows for that address (block 0's or
	// the registry's). Either must derive to the producer the pinned header
	// names.
	key := b.ValidatorPubKey
	if len(key) == 0 {
		key = e.knownProducerKey(b.Header.ValidatorAddr)
	}
	pub, err := qcrypto.PublicKeyFromBytes(key)
	if err != nil || qcrypto.DeriveAddress(pub) != b.Header.ValidatorAddr || b.VerifySignature(key) != nil {
		return fmt.Errorf("authority amendment %s: block %d is not the pinned checkpoint: its producer seal does not verify", a.Network, b.Header.Height)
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
// has been verified under the amendment it names: either applied by this
// binary through ExecuteBlock (written in the same batch as the block), or
// checked at start-up. It lets a restart skip blocks already proven without
// trusting blocks some other binary stored.
const keyAuthorityVerified = "authority-verified"

type authorityVerified struct {
	Fingerprint [32]byte `json:"fingerprint"`
	Height      uint64   `json:"height"`
	Hash        [32]byte `json:"hash"`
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

// authorityVerifiedAfter is the record to store with block b, which this
// binary has just verified under the amendment: only when it extends a
// verified prefix (b is H+1, or the record ends at b's parent), so the record
// never covers a block nobody checked.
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
	data, err := json.Marshal(authorityVerified{Fingerprint: a.Fingerprint(), Height: b.Header.Height, Hash: b.Hash})
	if err != nil {
		return nil
	}
	return data
}

// VerifyAuthorityCheckpoint is the start-up proof: when the head is at or
// above H, block H and the head match the pin, and every stored block above H
// links to its parent and carries a replacement-set certificate (blocks this
// binary already verified, per keyAuthorityVerified, are skipped). Call it
// after ReconcileState and before the node serves or seals.
func (e *Executor) VerifyAuthorityCheckpoint() error {
	e.mu.Lock()
	defer e.mu.Unlock()
	a, err := e.currentAuthority()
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
	if head.Height == a.Height {
		if head.Hash != fmt.Sprintf("%x", a.BlockHash[:]) {
			return fail("the recorded head is not the pinned block")
		}
		return nil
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
	data, err := json.Marshal(authorityVerified{Fingerprint: a.Fingerprint(), Height: head.Height, Hash: prevHash})
	if err != nil {
		return err
	}
	if err := e.chainDB.Put([]byte(keyAuthorityVerified), data, nil); err != nil {
		return fmt.Errorf("authority checkpoint: record verified head: %w", err)
	}
	if from <= head.Height {
		log.Info().Uint64("from", from).Uint64("to", head.Height).
			Msg("authority checkpoint: verified stored blocks above the checkpoint")
	}
	return nil
}
