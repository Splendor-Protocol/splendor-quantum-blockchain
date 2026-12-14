package consensus

import (
	"encoding/hex"
	"os"
	"path/filepath"
	"testing"

	"github.com/splendor-protocol/splendor-quantum-blockchain/core/types"
)

// blockWrites makes every write that ends at path fail until the returned
// function runs: neither a file nor a rename can replace a full directory.
func blockWrites(t *testing.T, path string) (allow func()) {
	t.Helper()
	if err := os.MkdirAll(filepath.Join(path, "x"), 0o700); err != nil {
		t.Fatal(err)
	}
	return func() {
		t.Helper()
		if err := os.RemoveAll(path); err != nil {
			t.Fatal(err)
		}
	}
}

// A lock without its body stops a sole validator for good: it may sign nothing
// else at that height and cannot rebuild the block. Each case leaves the disk
// as a process that died between the lock and the body's final place would.
func TestLockedBodySurvivesACrashBeforeItIsSaved(t *testing.T) {
	const height = 5
	kinds := map[string]struct {
		rounds bool
		cast   func(*BFTEngine, *types.Block, uint32) (*Vote, error)
	}{
		"single vote": {false, (*BFTEngine).castVote},
		"precommit": {true, func(e *BFTEngine, b *types.Block, round uint32) (*Vote, error) {
			return e.castPrecommit(b, round, round)
		}},
	}
	for name, kind := range kinds {
		for _, tc := range []struct {
			name           string
			retry, restart bool // a second vote for the same block whose lock write fails, after a restart or not
		}{
			{name: "crash"},
			{name: "failed lock in the next round", retry: true},
			{name: "crash, then failed lock in the next round", retry: true, restart: true},
		} {
			t.Run(name+"/"+tc.name, func(t *testing.T) {
				set, keys := testSet(t, 1)
				path := filepath.Join(t.TempDir(), "vote-journal.json")
				var committed *types.Block
				start := func() *BFTEngine {
					t.Helper()
					j, err := OpenVoteJournal(path)
					if err != nil {
						t.Fatal(err)
					}
					cfg := BFTConfig{VoteJournal: j, OnCommit: func(b *types.Block) error { committed = b; return nil }}
					if kind.rounds {
						cfg.RoundsV1 = alwaysRounds
					}
					eng := engineFor(t, set, keys, 0, cfg)
					eng.SetHeight(height)
					return eng
				}

				eng := start()
				body := proposalAt(t, set, keys, height, 0, 1).Block
				allowSave := blockWrites(t, path+".proposal")
				if _, err := kind.cast(eng, body, 0); err != nil {
					t.Fatal(err)
				}
				if tc.restart {
					allowSave()
					eng = start()
				}
				if tc.retry {
					allowLock := blockWrites(t, path+".tmp")
					if _, err := kind.cast(eng, body, 1); err == nil {
						t.Fatal("voted without recording the lock")
					}
					allowLock()
				}
				if !tc.restart {
					allowSave()
				}

				eng = start()
				locked := eng.LockedProposal()
				if locked == nil || locked.Hash != body.Hash {
					t.Fatal("the restarted validator is locked on a block it no longer has")
				}
				eng.handleProposal(&pendingProposal{block: locked, local: true})
				if committed == nil || committed.Hash != body.Hash {
					t.Fatal("the restarted validator did not finish the locked block")
				}
			})
		}
	}
}

// A body that cannot be written holds the vote back, before any lock exists,
// so the same validator votes normally as soon as the disk accepts it.
func TestNoVoteWhileItsBodyCannotBeSaved(t *testing.T) {
	set, keys := testSet(t, 1)
	path := filepath.Join(t.TempDir(), "vote-journal.json")
	j, err := OpenVoteJournal(path)
	if err != nil {
		t.Fatal(err)
	}
	eng := engineFor(t, set, keys, 0, BFTConfig{VoteJournal: j})
	eng.SetHeight(5)
	body := proposalAt(t, set, keys, 5, 0, 1).Block
	allow := blockWrites(t, j.stagedPath(hex.EncodeToString(body.Hash[:])))
	if _, err := eng.castVote(body, 0); err == nil {
		t.Fatal("voted for a block whose body was not saved")
	}
	if _, _, _, ok := j.Last(); ok {
		t.Fatal("a lock was recorded without its body")
	}
	allow()
	if _, err := eng.castVote(body, 0); err != nil {
		t.Fatal(err)
	}
}

// A refused vote for another block leaves the lock and its body alone, and the
// body it staged does not stay on disk after the next lock.
func TestRefusedVoteKeepsTheLockedBody(t *testing.T) {
	set, keys := testSet(t, 1)
	path := filepath.Join(t.TempDir(), "vote-journal.json")
	j, err := OpenVoteJournal(path)
	if err != nil {
		t.Fatal(err)
	}
	eng := engineFor(t, set, keys, 0, BFTConfig{VoteJournal: j})
	first := proposalAt(t, set, keys, 5, 0, 1).Block
	if _, err := eng.castVote(first, 0); err != nil {
		t.Fatal(err)
	}
	if _, err := eng.castVote(proposalAt(t, set, keys, 5, 1, 2).Block, 1); err == nil {
		t.Fatal("voted for a second block at a locked height")
	}
	if got, ok := j.LoadProposal(); !ok || got.Hash != first.Hash {
		t.Fatal("the refused vote replaced the locked body")
	}
	next := proposalAt(t, set, keys, 6, 0, 3).Block
	if _, err := eng.castVote(next, 0); err != nil {
		t.Fatal(err)
	}
	left, err := filepath.Glob(path + ".proposal*")
	if err != nil {
		t.Fatal(err)
	}
	if len(left) != 1 {
		t.Fatalf("bodies left on disk: %v, want only the locked one", left)
	}
	if got, ok := j.LoadProposal(); !ok || got.Hash != next.Hash {
		t.Fatal("the new lock has no body")
	}
}
