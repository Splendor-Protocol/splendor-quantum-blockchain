package main

import (
	"context"
	"encoding/json"
	"math/big"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gorilla/mux"

	"github.com/splendor-protocol/splendor-quantum-blockchain/core/block"
	qcrypto "github.com/splendor-protocol/splendor-quantum-blockchain/core/crypto"
	"github.com/splendor-protocol/splendor-quantum-blockchain/core/mempool"
	"github.com/splendor-protocol/splendor-quantum-blockchain/core/state"
	"github.com/splendor-protocol/splendor-quantum-blockchain/core/types"
	"github.com/splendor-protocol/splendor-quantum-blockchain/network"
	"github.com/splendor-protocol/splendor-quantum-blockchain/rpc"
)

// relayPeer is a peer on one address whose process can stop and start again.
type relayPeer struct {
	t        *testing.T
	url      string
	pub      *qcrypto.PublicKey
	priv     *qcrypto.PrivateKey
	process  atomic.Pointer[mux.Router]
	slow     time.Duration            // how long it takes over a transaction
	admit    func(*types.Transaction) // what it does with one, if set
	received chan uint64              // nonce of every transaction that arrived
	refused  chan struct{}            // one per request it could not take
}

func newRelayPeer(t *testing.T) *relayPeer {
	t.Helper()
	pub, priv, err := qcrypto.GenerateKeypair()
	if err != nil {
		t.Fatal(err)
	}
	p := &relayPeer{t: t, pub: pub, priv: priv, received: make(chan uint64, 64), refused: make(chan struct{}, 64)}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		answer := httptest.NewRecorder()
		if router := p.process.Load(); router != nil {
			router.ServeHTTP(answer, r)
		} else {
			answer.WriteHeader(http.StatusBadGateway)
		}
		w.WriteHeader(answer.Code)
		_, _ = w.Write(answer.Body.Bytes())
		if answer.Code != http.StatusOK {
			p.refused <- struct{}{}
		}
	}))
	t.Cleanup(srv.Close)
	p.url = srv.URL
	p.start()
	return p
}

// start runs the peer with its old node key and, as every start does, a new
// transport key.
func (p *relayPeer) start() {
	p.t.Helper()
	identity, err := network.NewNodeIdentity(p.pub, p.priv)
	if err != nil {
		p.t.Fatal(err)
	}
	router := mux.NewRouter()
	rpc.RegisterP2PRoutes(router, rpc.P2PConfig{Identity: identity, HandleTx: func(body []byte) error {
		var tx types.Transaction
		if err := json.Unmarshal(body, &tx); err != nil {
			return err
		}
		time.Sleep(p.slow)
		if p.admit != nil {
			p.admit(&tx)
		}
		p.received <- tx.Nonce
		return nil
	}})
	p.process.Store(router)
}

func (p *relayPeer) stop() { p.process.Store(nil) }

func (p *relayPeer) wantTx(nonce uint64) {
	p.t.Helper()
	select {
	case got := <-p.received:
		if got != nonce {
			p.t.Fatalf("the peer got nonce %d, want %d", got, nonce)
		}
	case <-time.After(5 * time.Second):
		p.t.Fatalf("the transaction with nonce %d never reached the peer", nonce)
	}
}

func (p *relayPeer) wantNothing() {
	p.t.Helper()
	select {
	case got := <-p.received:
		p.t.Fatalf("the peer got nonce %d again", got)
	case <-time.After(100 * time.Millisecond):
	}
}

// relayNode is the node clients submit to: a pool over real state, one funded
// sender and a relay to peer.
type relayNode struct {
	t           *testing.T
	sdb         *state.StateDB
	pool        *mempool.Mempool
	broadcaster *network.Broadcaster
	relay       *txRelay
	from        qcrypto.Address
	priv        *qcrypto.PrivateKey
}

func newRelayNode(t *testing.T, peers ...string) *relayNode {
	t.Helper()
	sdb, err := state.NewStateDB(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = sdb.Close() })
	pub, priv, err := qcrypto.GenerateKeypair()
	if err != nil {
		t.Fatal(err)
	}
	n := &relayNode{t: t, sdb: sdb, pool: mempool.New(1000, sdb), from: qcrypto.DeriveAddress(pub), priv: priv}
	acc := types.NewAccount(n.from)
	acc.PublicKey = pub.Bytes()
	acc.AddBalance(big.NewInt(1_000_000_000_000))
	n.commit(acc)
	broadcaster := network.NewBroadcaster(nil, "", false)
	for _, peer := range peers {
		broadcaster.AddPeer(peer)
	}
	n.broadcaster, n.relay = broadcaster, newTxRelay(n.pool, broadcaster, false)
	return n
}

func (n *relayNode) commit(acc *types.Account) {
	n.t.Helper()
	n.sdb.SetAccount(acc)
	if _, err := n.sdb.Commit(); err != nil {
		n.t.Fatal(err)
	}
}

