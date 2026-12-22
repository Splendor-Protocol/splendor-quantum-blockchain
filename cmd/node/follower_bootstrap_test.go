package main

import (
	"strings"
	"testing"
)

func TestValidateFollowerBootstrap(t *testing.T) {
	pin := [32]byte{1}
	base := followerBootstrap{
		chainEmpty:     true,
		peers:          []string{"https://peer.example"},
		genesisHash:    &pin,
		genesisDocHash: &pin,
	}
	if err := validateFollowerBootstrap(base); err != nil {
		t.Fatalf("pinned follower rejected: %v", err)
	}

	missingAuth := base
	missingAuth.genesisHash = nil
	if err := validateFollowerBootstrap(missingAuth); err == nil || !strings.Contains(err.Error(), "--genesis-hash") {
		t.Fatalf("missing trust anchor: %v", err)
	}

	unpinned := base
	unpinned.genesisDocHash = nil
	if err := validateFollowerBootstrap(unpinned); err == nil || !strings.Contains(err.Error(), "genesis") {
		t.Fatalf("unpinned peer genesis: %v", err)
	}

	local := unpinned
	local.localGenesis = "/etc/sqc/genesis.json"
	if err := validateFollowerBootstrap(local); err != nil {
		t.Fatalf("local genesis document rejected: %v", err)
	}

	pins := base
	pins.requirePeerPins = true
	if err := validateFollowerBootstrap(pins); err == nil || !strings.Contains(err.Error(), "--peer-pin") {
		t.Fatalf("required pins with none supplied: %v", err)
	}

	restart := missingAuth
	restart.chainEmpty = false
	if err := validateFollowerBootstrap(restart); err != nil {
		t.Fatalf("initialized follower rejected on restart: %v", err)
	}
}
