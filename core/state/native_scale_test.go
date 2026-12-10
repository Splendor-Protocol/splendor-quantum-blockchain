package state

import (
	"context"
	"encoding/binary"
	"encoding/hex"
	"os"
	"path/filepath"
	"runtime"

	qcrypto "github.com/splendor-protocol/splendor-quantum-blockchain/core/crypto"
	"github.com/syndtr/goleveldb/leveldb"
	"testing"
	"time"
)

// The optional full-size run covers a key arena above 4 GiB. It uses generated
// storage keys and records index cost independently of disk, consensus or RPC.
func TestNativeBalanceIndexScale(t *testing.T) {
	n := 4*digestPage + 37
	if os.Getenv("SQC_FULL_NATIVE_INDEX") == "1" {
		n = 56_714_453
	}
	const keyLen = 106
	key := make([]byte, keyLen)
	copy(key, "storage:")
	for i := len("storage:"); i < len(key); i++ {
		key[i] = '0'
	}
	keyAt := func(i int) []byte {
		var tail [8]byte
		binary.BigEndian.PutUint64(tail[:], uint64(i)*2)
		hex.Encode(key[keyLen-16:], tail[:])
		return key
	}
	b := leafTreeBuilder{arena: make([]byte, 0, n*keyLen), offs: make([]uint64, 0, n+1), dig: make([][32]byte, 0, n)}
	start := time.Now()
	for i := 0; i < n; i++ {
		k := keyAt(i)
		var d [32]byte
		binary.BigEndian.PutUint64(d[24:], uint64(i)+1)
		if err := b.add(k, d); err != nil {
			t.Fatal(err)
		}
	}
	tr := b.build()
	t.Logf("%d leaves, %d key bytes, index built in %v", n, tr.keySize, time.Since(start))
	if tr.size() != n || tr.keySize != uint64(n)*keyLen {
		t.Fatal("offset or leaf count mismatch")
	}
	if n > 1_000_000 && tr.keySize <= 1<<32 {
		t.Fatal("test missed the 4 GiB boundary")
	}
	changes := []leafChange{{key: string(keyAt(n / 2)), dig: [32]byte{0xd1}}, {key: string(keyAt(n - 1)), dig: [32]byte{0xd2}}}
	start = time.Now()
	updated, err := tr.apply(changes)
	if err != nil || tr.root == updated.root {
		t.Fatalf("update: %v", err)
	}
	t.Logf("two existing balances updated in %v", time.Since(start))
	for _, idx := range []int{0, n / 2, n - 1} {
		start = time.Now()
		steps, err := updated.proofSteps(context.Background(), idx)
		if err != nil {
			t.Fatal(err)
		}
		root := updated.digest(idx)
		for _, step := range steps {
			if step.Left {
				root = internalHash(step.Sibling, root)
			} else {
				root = internalHash(root, step.Sibling)
			}
		}
		if root != updated.root {
			t.Fatalf("invalid proof at %d", idx)
		}
		t.Logf("proof at %d in %v", idx, time.Since(start))
	}
	start = time.Now()
	insertKey := string(keyAt(n/2)) + "1"
	grown, err := updated.apply([]leafChange{{key: insertKey, dig: [32]byte{0xe1}}})
	if err != nil || grown.size() != n+1 {
		t.Fatalf("insert: %v", err)
	}
	if _, ok := grown.find(insertKey); !ok {
		t.Fatal("new balance missing")
	}
	t.Logf("one new balance inserted in %v", time.Since(start))
}

// TestNativeBalanceDiskScale populates a fresh LevelDB with full-width token
// balance keys, commits existing and new recipients, and independently reopens
// the result. It is opt-in because it uses several GiB of scratch disk and RAM.
func TestNativeBalanceDiskScale(t *testing.T) {
	if os.Getenv("SQC_FULL_NATIVE_DISK") != "1" {
		t.Skip("set SQC_FULL_NATIVE_DISK=1 for the full 56,714,453 balance database")
	}
	const n = 56_714_453
	dir := t.TempDir()
	store, err := leveldb.OpenFile(dir, nil)
	if err != nil {
		t.Fatal(err)
	}
	var token qcrypto.Address
	token[0] = 0x54
	key := []byte(storageKey(token, [32]byte{}))
	suffix := key[len(key)-32:]
	slotAt := func(i uint64) [32]byte {
		var ordinal [8]byte
		binary.BigEndian.PutUint64(ordinal[:], i)
		h := qcrypto.Hash32(ordinal[:])
		copy(h[:8], ordinal[:])
		return h
	}
	start := time.Now()
	batch := new(leveldb.Batch)
	for i := range n {
		slot := slotAt(uint64(i) * 2)
		copy(suffix, slot[:])
		batch.Put(key, slot[24:])
		if batch.Len() == 8192 || i+1 == n {
			if err := store.Write(batch, nil); err != nil {
				t.Fatal(err)
			}
			batch.Reset()
		}
	}
	if err := store.Close(); err != nil {
		t.Fatal(err)
	}
	var disk int64
	if err := filepath.Walk(dir, func(_ string, info os.FileInfo, err error) error {
		if err == nil && info.Mode().IsRegular() {
			disk += info.Size()
		}
		return err
	}); err != nil {
		t.Fatal(err)
	}
	t.Logf("seeded %d balance slots in %v; database files %d bytes", n, time.Since(start), disk)
	start = time.Now()
	db, err := NewStateDB(dir)
	if err != nil {
		t.Fatal(err)
	}
	nodes, raw := db.CommittedIndexSize()
	if nodes != n || raw != uint64(n)*106 {
		t.Fatalf("loaded %d leaves, %d key bytes", nodes, raw)
	}
	t.Logf("reopened and indexed in %v", time.Since(start))
	stage := func(i uint64) {
		if err := db.SetStorageValue(token, slotAt(i), []byte{0xa7}); err != nil {
			t.Fatal(err)
		}
	}
	commit := func(h uint64) [32]byte {
		predicted, err := db.PendingStateRoot()
		if err != nil {
			t.Fatal(err)
		}
		root, err := db.CommitWithHeight(h)
		if err != nil || root != predicted {
			t.Fatalf("commit at %d: %v", h, err)
		}
		return root
	}
	start = time.Now()
	stage(0)
	stage(uint64(n-1) * 2)
	commit(1)
	t.Logf("validate and commit two existing balances in %v", time.Since(start))
	start = time.Now()
	stage(uint64(n) | 1)
	commit(2)
	t.Logf("validate and commit one new recipient in %v", time.Since(start))
	start = time.Now()
	var expected [32]byte
	for round := range 6 {
		for j := range 128 {
			ordinal := uint64(round*128+j) * uint64(n/768) * 2
			stage(ordinal)
			stage(ordinal + 1)
		}
		expected = commit(uint64(round + 3))
	}
	t.Logf("six blocks, each updating 128 prior balances and inserting 128 new recipients, in %v", time.Since(start))
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	db = nil
	runtime.GC()
	db, err = NewStateDB(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if err := db.Close(); err != nil {
			t.Error(err)
		}
	}()
	got, err := db.StateRoot()
	v, e := db.GetStorageValue(token, slotAt(uint64(n)|1))
	if err != nil || e != nil || got != expected || len(v) != 1 || v[0] != 0xa7 {
		t.Fatal("reopened store differs from committed root or payout")
	}
}
