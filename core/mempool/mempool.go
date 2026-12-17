// Package mempool manages the pending transaction pool.
// Transactions are validated before being accepted.
// The AI scheduler in the ai package reads mempool metrics to optimise batching.
package mempool

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"math/big"
	"sort"
	"sync"

	"github.com/rs/zerolog/log"

	qcrypto "github.com/splendor-protocol/splendor-quantum-blockchain/core/crypto"
	"github.com/splendor-protocol/splendor-quantum-blockchain/core/forks"
	"github.com/splendor-protocol/splendor-quantum-blockchain/core/state"
	"github.com/splendor-protocol/splendor-quantum-blockchain/core/types"
	"github.com/splendor-protocol/splendor-quantum-blockchain/vm"
)

const (
	// DefaultMaxSize is the maximum number of pending transactions.
	DefaultMaxSize = 50_000

	// MinFee is the legacy admission floor (1000 units) used before min_fee_v1.
	MinFee = 1000

	// MinFeeV1Amount is 0.001 SPLD (10^15 units). Active when min_fee_v1 is on.
	MinFeeV1Amount int64 = 1_000_000_000_000_000

	// MaxPerAddr caps how many pending transactions a single sender may occupy.
	// The global cap alone lets one funded address fill the entire pool with
	// distinct nonces; this bounds that and limits the signature-verification
	// work an attacker can force per address before admission is refused.
	MaxPerAddr = 64

	// MaxTxDataBytes caps the tx Data (calldata / deploy bytecode / memo). Without
	// it, 50k mempool slots each holding ~512 KiB of Data is ~24 GiB of payload —
	// an OOM vector and multi-GiB candidate blocks. 128 KiB is generous for real
	// calldata and contract code.
	MaxTxDataBytes = types.MaxTxDataBytes

	// MaxTxBytes caps the total serialized size of one transaction (body +
	// signature + public key). A tx whose Data is small can still be heavy if it
	// carries a large embedded public key or signature; this bound keeps the pool
	// memory footprint predictable even under adversarial envelopes.
	MaxTxBytes = 256 * 1024

	// MaxAddrPendingBytes caps the total serialized bytes a single sender may
	// have pending in the pool at once. Without it, one address holding MaxPerAddr
	// slots of MaxTxBytes each can pin ~16 MiB of pool memory — enough to crowd
	// out other senders during congestion.
	MaxAddrPendingBytes = 4 * 1024 * 1024
)

// ErrNonceTooLow: the nonce is below the sender's committed nonce, so the
// transaction can never execute (account nonces only advance). Refused at
// admission rather than left to pin a pool slot until PruneStale. Lives here,
// not in core/types, because core/types is compiled into the pinned signer
// WASM and a new symbol there would change that binary.
var ErrNonceTooLow = errors.New("nonce too low")

// Fee floor multipliers applied as the pool fills. A flat MinFee makes flooding
// cheap: an attacker pays the same 1000 units for the last slot as for the
// first. Raising the floor with occupancy means sustaining congestion costs
// progressively more, while an empty pool stays cheap for ordinary users.
var congestionTiers = []struct {
	loadPercent int
	multiplier  int64
}{
	{90, 32},
	{75, 8},
	{50, 2},
}

// Mempool holds pending transactions ordered by fee (highest first).
type Mempool struct {
	mu        sync.RWMutex
	txs       map[[32]byte]*txEntry          // txHash → entry
	byAddr    map[qcrypto.Address][]*txEntry // addr → sorted by nonce
	addrBytes map[qcrypto.Address]int        // addr → total serialized bytes pending
	maxSize   int
	curSize   int
	state     *state.StateDB
	baseFee   int64
	chain     AuthPolicyChain

	// nonceOf overrides the committed-nonce read Pending makes per sender.
	// Nil outside tests, where it stands in for a state read that fails.
	nonceOf func(qcrypto.Address) (uint64, error)
}

// AuthPolicyChain supplies the node's authenticated chain identity and policy
// schedule. Its implementation can update the schedule as the chain boots.
type AuthPolicyChain interface {
	Forks() forks.Schedule
	GenesisHash() ([32]byte, bool)
	// SetAdmissionRules adds the rules in force at ctx.Height on who may
	// approve and revoke validators, exactly as block execution does.
	SetAdmissionRules(ctx *vm.ModuleContext) error
}