// included moves the chain past the sender's transactions below nonce.
func (n *relayNode) included(nonce uint64) {
	n.t.Helper()
	acc, err := n.sdb.CommittedAccount(n.from)
	if err != nil {
		n.t.Fatal(err)
	}
	acc.Nonce = nonce
	n.commit(acc)
}

// submit is what the RPC does with a client's transaction.
func (n *relayNode) submit(nonce uint64, amount int64) error {
	n.t.Helper()
	tx := types.NewTransfer(n.from, qcrypto.Address{0x42}, big.NewInt(amount), big.NewInt(mempool.MinFee), nonce, time.Now().Unix())
	if err := tx.Sign(n.priv, false); err != nil {
		n.t.Fatal(err)
	}
	if err := n.pool.Add(tx); err != nil {
		return err
	}
	n.relay.submit(tx)
	return nil
}

func (n *relayNode) mustSubmit(nonce uint64, amount int64) {
	n.t.Helper()
	if err := n.submit(nonce, amount); err != nil {
		n.t.Fatal(err)
	}
}

// A push that a restarting peer misses, or cannot open because its transport
// key is new, is sent again until the transaction is in a block. Otherwise the
// sender is stuck on this node, whose pool takes no second one for that nonce.
func TestRelayedTransactionSurvivesAPeerRestart(t *testing.T) {
	for name, down := range map[string]bool{"sent while the peer is down": true, "sent under its old transport key": false} {
		t.Run(name, func(t *testing.T) {
			peer := newRelayPeer(t)
			node := newRelayNode(t, peer.url)
			node.mustSubmit(0, 1)
			peer.wantTx(0)
			node.included(1)

			if down {
				peer.stop()
			} else {
				peer.start()
			}
			lost := map[uint64]bool{1: true}
			if down {
				lost[2] = true
			}
			for nonce := uint64(1); lost[nonce]; nonce++ {
				node.mustSubmit(nonce, 1)
				select {
				case <-peer.refused:
				case <-time.After(5 * time.Second):
					t.Fatal("the peer was never asked")
				}
			}
			if down {
				peer.start()
			}

			now := time.Now()
			node.relay.tick(now)
			peer.wantNothing() // the first push may still be on its way into a block
			node.relay.tick(now.Add(relayAgain))
			for len(lost) > 0 {
				select {
				case nonce := <-peer.received:
					if !lost[nonce] {
						t.Fatalf("the peer got nonce %d, want %v", nonce, lost)
					}
					delete(lost, nonce)
				case <-time.After(5 * time.Second):
					t.Fatalf("%v never reached the restarted peer", lost)
				}
			}

			node.included(3)
			node.relay.tick(now.Add(2 * relayAgain))
			peer.wantNothing()
		})
	}
}

// Nothing else clears the pool of a node that seals no blocks. A sender that
// had 64 transactions included through it must be able to send the next.
func TestRelayingNodeForgetsIncludedTransactions(t *testing.T) {
	node := newRelayNode(t)
	for nonce := uint64(0); nonce < mempool.MaxPerAddr; nonce++ {
		node.mustSubmit(nonce, 1)
	}
	if err := node.submit(mempool.MaxPerAddr, 1); err == nil {
		t.Fatal("the pool took more than its limit for one sender")
	}
	node.included(mempool.MaxPerAddr)
	node.relay.tick(time.Now())
	if err := node.submit(mempool.MaxPerAddr, 1); err != nil {
		t.Fatalf("the sender is stuck after its transactions were included: %v", err)
	}
}

// The producer drops a transaction that can never apply, and this node is not
// told. It gives up after a while, so the sender can use the nonce again.
func TestRelayGivesUpOnATransactionThatIsNeverIncluded(t *testing.T) {
	peer := newRelayPeer(t)
	node := newRelayNode(t, peer.url)
	node.mustSubmit(0, 1)
	peer.wantTx(0)
	if err := node.submit(0, 2); err == nil {
		t.Fatal("a second transaction took a pending nonce")
	}
	node.relay.tick(time.Now().Add(relayFor))
	peer.wantNothing()
	node.mustSubmit(0, 2)
	peer.wantTx(0)
}

// A validator's own pool feeds its blocks, so it sends once and drops nothing.
func TestValidatorRelaysOnce(t *testing.T) {
	peer := newRelayPeer(t)
	node := newRelayNode(t, peer.url)
	relay := newTxRelay(node.pool, node.broadcaster, true)
	node.relay = relay
	node.mustSubmit(0, 1)
	peer.wantTx(0)
	relay.run(context.Background()) // returns at once
	if relay.waiting != nil || node.pool.Size() != 1 {
		t.Fatalf("the validator keeps %d transactions to send again, its pool holds %d, want 0 and 1", len(relay.waiting), node.pool.Size())
	}
}

