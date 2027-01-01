package sqpl

import (
	"encoding/binary"
	"encoding/hex"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestKeyConfigAndRotation(t *testing.T) {
	timeout := time.Now().UTC().Truncate(time.Second).Add(time.Hour)
	first, public, err := GenerateGatewayKey(24, timeout, LegacyKEM)
	if err != nil {
		t.Fatal(err)
	}
	private, err := pilotKey(fromHex(t, first.PrivateKey))
	private = must(t, private, err)
	encoded, err := private.Public().MarshalBinary()
	encoded = must(t, encoded, err)
	if public.Keys != "0029180020"+hex.EncodeToString(encoded)+"000400010001" || !public.ExpiresAt.Equal(timeout) {
		t.Fatalf("invalid RFC 9458 public key collection: %+v", public)
	}
	path := filepath.Join(t.TempDir(), "keys.json")
	if err := WriteGatewayKeyFile(path, first); err != nil {
		t.Fatal(err)
	}
	if err := WriteGatewayKeyFile(path, first); !errors.Is(err, os.ErrExist) {
		t.Fatalf("existing private key write = %v", err)
	}
	keys, err := ReadGatewayKeyFile(path)
	if err != nil || len(keys) != 1 || keys[0] != first {
		t.Fatal("failed to load the generated private key")
	}
	makePublic(t, path)
	if _, err := ReadGatewayKeyFile(path); err == nil {
		t.Fatal("permissive private key file passed validation")
	}
	second := testKey(t, 25, timeout.Add(time.Hour))
	if second.KEM != HybridKEM {
		t.Fatal("new keys must default to the hybrid KEM")
	}
	first.KEM = "" // historical key files carry the implicit X25519 profile
	receivers, err := receiversFor([]GatewayKey{first, second})
	if err != nil || len(receivers) != 2 {
		t.Fatal("could not load two overlapping keys")
	}
	if _, err := receiversFor([]GatewayKey{first, first}); err == nil {
		t.Fatal("duplicate key IDs passed validation")
	}
}

func TestHybridOnlyGateway(t *testing.T) {
	expiry := time.Now().Add(time.Hour)
	hybrid, _, err := GenerateGatewayKey(1, expiry, HybridKEM)
	if err != nil {
		t.Fatal(err)
	}
	legacy, _, err := GenerateGatewayKey(2, expiry, LegacyKEM)
	if err != nil {
		t.Fatal(err)
	}
	cfg := GatewayConfig{RPCOrigin: "https://node.example", TargetAuthority: "wallet.example", RelayName: "relay.example", Limits: DefaultLimits(), Keys: []GatewayKey{hybrid}, RequireHybrid: true}
	if _, err := NewGateway(cfg); err != nil {
		t.Fatal(err)
	}
	cfg.Keys = append(cfg.Keys, legacy)
	if _, err := NewGateway(cfg); err == nil {
		t.Fatal("accepted a classical key in hybrid-only mode")
	}
	cfg.RequireHybrid = false
	if _, err := NewGateway(cfg); err != nil {
		t.Fatal(err)
	}
}

func TestReplayStorePrunesOnlyExpiredRecords(t *testing.T) {
	path := filepath.Join(t.TempDir(), "replay")
	replay, err := OpenReplayStore(path, 1)
	replay = must(t, replay, err)
	t.Cleanup(func() { _ = replay.Close() })
	now := time.Now().Truncate(time.Second)
	end := now.Add(1500 * time.Millisecond)
	first, second := []byte("first"), []byte("second")
	if err := replay.remember(first, end, now); err != nil {
		t.Fatal(err)
	}
	if err := replay.remember(first, end, now.Add(time.Second)); !errors.Is(err, errReplay) {
		t.Fatalf("duplicate record = %v", err)
	}
	if err := replay.remember(second, now.Add(time.Hour), now.Add(time.Second)); !errors.Is(err, errReplayFull) {
		t.Fatalf("capacity before expiry = %v", err)
	}
	if err := replay.remember(second, now.Add(time.Hour), now.Add(2*time.Second)); err != nil {
		t.Fatal(err)
	}
	if replay.count != 1 {
		t.Fatalf("replay count = %d", replay.count)
	}
}

func TestReplayStoreRejectsMalformedState(t *testing.T) {
	path := filepath.Join(t.TempDir(), "replay")
	replay, err := OpenReplayStore(path, 1)
	replay = must(t, replay, err)
	if err := replay.db.Put([]byte("invalid digest"), binary.BigEndian.AppendUint64(nil, 0), syncReplayWrite); err != nil {
		t.Fatal(err)
	}
	if err := replay.Close(); err != nil {
		t.Fatal(err)
	}
	if replay, err := OpenReplayStore(path, 1); err == nil {
		_ = replay.Close()
		t.Fatal("malformed replay store opened")
	}
}

func TestReplayStoreRefusesPublicDirectory(t *testing.T) {
	path := filepath.Join(t.TempDir(), "replay")
	store, err := OpenReplayStore(path, 1)
	if err != nil {
		t.Fatal(err)
	}
	if err := store.Close(); err != nil {
		t.Fatal(err)
	}
	makePublic(t, path)
	if store, err := OpenReplayStore(path, 1); err == nil {
		_ = store.Close()
		t.Fatal("accepted a replay store with public access")
	}
}