type txEntry struct {
	tx   *types.Transaction
	hash [32]byte
	size int
}

// New creates a new mempool with the given maximum size.
func New(maxSize int, stateDB *state.StateDB) *Mempool {
	if maxSize <= 0 {
		maxSize = DefaultMaxSize
	}
	return &Mempool{
		txs:       make(map[[32]byte]*txEntry),
		byAddr:    make(map[qcrypto.Address][]*txEntry),
		addrBytes: make(map[qcrypto.Address]int),
		maxSize:   maxSize,
		state:     stateDB,
		baseFee:   MinFee,
	}
}

// SetAuthPolicyChain installs the chain context for module transaction admission.
func (m *Mempool) SetAuthPolicyChain(chain AuthPolicyChain) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.chain = chain
}

// SetBaseFee sets the uncongested floor (legacy MinFee or MinFeeV1Amount).
func (m *Mempool) SetBaseFee(v int64) {
	if v <= 0 {
		v = MinFee
	}
	m.mu.Lock()
	m.baseFee = v
	m.mu.Unlock()
}

func (m *Mempool) baseFeeLocked() int64 {
	if m.baseFee <= 0 {
		return MinFee
	}
	return m.baseFee
}

// ValidateEnvelope is the cheap, stateless part of admission: the structural
// checks and the Data size cap. Add runs it first; an ingress that does any
// work on tx.Data before Add (the RPC module-call preflight parses it) must
// run it first too, so an oversized or malformed envelope is refused before
// its payload is ever looked at.
func ValidateEnvelope(tx *types.Transaction) (error, int) {
	if err := tx.Validate(); err != nil {
		return fmt.Errorf("invalid tx: %w", err), 0
	}
	// Bound the tx payload so the pool can't be filled with multi-hundred-KiB txs.
	if len(tx.Data) > MaxTxDataBytes {
		return fmt.Errorf("tx data too large: %d bytes (max %d)", len(tx.Data), MaxTxDataBytes), 0
	}
	// Bound the total serialized size: signature (3309 bytes) + public key
	// (1952 bytes on first use) + body can push a tx well past Data alone.
	b, err := json.Marshal(tx)
	if err != nil {
		return fmt.Errorf("tx marshal: %w", err), 0
	}
	if len(b) > MaxTxBytes {
		return fmt.Errorf("tx too large: %d bytes (max %d)", len(b), MaxTxBytes), 0
	}
	return nil, len(b)
}

