package sqpl

import (
	"crypto/sha256"
	"encoding/binary"
	"errors"
	"os"
	"sync"
	"time"

	"github.com/syndtr/goleveldb/leveldb"
	"github.com/syndtr/goleveldb/leveldb/opt"
)

var (
	errReplay     = errors.New("envelope already used")
	errReplayFull = errors.New("replay store at capacity")
)

var syncReplayWrite = &opt.WriteOptions{Sync: true}

// ReplayStore retains POST envelope digests through the expiry of their keys.
// A durable reservation precedes dispatch, including across process restarts.
type ReplayStore struct {
	mu         sync.Mutex
	db         *leveldb.DB
	capacity   int
	count      int
	nextExpiry time.Time
}

func OpenReplayStore(path string, capacity int) (*ReplayStore, error) {
	if path == "" || capacity <= 0 || capacity > 1000000 {
		return nil, errors.New("replay store requires a path and a capacity of 1–1000000")
	}
	if err := createReplayDirectory(path); err != nil {
		return nil, err
	}
	dir, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	stat, err := dir.Stat()
	if err == nil && (!stat.IsDir() || !privateStorage(dir, stat)) {
		err = errors.New("replay store requires a private directory")
	}
	if err := errors.Join(err, dir.Close()); err != nil {
		return nil, err
	}
	db, err := leveldb.OpenFile(path, &opt.Options{Strict: opt.StrictAll})
	if err != nil {
		return nil, err
	}
	s := &ReplayStore{db: db, capacity: capacity}
	if err := s.prune(time.Now()); err != nil {
		return nil, errors.Join(err, db.Close())
	}
	return s, nil
}

func (s *ReplayStore) Close() error { return s.db.Close() }

func (s *ReplayStore) remember(envelope []byte, expiry, now time.Time) error {
	digest := sha256.Sum256(envelope)
	// Round up so a fractional expiry can never be pruned while its key works.
	if expiry.Nanosecond() != 0 {
		expiry = expiry.Truncate(time.Second).Add(time.Second)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.nextExpiry.IsZero() && !now.Before(s.nextExpiry) {
		if err := s.prune(now); err != nil {
			return err
		}
	}
	seen, err := s.db.Has(digest[:], nil)
	if err != nil {
		return err
	}
	if seen {
		return errReplay
	}
	if s.count >= s.capacity {
		return errReplayFull
	}
	if err := s.db.Put(digest[:], binary.BigEndian.AppendUint64(nil, uint64(expiry.Unix())), syncReplayWrite); err != nil {
		return err
	}
	s.count++
	if s.nextExpiry.IsZero() || expiry.Before(s.nextExpiry) {
		s.nextExpiry = expiry
	}
	return nil
}

func (s *ReplayStore) prune(now time.Time) error {
	var count int
	var nextExpiry time.Time
	var expired leveldb.Batch
	iter := s.db.NewIterator(nil, nil)
	defer iter.Release()
	for iter.Next() {
		if len(iter.Key()) != sha256.Size || len(iter.Value()) != 8 {
			return errors.New("invalid replay store record")
		}
		expiry := time.Unix(int64(binary.BigEndian.Uint64(iter.Value())), 0)
		if !now.Before(expiry) {
			expired.Delete(iter.Key())
			continue
		}
		count++
		if nextExpiry.IsZero() || expiry.Before(nextExpiry) {
			nextExpiry = expiry
		}
	}
	if err := iter.Error(); err != nil {
		return err
	}
	if expired.Len() != 0 {
		if err := s.db.Write(&expired, syncReplayWrite); err != nil {
			return err
		}
	}
	s.count = count
	s.nextExpiry = nextExpiry
	return nil
}
