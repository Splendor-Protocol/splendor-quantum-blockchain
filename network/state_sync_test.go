package network

import (
	"bytes"
	"strings"
	"testing"
	"time"

	qcrypto "github.com/splendor-protocol/splendor-quantum-blockchain/core/crypto"
	"github.com/splendor-protocol/splendor-quantum-blockchain/core/state"
	"github.com/splendor-protocol/splendor-quantum-blockchain/core/types"
)

func TestRemainingRequestTimeoutUsesOverallBudget(t *testing.T) {
	now := time.Date(2026, 9, 17, 0, 0, 0, 0, time.UTC)
	deadline := now.Add(15 * time.Minute)
	if got := remainingRequestTimeout(deadline, 3*time.Minute, now); got != 3*time.Minute {
		t.Fatalf("plenty of budget: got %s, want per-request cap", got)
	}
	if got := remainingRequestTimeout(deadline, 3*time.Minute, deadline.Add(-30*time.Second)); got != 30*time.Second {
		t.Fatalf("near deadline: got %s, want remaining 30s (not another full 3m)", got)
	}
	if got := remainingRequestTimeout(deadline, 3*time.Minute, deadline.Add(time.Second)); got != 0 {
		t.Fatalf("past deadline: got %s, want 0", got)
	}
}

func TestChunkedSnapshotReauthenticatesStagedHead(t *testing.T) {
	pub, priv, err := qcrypto.GenerateKeypair()
	if err != nil {
		t.Fatal(err)
	}
	leaves := []types.StateLeaf{{Key: []byte("key"), Value: []byte("value")}}
	head := types.GenesisBlock(qcrypto.DeriveAddress(pub), state.SnapshotRoot(leaves), 1)
	head.Hash, err = head.ComputeVotedHash()
	if err != nil {
		t.Fatal(err)
	}
	if err := head.SignBlock(priv); err != nil {
		t.Fatal(err)
	}
	fetcher := NewBlockFetcher(SyncConfig{ValidatorPubKey: pub.Bytes(), Identities: &IdentityCache{}})
	for _, tc := range []struct {
		name    string
		done    bool
		corrupt bool
	}{
		{"completed", true, false},
		{"completed with changed signature", true, true},
		{"partial with changed signature", false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			staged := *head
			if tc.corrupt {
				staged.ValidatorSignature = bytes.Clone(head.ValidatorSignature)
				staged.ValidatorSignature[0] ^= 1
			}
			d, err := state.OpenSnapshotDownload(dir, 0)
			if err != nil {
				t.Fatal(err)
			}
			if err := d.AcceptHead(&staged, head.Header.Height); err != nil {
				t.Fatal(err)
			}
			if err := d.AppendPage(leaves, leaves[0].Key, tc.done, "session"); err != nil {
				t.Fatal(err)
			}
			d, err = state.OpenSnapshotDownload(dir, 0)
			if err != nil {
				t.Fatal(err)
			}
			err = fetcher.fetchChunkedInto("snapshot-peer", 0, d)
			if tc.corrupt {
				if err == nil || !strings.Contains(err.Error(), "download staging") {
					t.Fatalf("resume with changed signature = %v, want staged authentication error", err)
				}
			} else if err != nil {
				t.Fatalf("reuse completed authenticated download: %v", err)
			}
		})
	}
}