// Add validates and adds a transaction to the mempool.
// Returns an error if the transaction is invalid, duplicate, or the pool is full.
func (m *Mempool) Add(tx *types.Transaction) error {
	m.mu.Lock()
	defer m.mu.Unlock()

	// Structural validation and the payload cap.
	if err, size := ValidateEnvelope(tx); err != nil {
		return err
	} else {
		m.curSize = size
	}

	// Minimum fee check, scaled by how full the pool currently is.
	minFee := m.minFeeLocked()
	if tx.Fee.Cmp(big.NewInt(minFee)) < 0 {
		return fmt.Errorf("fee too low: minimum %d at current pool load, got %s", minFee, tx.Fee.String())
	}

	// A native-module call carries no value: the executor's module branch
	// returns before the call-value transfer, so an Amount on a router call is
	// debited from nobody and credited to nobody — the coins simply stay put
	// while the sender believes they paid. Refuse it at the door.
	if tx.Type == types.TxCall && tx.To == vm.ModuleRouterAddress && tx.Amount.Sign() != 0 {
		return fmt.Errorf("module call must carry amount 0, got %s: native modules take no call value", tx.Amount.String())
	}

	policy, err := m.authPolicyAdmission(tx)
	if err != nil {
		return err
	}

	// A nonce below the committed nonce can never execute: the executor demands
	// tx.Nonce == account.Nonce and an account nonce only advances. Admitting it
	// would spend a signature verification and a pool slot (until PruneStale)
	// on a transaction the producer will skip. Use one committed account for
	// nonce, key and funds so proposed writes cannot affect admission.
	var account *types.Account
	protected := policy != nil && policy.account != nil
	if protected {
		account = policy.account
	} else {
		account, err = m.state.CommittedAccount(tx.From)
		if err != nil {
			return fmt.Errorf("reading committed sender: %w", err)
		}
	}
	if tx.Nonce < account.Nonce {
		return fmt.Errorf("%w: committed nonce for %s is %d, got %d",
			ErrNonceTooLow, tx.From.String(), account.Nonce, tx.Nonce)
	}

	// Reject a duplicate pending (from, nonce): a wallet that reads only the
	// committed nonce re-submits the same nonce while its prior tx is still
	// pending. Without this, those resends pile up and hit MaxPerAddr, locking the
	// sender out (observed live as a stuck heartbeat). Replace-by-fee is a future
	// refinement; today the first tx for a nonce wins until it clears or is pruned.
	for _, e := range m.byAddr[tx.From] {
		if e.tx.Nonce == tx.Nonce {
			return fmt.Errorf("duplicate pending nonce %d for %s", tx.Nonce, tx.From.String())
		}
	}

	// Per-address admission cap (checked before the expensive signature verify so
	// a flooding sender is rejected cheaply).
	if len(m.byAddr[tx.From]) >= MaxPerAddr {
		return fmt.Errorf("per-address mempool limit reached (%d) for %s", MaxPerAddr, tx.From.String())
	}
	// Per-address byte budget: total serialized bytes held by one sender.
	// Without it, MaxPerAddr slots of MaxTxBytes would pin ~16 MiB under a
	// single address and crowd out every other sender during congestion.
	if size := m.addrBytes[tx.From]; size+m.curSize > MaxAddrPendingBytes {
		return fmt.Errorf("per-address pending bytes limit reached for %s (used %d, max %d)", tx.From.String(), size, MaxAddrPendingBytes)
	}

	// A full pool used to reject everything, which let a spammer who had already
	// taken every slot at MinFee lock out all later traffic no matter what it
	// paid. Instead the pool stays full but repriced: an arrival must outbid the
	// cheapest resident to displace it. Decided here, before signature
	// verification, so an underbid costs us nothing.
	//
	// Add holds m.mu for its whole body, so the pool cannot change underneath us
	// and this victim stays valid until the eviction below.
	var victim *txEntry
	if len(m.txs) >= m.maxSize {
		victim = m.cheapestLocked()
		if victim == nil || tx.Fee.Cmp(victim.tx.Fee) <= 0 {
			return types.ErrMempoolFull
		}
	}

	// Compute hash and check for duplicates
	hash, err := tx.FullHash()
	if err != nil {
		return fmt.Errorf("failed to hash tx: %w", err)
	}
	if _, exists := m.txs[hash]; exists {
		return types.ErrDuplicateTx
	}

	// Verify signature
	pubKey := account.PublicKey
	if !account.HasPublicKey() {
		// First transaction: public key must be in the tx itself
		if len(tx.PublicKey) != qcrypto.PublicKeySize {
			return types.ErrNoPublicKey
		}
		// Verify the public key matches the from address
		pub, parseErr := qcrypto.PublicKeyFromBytes(tx.PublicKey)
		if parseErr != nil {
			return fmt.Errorf("invalid embedded public key: %w", parseErr)
		}
		if qcrypto.DeriveAddress(pub) != tx.From {
			return fmt.Errorf("embedded public key does not match from address")
		}
		pubKey = tx.PublicKey
	}

	if err := tx.VerifySignature(pubKey); err != nil {
		return types.ErrInvalidSignature
	}
	if protected {
		policy.context.PrimaryKey = pubKey
		if err := vm.ValidateCommittedAuthPolicyCall(m.state, policy.context, policy.call, tx.Data); err != nil {
			return err
		}
	}

	if account.Balance.Cmp(new(big.Int).Add(tx.Amount, tx.Fee)) < 0 {
		return types.ErrInsufficientBalance
	}
	if policy != nil && (m.state.CommittedView() != policy.state ||
		vm.RequiresAuthPolicy(policy.call, m.chain.Forks(), policy.context.Height) != protected) {
		return fmt.Errorf("chain state changed during auth policy validation")
	}

	// HTTP and sealed-peer ingress both land here. A chain-backed node rejects
	// module envelopes that cannot execute at the next height, so a relayed
	// call cannot occupy the sender's pending nonce when /tx/submit would
	// have refused it. This runs after the auth-policy recheck so a schedule
	// change during admission is still observed by that recheck.
	if m.chain != nil && tx.Type == types.TxCall && tx.To == vm.ModuleRouterAddress {
		head := m.state.CommittedView()
		if head.Height == math.MaxUint64 {
			return fmt.Errorf("cannot admit a module call past the maximum block height")
		}
		if _, err := vm.PreflightModuleCall(tx.Data, m.chain.Forks(), head.Height+1); err != nil {
			return err
		}
	}

	// Make room only now that the transaction is known to be valid, so a bad
	// signature can never cost an honest sender their slot.
	if victim != nil {
		log.Debug().Msg("mempool full: evicted cheapest transaction")
		m.removeLocked(victim.hash)
	}

	// Add to pool: compute serialized size and enforce per-address budget
	serialized, err := json.Marshal(tx)
	if err != nil {
		return fmt.Errorf("failed to marshal transaction: %w", err)
	}
	entry := &txEntry{tx: tx, hash: hash, size: len(serialized)}
	addr := tx.From
	if m.addrBytes[addr]+entry.size > MaxAddrPendingBytes {
		return fmt.Errorf("per-address pending byte budget exceeded: %d + %d > %d",
			m.addrBytes[addr], entry.size, MaxAddrPendingBytes)
	}
	m.addrBytes[addr] += entry.size
	m.txs[hash] = entry
	m.byAddr[addr] = append(m.byAddr[addr], entry)
	// Keep per-address list sorted by nonce
	sort.Slice(m.byAddr[tx.From], func(i, j int) bool {
		return m.byAddr[tx.From][i].tx.Nonce < m.byAddr[tx.From][j].tx.Nonce
	})

	log.Debug().Msg("tx added to mempool")

	return nil
}

