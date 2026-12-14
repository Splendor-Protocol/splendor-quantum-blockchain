package main

import (
	"context"
	"encoding/json"
	"sync"
	"time"

	"github.com/rs/zerolog/log"

	"github.com/splendor-protocol/splendor-quantum-blockchain/core/mempool"
	"github.com/splendor-protocol/splendor-quantum-blockchain/core/types"
	"github.com/splendor-protocol/splendor-quantum-blockchain/network"
)

const (
	relayTick  = 2 * time.Second  // how often the pool is checked
	relayAgain = 5 * time.Second  // a transaction still pending is sent again after this long
	relayFor   = 10 * time.Minute // and given up after this long
	relayBatch = 128              // transactions sent again in one go
)

// txRelay passes the transactions clients submit to this node on to its peers,
// and again until they are in a block. One push is not enough: a peer that is
// restarting, has a new transport key since a restart, or is busy loses it.
// The sender is then stuck here, because the pool takes no second transaction
// for a nonce that is still pending.
//
// A validator sends once: it puts what its own pool holds into a block itself.
type txRelay struct {
	pool *mempool.Mempool
	send func(tx []byte)    // to every peer, without waiting
	push func(txs [][]byte) // to every peer, until done or out of time

	mu      sync.Mutex
	waiting map[[32]byte]relayed // nil on a validator
}

type relayed struct{ first, last time.Time }

func newTxRelay(pool *mempool.Mempool, b *network.Broadcaster, validator bool) *txRelay {
	r := &txRelay{
		pool: pool,
		send: func(tx []byte) { b.BroadcastSealed(network.KindTx, tx) },
		push: func(txs [][]byte) { b.PushSealed(network.KindTx, txs, relayAgain) },
	}
	if !validator {
		r.waiting = make(map[[32]byte]relayed)
	}
	return r
}

// submit relays a transaction this node has just admitted to its pool.
func (r *txRelay) submit(tx *types.Transaction) {
	hash, err := tx.FullHash()
	if err != nil {
		return
	}
	data, err := json.Marshal(tx)
	if err != nil {
		return
	}
	if r.waiting != nil {
		now := time.Now()
		r.mu.Lock()
		r.waiting[hash] = relayed{first: now, last: now}
		r.mu.Unlock()
	}
	r.send(data)
}

func (r *txRelay) run(ctx context.Context) {
	if r.waiting == nil {
		return
	}
	ticker := time.NewTicker(relayTick)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case now := <-ticker.C:
			r.tick(now)
		}
	}
}

// tick forgets what the chain has passed, which nothing else does on a node
// without a validator, and sends the rest again. It waits for that to end, so
// there is never more than one batch on its way to a peer.
func (r *txRelay) tick(now time.Time) {
	r.pool.PruneStale()
	var again [][]byte
	r.mu.Lock()
	for hash, sent := range r.waiting {
		tx, pending := r.pool.Get(hash)
		switch {
		case !pending:
			delete(r.waiting, hash)
		case now.Sub(sent.first) >= relayFor:
			// The producer drops one that can never apply, and does not say so.
			r.pool.Remove(hash)
			delete(r.waiting, hash)
			log.Warn().Str("from", tx.From.String()).Uint64("nonce", tx.Nonce).
				Msg("relay: transaction dropped, it was not included in time")
		case now.Sub(sent.last) >= relayAgain && len(again) < relayBatch:
			if data, err := json.Marshal(tx); err == nil {
				again = append(again, data)
				r.waiting[hash] = relayed{first: sent.first, last: now}
			}
		}
	}
	r.mu.Unlock()
	if len(again) > 0 {
		log.Warn().Int("transactions", len(again)).Msg("relay: not in a block yet, sent to the peers again")
		r.push(again)
	}
}
