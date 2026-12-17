package network

import (
	"encoding/json"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/splendor-protocol/splendor-quantum-blockchain/core/block"
	qcrypto "github.com/splendor-protocol/splendor-quantum-blockchain/core/crypto"
	"github.com/splendor-protocol/splendor-quantum-blockchain/core/state"
	"github.com/splendor-protocol/splendor-quantum-blockchain/core/types"
)

// authorityAbove models block.Executor.ProducerKeyAt for a one-member
// replacement set taking over above checkpoint.
func authorityAbove(checkpoint uint64, member *qcrypto.PublicKey) ProducerAuthority {
	addr := qcrypto.DeriveAddress(member)
	return func(height uint64, a qcrypto.Address) ([]byte, bool) {
		if height <= checkpoint {
			return nil, false
		}
		if a == addr {
			return member.Bytes(), true
		}
		return nil, true
	}
}

// Above the checkpoint the pinned genesis key is no longer a shortcut: a
// block it seals is refused on push and pull alike, and only the replacement
// key authenticates. At and below the checkpoint nothing changes.
func TestVerifyBlockProducerAtDropsTheGenesisShortcutAboveTheCheckpoint(t *testing.T) {
	const checkpoint = 10
	genesisPub, genesisPriv, _ := qcrypto.GenerateKeypair()
	replPub, replPriv, _ := qcrypto.GenerateKeypair()
	auth := authorityAbove(checkpoint, replPub)
	registryLists := func(pub *qcrypto.PublicKey) ProducerKeyLookup { return onlyKeyOf(pub) }

	if err := VerifyBlockProducerAt(sealedBy(t, checkpoint, genesisPub, genesisPriv), genesisPub.Bytes(), nil, auth); err != nil {
		t.Fatalf("block H sealed by the genesis key: %v", err)
	}
	if err := VerifyBlockProducerAt(sealedBy(t, checkpoint, replPub, replPriv), genesisPub.Bytes(), nil, auth); err == nil {
		t.Fatal("the replacement key sealed block H")
	}
	retired := sealedBy(t, checkpoint+1, genesisPub, genesisPriv)
	if err := VerifyBlockProducer(retired, genesisPub.Bytes(), nil); err != nil {
		t.Fatalf("without the amendment the pin accepts it (the old rule): %v", err)
	}
	for _, lookup := range []ProducerKeyLookup{nil, registryLists(genesisPub)} {
		if err := VerifyBlockProducerAt(retired, genesisPub.Bytes(), lookup, auth); !errors.Is(err, ErrProducerNotAuthorized) {
			t.Fatalf("retired key above the checkpoint = %v, want ErrProducerNotAuthorized", err)
		}
	}
	if err := VerifyBlockProducerAt(sealedBy(t, checkpoint+1, replPub, replPriv), genesisPub.Bytes(), nil, auth); err != nil {
		t.Fatalf("replacement key above the checkpoint: %v", err)
	}
	// A key that is not the member's cannot pass by naming the member.
	impostorPub, impostorPriv, _ := qcrypto.GenerateKeypair()
	forged := sealedBy(t, checkpoint+1, impostorPub, impostorPriv)
	forged.Header.ValidatorAddr = qcrypto.DeriveAddress(replPub)
	if err := VerifyBlockProducerAt(forged, genesisPub.Bytes(), nil, auth); err == nil {
		t.Fatal("a block signed by another key passed as the replacement member")
	}
	// The push path takes the same rule.
	body, err := json.Marshal(retired)
	if err != nil {
		t.Fatal(err)
	}
	applied := false
	err = HandleIncomingBlockAt(body, genesisPub.Bytes(), nil, auth, func(*types.Block) error { applied = true; return nil })
	if !errors.Is(err, ErrProducerNotAuthorized) || applied {
		t.Fatalf("pushed retired-key block: err=%v applied=%v", err, applied)
	}
}

// At the checkpoint H a snapshot head sealed by any historical validator is
// authenticated by its own seal (the executor admits only the pinned block);
// below H the genesis-key rule stays; above H the refusal is final.
func TestSnapshotHeadAroundTheCheckpoint(t *testing.T) {
	const checkpoint = 10
	genesisPub, _, _ := qcrypto.GenerateKeypair()
	otherPub, otherPriv, _ := qcrypto.GenerateKeypair()
	replPub, _, _ := qcrypto.GenerateKeypair()
	auth := authorityAbove(checkpoint, replPub)
	at := func(h uint64) error {
		b := sealedBy(t, h, otherPub, otherPriv)
		b.ValidatorPubKey = otherPub.Bytes()
		return authenticateSnapshotHead("peer", genesisPub.Bytes(), auth, b, h)
	}
	if err := at(checkpoint); err != nil {
		t.Fatalf("checkpoint head sealed by a historical validator: %v", err)
	}
	if err := at(checkpoint - 1); !errors.Is(err, ErrSnapshotNotAnchored) {
		t.Fatalf("head below the checkpoint: %v", err)
	}
	if err := at(checkpoint + 1); !errors.Is(err, block.ErrSnapshotOutsideCheckpoint) {
		t.Fatalf("head above the checkpoint: %v", err)
	}
}