// Pending returns up to n transactions for the block producer, in the order it
// should try them: by fee descending, then timestamp ascending (FIFO within a
// fee), then tx hash, so the order is total and two calls over the same pool
// and the same committed state agree.
//
// Only nonce-ready transactions are candidates: for each sender, the unbroken
// run of nonces that starts at its committed nonce (see nonceRunLocked). A
// transaction past a hole in its sender's nonces cannot apply until the hole
// is filled, and the pool keeps it, so if it competed for the n slots a
// backlog of such entries at a higher fee would take every slot on every
// block: the producer skips all of them for the gap, packs nothing, and a
// cheaper transaction that is due is never offered. Leaving them out of the
// selection costs them nothing (they could not be packed anyway) and they
// stay in the pool until their turn comes.
//
// A sender's transactions are then re-slotted so they always come out in nonce
// order: the i-th slot the fee sort gives sender S is filled with S's i-th
// nonce-ready transaction. Without this a higher-fee nonce 2 could be handed
// to the producer before nonce 1; the executor then rejects nonce 2 ("want
// 1") and the sender's whole batch stalls. Slots are assigned while walking
// the full fee order, before the cut at n, so a sender's lower nonce is never
// left past the cut while a higher one is emitted.
//
// What this guarantees the executor (core/block/executor.go assembleBlock) is
// the nonce order only: each candidate presents the nonce its sender is due,
// provided the sender's earlier candidates in the same list apply. It does
// not promise that a candidate applies: one can still fail on its balance, a
// hook or its own execution, and the sender's later candidates are then
// skipped for the gap that leaves.
//
// The walk reads a sender's nonce the first time it meets one of the
// sender's entries and stops when n slots are filled, so the state reads are
// bounded by the senders met up to that point, not by the pool.
func (m *Mempool) Pending(n int) []*types.Transaction {
	m.mu.RLock()
	defer m.mu.RUnlock()

	if n <= 0 {
		return []*types.Transaction{}
	}

	entries := make([]*txEntry, 0, len(m.txs))
	for _, e := range m.txs {
		entries = append(entries, e)
	}

	sort.Slice(entries, func(i, j int) bool {
		cmp := entries[i].tx.Fee.Cmp(entries[j].tx.Fee)
		if cmp != 0 {
			return cmp > 0 // higher fee first
		}
		if entries[i].tx.Timestamp != entries[j].tx.Timestamp {
			return entries[i].tx.Timestamp < entries[j].tx.Timestamp
		}
		return bytes.Compare(entries[i].hash[:], entries[j].hash[:]) < 0
	})

	if n > len(entries) {
		n = len(entries)
	}

	// Only an entry that is itself in its sender's run takes a slot, and the
	// slot is filled with the sender's next unused run entry. A sender
	// therefore takes exactly len(run) slots, at the fee positions of its
	// run entries, and `used` is always a valid index when it is read: an
	// entry outside the run, whatever it bids, moves nothing forward.
	type senderRun struct {
		run  []*txEntry
		used int
	}
	runs := make(map[qcrypto.Address]*senderRun)
	result := make([]*types.Transaction, 0, n)
	for _, e := range entries {
		if len(result) == n {
			break
		}
		addr := e.tx.From
		r, ok := runs[addr]
		if !ok {
			r = &senderRun{run: m.nonceRunLocked(addr)}
			runs[addr] = r
		}
		// A sender's nonces are unique in the pool and its list is sorted, so
		// lying between the run's first and last nonce is being in the run.
		if len(r.run) == 0 || r.used >= len(r.run) ||
			e.tx.Nonce < r.run[0].tx.Nonce || e.tx.Nonce > r.run[len(r.run)-1].tx.Nonce {
			continue
		}
		result = append(result, r.run[r.used].tx)
		r.used++
	}
	return result
}

