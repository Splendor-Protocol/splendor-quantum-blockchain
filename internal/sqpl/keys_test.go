package sqpl

import (
	"encoding/binary"
	"encoding/hex"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"testing"
	"time"
)

func TestKeyConfigAndRotation(t *testing.T) {
	timeout := time.Now().UTC().Truncate(time.Second).Add(time.Hour)
	first, public, err := GenerateKey(24, timeout)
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
	if runtime.GOOS != "windows" {
		// POSIX mode bits are not a reliable ACL signal on Windows.
		if err := os.Chmod(path, 0o644); err != nil {
			t.Fatal(err)
		}
		if _, err := ReadGatewayKeyFile(path); err == nil {
			t.Fatal("permissive private key file passed validation")
		}
	}
	second := testKey(t, 25, timeout.Add(time.Hour))
	receivers, err := receiversFor([]GatewayKey{first, second})
	if err != nil || len(receivers) != 2 {
		t.Fatal("could not load two overlapping keys")
	}
	if _, err := receiversFor([]GatewayKey{first, first}); err == nil {
		t.Fatal("duplicate key IDs passed validation")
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