// A batch goes to a peer one by one and ends at its first failure or when the
// time is up. Nothing is left running, so batches cannot pile up.
func TestPushEndsAtAFailingOrSlowPeer(t *testing.T) {
	peer := newRelayPeer(t)
	broadcaster := network.NewBroadcaster(nil, "", false)
	broadcaster.AddPeer(peer.url)
	txs := make([][]byte, 20)
	for i := range txs {
		txs[i] = []byte(`{}`)
	}

	broadcaster.PushSealed(network.KindTx, txs, time.Minute)
	if n := len(peer.received); n != len(txs) {
		t.Fatalf("a healthy peer got %d of %d", n, len(txs))
	}
	peer.slow = 100 * time.Millisecond
	broadcaster.PushSealed(network.KindTx, txs, 150*time.Millisecond)
	if n := len(peer.received) - len(txs); n < 1 || n > 3 {
		t.Fatalf("a slow peer got %d, want the push to end after about two", n)
	}
	peer.stop()
	broadcaster.PushSealed(network.KindTx, txs, time.Minute)
	if n := len(peer.refused); n != 1 {
		t.Fatalf("a failing peer was asked %d times, want 1", n)
	}
}

// sealingNode applies blocks and keeps receipts, as a signer or a follower.
type sealingNode struct {
	sdb      *state.StateDB
	executor *block.Executor
	receipts *state.TxIndexStore
}

func newSealingNode(t *testing.T, sdb *state.StateDB) *sealingNode {
	t.Helper()
	ex, err := block.NewExecutor(sdb, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	receipts, err := state.NewTxIndexStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _, _ = ex.Close(), receipts.Close() })
	ex.WithTxIndex(receipts)
	return &sealingNode{sdb: sdb, executor: ex, receipts: receipts}
}

// The whole way of a transaction whose push a signer restart swallowed: it is
// in exactly one block, signer and follower hold the same receipt and the same
// next nonce, and the sender goes on through the same follower.
func TestForwardedTransactionKeepsReceiptAndNonceAcrossASignerRestart(t *testing.T) {
	peer := newRelayPeer(t)
	client := newRelayNode(t, peer.url)
	// The test advances relay ticks manually. Let the initial push finish so
	// the sender can discard a rejected transport key before the first retry.
	client.relay.send = func(tx []byte) { client.relay.push([][]byte{tx}) }
	follower := newSealingNode(t, client.sdb)

	sdb, err := state.NewStateDB(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = sdb.Close() })
	funded, err := client.sdb.CommittedAccount(client.from)
	if err != nil {
		t.Fatal(err)
	}
	sdb.SetAccount(funded)
	if _, err := sdb.Commit(); err != nil {
		t.Fatal(err)
	}
	signer := newSealingNode(t, sdb)
	signerPool := mempool.New(1000, sdb)
	peer.admit = func(tx *types.Transaction) { _ = signerPool.Add(tx) } // as the node does: a duplicate is no error

	sealer := qcrypto.DeriveAddress(peer.pub)
	var parent [32]byte
	// seal puts what the signer holds into a block: one transaction, with nonce.
	seal := func(height, nonce uint64) {
		t.Helper()
		b, err := signer.executor.ProduceBlock(signerPool.Pending(10), sealer, peer.pub.Bytes(), peer.priv, parent, height)
		if err != nil {
			t.Fatal(err)
		}
		if len(b.Transactions) != 1 || b.Transactions[0].Nonce != nonce {
			t.Fatalf("block %d holds %d transactions, want the one with nonce %d", height, len(b.Transactions), nonce)
		}
		parent = b.Hash
		signerPool.PruneStale()
		if err := follower.executor.ExecuteBlock(b); err != nil {
			t.Fatal(err)
		}
		hash, err := b.Transactions[0].FullHash()
		if err != nil {
			t.Fatal(err)
		}
		for name, node := range map[string]*sealingNode{"signer": signer, "follower": follower} {
			receipt, err := node.receipts.GetReceipt(hash)
			if err != nil || receipt.Status != types.TxStatusSuccess || receipt.BlockHeight != height || receipt.BlockHash != b.Hash {
				t.Fatalf("%s: receipt %+v, %v; want success in block %d", name, receipt, err, height)
			}
			if next, err := node.sdb.CommittedNonce(client.from); err != nil || next != nonce+1 {
				t.Fatalf("%s: next nonce %d, %v; want %d", name, next, err, nonce+1)
			}
		}
	}

	client.mustSubmit(0, 1)
	peer.wantTx(0)
	seal(1, 0)

	signerPool = mempool.New(1000, sdb) // pending transactions live in memory
	peer.start()
	client.mustSubmit(1, 1)
	select {
	case <-peer.refused:
	case <-time.After(5 * time.Second):
		t.Fatal("the restarted signer never rejected the push with the old transport key")
	}
	if err := client.submit(1, 2); err == nil {
		t.Fatal("the follower took a second transaction for a pending nonce")
	}
	now := time.Now()
	client.relay.tick(now.Add(relayAgain))
	client.relay.tick(now.Add(2 * relayAgain)) // and once more before the next block
	peer.wantTx(1)
	peer.wantTx(1)
	seal(2, 1)

	client.relay.tick(now.Add(3 * relayAgain))
	peer.wantNothing()
	client.mustSubmit(2, 1)
	peer.wantTx(2)
	seal(3, 2)
}