// nonceRunLocked returns the part of a sender's nonce-sorted pending list that
// is due now: the unbroken run of nonces starting at the sender's committed
// nonce. Entries below that nonce are stale (the chain has passed them;
// PruneStale removes them) and entries past the first hole are waiting on a
// transaction the pool does not have. Neither is returned, and nothing is
// removed. The result aliases the pool's list; the caller must hold m.mu and
// must not modify it.
//
// The nonce is the committed one, not the pending overlay: Pending runs
// outside the executor's lock, so the overlay may hold the half-applied
// writes of a proposal being built or validated at that moment, which are
// discarded before the producer assembles from this selection. The executor
// starts from the committed nonce, so that is the one to match.
//
// If the read fails the sender's nonce is unknown and its whole list is
// returned, as before this selection existed: the executor judges each entry
// when it assembles the block.
func (m *Mempool) nonceRunLocked(addr qcrypto.Address) []*txEntry {
	list := m.byAddr[addr]
	if len(list) == 0 {
		return nil
	}
	next, err := m.committedNonce(addr)
	if err != nil {
		return list
	}
	start := 0
	for start < len(list) && list[start].tx.Nonce < next {
		start++
	}
	end := start
	for end < len(list) && list[end].tx.Nonce == next {
		end++
		next++
	}
	return list[start:end]
}

// committedNonce is the sender's nonce in committed state.
func (m *Mempool) committedNonce(addr qcrypto.Address) (uint64, error) {
	if m.nonceOf != nil {
		return m.nonceOf(addr)
	}
	return m.state.CommittedNonce(addr)
}

// minFeeLocked returns the fee floor for the pool's current occupancy. The
// caller must already hold m.mu.
func (m *Mempool) minFeeLocked() int64 {
	base := m.baseFeeLocked()
	if m.maxSize <= 0 {
		return base
	}
	load := len(m.txs) * 100 / m.maxSize
	for _, tier := range congestionTiers {
		if load >= tier.loadPercent {
			return base * tier.multiplier
		}
	}
	return base
}

// MinFeeNow reports the fee a transaction must pay to be accepted right now, so
// callers can quote an accurate floor instead of the static MinFee.
func (m *Mempool) MinFeeNow() int64 {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return m.minFeeLocked()
}

