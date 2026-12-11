package network

import (
	"encoding/json"
	"errors"
	"testing"

	qcrypto "github.com/splendor-protocol/splendor-quantum-blockchain/core/crypto"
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