// A peer on a fork the retired key sealed is refused when its first block is
// fetched, and its height is forgotten. Otherwise a sole replacement validator
// counts itself behind and stops sealing as soon as the hold ends, for as long
// as the peer is stopped or stands on a shorter, rebuilt chain.
func TestRefusedForkPeerNeverHoldsTheValidatorBack(t *testing.T) {
	const checkpoint, forkTip = uint64(10), uint64(5000)
	genesisPub, genesisPriv, _ := qcrypto.GenerateKeypair()
	replPub, _, _ := qcrypto.GenerateKeypair()
	peer := plaintextPeerServing(t, sealedBy(t, checkpoint+1, genesisPub, genesisPriv)).URL

	cfg := DefaultSyncConfig(genesisPub.Bytes())
	cfg.AllowPlaintext, cfg.RetryDelay = true, time.Millisecond
	cfg.Authority = authorityAbove(checkpoint, replPub)
	pool := NewPeerPool("http://self", 10)
	pool.Add(&PeerInfo{Addr: peer, Height: forkTip})
	s := NewSyncer(cfg, pool, func() uint64 { return checkpoint }, func(*types.Block) error { return nil })
	if _, err := s.SyncOnce(); !errors.Is(err, ErrProducerNotAuthorized) {
		t.Fatalf("sync from the fork = %v, want ErrProducerNotAuthorized", err)
	}

	pool.UpdatePeerHeight(peer, forkTip)             // a status poll
	pool.Add(&PeerInfo{Addr: peer, Height: forkTip}) // an announcement
	if !s.IsSynced() {
		t.Fatal("a refused peer holds the validator back")
	}
	pool.refused[peer] = time.Now().Add(-time.Second) // the hold has ended
	if !s.IsSynced() {
		t.Fatalf("the peer is gone, but the pool still says %d", pool.BestPeerHeight())
	}
	pool.UpdatePeerHeight(peer, checkpoint+5) // rebuilt, and ahead on the real chain
	if got := pool.BestPeerHeight(); got != checkpoint+5 {
		t.Fatalf("best height = %d: the rebuilt peer does not count again", got)
	}
}

// With required pins the pool knows a peer under one spelling of its address,
// and a refused peer stays refused when it is announced under another.
func TestRefusedPeerStaysRefusedUnderAnotherSpelling(t *testing.T) {
	const peer, spelled = "https://192.0.2.10", "https://192.0.2.10:443/"
	pins := NewIdentityCache()
	if err := pins.Pin(peer, []byte{1}); err != nil {
		t.Fatal(err)
	}
	pins.RequirePins(true)
	pool := NewPeerPoolWithPins("https://self.example", 10, pins)
	pool.Refuse(peer, time.Hour)
	for _, when := range []string{"new", "known"} {
		pool.Add(&PeerInfo{Addr: spelled, Height: 5000})
		if pool.Count() != 1 || pool.BestPeerHeight() != 0 {
			t.Fatalf("%s: the refused peer counts again: %+v", when, pool.All())
		}
	}
}

// A finished download of a head the checkpoint rules out is dropped, so the
// next attempt asks a peer again. Any other import failure keeps it.
func TestRefusedSnapshotDownloadIsNotImportedAgain(t *testing.T) {
	const height = 9
	pub, priv, _ := qcrypto.GenerateKeypair()
	leaves := []types.StateLeaf{{Key: []byte("k"), Value: []byte("v")}}
	for _, tc := range []struct {
		refusal error
		keep    bool
	}{
		{block.ErrSnapshotBelowCheckpoint, false},
		{block.ErrSnapshotOutsideCheckpoint, false},
		{errors.New("disk is busy"), true},
	} {
		dir := t.TempDir()
		d, err := state.OpenSnapshotDownload(dir, 1<<20)
		if err != nil {
			t.Fatal(err)
		}
		b := sealedBy(t, height, pub, priv)
		b.Header.StateRoot = state.SnapshotRoot(leaves)
		if b.Hash, err = b.ComputeHash(); err != nil {
			t.Fatal(err)
		}
		if err := b.SignBlock(priv); err != nil {
			t.Fatal(err)
		}
		if err := d.AcceptHead(b, height); err != nil {
			t.Fatal(err)
		}
		if err := d.AppendPage(leaves, nil, true, ""); err != nil {
			t.Fatal(err)
		}
		cfg := DefaultSyncConfig(pub.Bytes())
		cfg.SnapshotStagingDir, cfg.Identities = dir, NewIdentityCache()
		cfg.AdoptSnapshotDownload = func(string) error { return fmt.Errorf("import: %w", tc.refusal) }
		pool := NewPeerPool("http://self", 10)
		pool.Add(&PeerInfo{Addr: "http://peer"})
		s := NewSyncer(cfg, pool, func() uint64 { return 0 }, nil)
		if err := s.StateSync(t.Context(), func(*types.StateSnapshot) error { return nil }); err == nil {
			t.Fatal("a refused snapshot was reported as imported")
		}
		left, err := state.OpenSnapshotDownload(dir, 1<<20)
		if err != nil {
			t.Fatal(err)
		}
		if left.Done() != tc.keep {
			t.Fatalf("after %q the finished download is still there: %v, want %v", tc.refusal, left.Done(), tc.keep)
		}
	}
}