// cheapestLocked returns the lowest-fee resident transaction, breaking ties
// toward the higher nonce so a sender's earlier transactions are not stranded
// behind an evicted later one. The caller must already hold m.mu.
func (m *Mempool) cheapestLocked() *txEntry {
	var cheapest *txEntry
	for _, e := range m.txs {
		if cheapest == nil {
			cheapest = e
			continue
		}
		switch e.tx.Fee.Cmp(cheapest.tx.Fee) {
		case -1:
			cheapest = e
		case 0:
			if e.tx.Nonce > cheapest.tx.Nonce {
				cheapest = e
			}
		}
	}
	return cheapest
}

// Remove removes a transaction from the mempool by its hash.
// Called after a transaction is included in a committed block.
func (m *Mempool) Remove(hash [32]byte) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.removeLocked(hash)
}

// removeLocked removes a tx by hash. The caller must already hold m.mu.
func (m *Mempool) removeLocked(hash [32]byte) {
	entry, ok := m.txs[hash]
	if !ok {
		return
	}

	delete(m.txs, hash)

	// Remove from per-address list
	addr := entry.tx.From
	addrList := m.byAddr[addr]
	for i, e := range addrList {
		if e.hash == hash {
			m.byAddr[addr] = append(addrList[:i], addrList[i+1:]...)
			break
		}
	}
	if len(m.byAddr[addr]) == 0 {
		delete(m.byAddr, addr)
	}

	// Debit the sender's pending-byte budget for the evicted tx.
	m.addrBytes[addr] -= entry.size
}

// RemoveBlock removes all transactions that were included in a committed block.
func (m *Mempool) RemoveBlock(b *types.Block) {
	for _, tx := range b.Transactions {
		hash, err := tx.FullHash()
		if err == nil {
			m.Remove(hash)
		}
	}
}

// PruneStale drops pending txs whose nonce is below the sender's committed nonce
// (already applied, or superseded). Call it after each produced block: without it
// a tx that ProduceBlock skips (failed / stale nonce) is never removed, so it pins
// a per-address slot and eventually locks the sender out at MaxPerAddr — observed
// live as a jammed heartbeat with mempool_size == MaxPerAddr. Returns the count removed.
func (m *Mempool) PruneStale() int {
	m.mu.Lock()
	defer m.mu.Unlock()

	removed := 0
	for hash, e := range m.txs {
		if committed, err := m.state.CommittedNonce(e.tx.From); err == nil && e.tx.Nonce < committed {
			m.removeLocked(hash)
			removed++
		}
	}
	return removed
}

// Get returns the pending transaction with the given hash.
func (m *Mempool) Get(hash [32]byte) (*types.Transaction, bool) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	e, ok := m.txs[hash]
	if !ok {
		return nil, false
	}
	return e.tx, true
}

// Size returns the current number of pending transactions.
func (m *Mempool) Size() int {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return len(m.txs)
}

// Stats returns mempool metrics for the AI scheduler.
type Stats struct {
	PendingCount int
	MaxFee       *big.Int
	MinFee       *big.Int
	AvgFee       *big.Int
}

// GetStats returns current mempool statistics.
func (m *Mempool) GetStats() Stats {
	m.mu.RLock()
	defer m.mu.RUnlock()

	if len(m.txs) == 0 {
		return Stats{
			PendingCount: 0,
			MaxFee:       big.NewInt(0),
			MinFee:       big.NewInt(0),
			AvgFee:       big.NewInt(0),
		}
	}

	maxFee := new(big.Int)
	minFee := new(big.Int).SetInt64(1 << 62)
	sum := new(big.Int)

	for _, e := range m.txs {
		if e.tx.Fee.Cmp(maxFee) > 0 {
			maxFee.Set(e.tx.Fee)
		}
		if e.tx.Fee.Cmp(minFee) < 0 {
			minFee.Set(e.tx.Fee)
		}
		sum.Add(sum, e.tx.Fee)
	}

	avg := new(big.Int).Div(sum, big.NewInt(int64(len(m.txs))))

	return Stats{
		PendingCount: len(m.txs),
		MaxFee:       maxFee,
		MinFee:       minFee,
		AvgFee:       avg,
	}
}
