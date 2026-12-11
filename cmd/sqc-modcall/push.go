package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"time"

	"github.com/splendor-protocol/splendor-quantum-blockchain/core/types"
	"github.com/splendor-protocol/splendor-quantum-blockchain/network"
)

// cmdPush is a lab probe: it reads an already sealed block from one node
// (GET --from/block/--height) and pushes it, unchanged, to --target over the
// sealed peer channel, the path a peer's block push takes. It models a sender
// that holds the cluster write-plane token (--auth-token) and has the target
// pinned, so the target judges the block itself rather than the credential.
// It prints the target's answer and exits 0 when the target REFUSES the block,
// non-zero when it accepts it. Loopback and private targets are allowed: it is
// a lab tool.
func cmdPush(args []string) error {
	f := parseFlags(args)
	from, err := f.need("from")
	if err != nil {
		return err
	}
	target, err := f.need("target")
	if err != nil {
		return err
	}
	hs, err := f.need("height")
	if err != nil {
		return err
	}
	height, err := strconv.ParseUint(hs, 10, 64)
	if err != nil {
		return fmt.Errorf("--height: %w", err)
	}
	var b types.Block
	if err := getJSON(fmt.Sprintf("%s/block/%d", from, height), &b); err != nil {
		return fmt.Errorf("read block %d from %s: %w", height, from, err)
	}
	body, err := json.Marshal(&b)
	if err != nil {
		return err
	}
	network.AllowPrivatePeers = true
	ids := network.NewIdentityCache()
	doc, err := ids.Get(target)
	if err != nil {
		return fmt.Errorf("target identity: %w", err)
	}
	payload, err := json.Marshal(network.SealedRequest{Token: f.or("auth-token", ""), Kind: network.KindBlock, Body: body})
	if err != nil {
		return err
	}
	env, err := network.Seal(doc, payload)
	if err != nil {
		return err
	}
	wire, err := network.MarshalEnvelope(env)
	if err != nil {
		return err
	}
	client := &http.Client{Timeout: 10 * time.Second, Transport: network.SafeTransport(10 * time.Second)}
	resp, err := client.Post(target+network.PathSealed, "application/json", bytes.NewReader(wire))
	if err != nil {
		return err
	}
	answer, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
	_ = resp.Body.Close()
	fmt.Printf("pushed block height=%d hash=%x producer=%s from=%s target=%s\nHTTP %d %s\n",
		height, b.Hash[:8], b.Header.ValidatorAddr, from, target, resp.StatusCode, bytes.TrimSpace(answer))
	switch resp.StatusCode {
	case http.StatusOK, http.StatusAccepted:
		return fmt.Errorf("THE BLOCK WAS ACCEPTED by %s", target)
	case http.StatusUnauthorized:
		return fmt.Errorf("the target refused the credential, not the block: check --auth-token")
	}
	return nil
}
