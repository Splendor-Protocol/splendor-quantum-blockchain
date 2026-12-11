# Validator authority switch

Replaces the key that sealed block 0 with a new validator set at a checkpoint H.
No reset: block 0, the genesis document and every block up to H are unchanged.

Ordinary builds carry no switch record. The cutover release adds one complete,
reviewed record to `core/authority/networks.go`: chain id, genesis hash, retired
genesis validator, H, and block H's hash, state root and certificate hash, plus
the new public keys. A node started with `--authority-network NAME` refuses to
start unless its binary carries that record and its chain matches it.

Rules: up to H the old rules, and block H must be the pinned block with the
pinned certificate (one check on apply, replay, restart and snapshot). Above H
only the new set proposes, votes and certifies, every block needs a certificate,
H+1 must extend the pinned H, and the old key cannot register, approve or
revoke. `/status` reports `validator_set_source`, `voting_set` and the quorum.

## Cutover

1. Prepare before the stop: new key generated on its host; the new validator's
   node identity (`--separate-node-key`) public key; the release branch with
   everything except the record; follower operators told the window, the new
   peer pin and the flag.
2. Stop at H: stop the sole producer cleanly. H is its final head. Confirm on
   two followers that their height stays at H.
3. Backup: snapshot the producer's data volume and one follower's before
   anything else. Keep them read-only.
4. Read the checkpoint: `sqc-node export-checkpoint DATA NEW_DIR` on the stopped
   producer prints height, block_hash, votes_hash, state_root. Keep NEW_DIR: it
   is the archive new nodes join from.
5. Verify independently: on a second host, read `/block/H` from a follower other
   than the producer and compare hash, state root and `qc_root` with step 4.
6. Release: add the record, review it, build, publish. Note the image digest
   (`sha256:...`) in the release; every node deploys that digest, not a tag.
7. Peer pins: give every follower the new validator's `URL=PUBKEY` pin; run
   followers with `--require-peer-pins`.
8. Roll followers with `--authority-network NAME` and the new pin. Each one
   proves block H at start-up or refuses.
9. Start the new validator on a copy of the chain up to H (backup from step 3).
   If the copy holds the old validator's vote journal, clear it on this first
   start only (`--clear-vote-journal`). It seals H+1. Check H+1 on two
   followers: producer, certificate, parent equals the pin.
10. Never run the old key as a validator again. Retiring it changes its
    consensus role only: funds at its wallet address stay spendable by whoever
    holds that key. Moving or securing them is a separate custody task.

## Recovery

- "authority checkpoint not proven" at start-up: the database holds another
  block H, block H with a different certificate, or blocks above H made under
  the old rules. Rebuild it: empty data dir, `--state-checkpoint NEW_DIR
  --checkpoint-block-hash ... --checkpoint-votes-hash ...`, same pins and flag.
- A node still on the old binary stops at H, or follows an old-key fork if one
  reaches it. Upgrade it; if it applied any block above H, rebuild it as above.
- Wrong values in a release: nodes refuse at start-up or at block H and nothing
  above H is accepted. Fix the record and release again.
- Way back: until the new validator seals H+1, followers can return to the old
  binary. After H+1 there is no way back to the old rules.

## Membership after cutover (not implemented, decision needed)

A. **Epoch records (recommended).** Each change of the voting set is a new
   record entry (height Hn, new set) shipped in a release before Hn. Pros:
   smallest change, same mechanism as H, every set reviewed before use. Cons: a
   release and coordinated roll per change; no on-chain entry. Code: the record
   becomes a list of epochs and the executor picks the epoch for a height
   (about 100 lines plus tests).

B. **Registry hand-over with set-signed admission.** Above H, approve and revoke
   need k-of-n signatures of the current set (two-key approval); the registry
   becomes the voting set once it holds m members admitted after H; the old key
   stays excluded. Pros: on-chain, no release per change. Cons: largest
   consensus change (staking admission, set selection, hand-over height), needs
   its own fork and review. Code: staking module, executor set selection and a
   new fork (several hundred lines).

C. **Hybrid.** The registry handles candidacy and bonds (approve by the
   current set); a release promotes candidates to voters as in A. Pros: bonds and
   candidates on-chain, promotion still reviewed. Cons: two mechanisms, still a
   release per promotion. Code: A plus a staking approval rule (about 150 lines).

## Devnet rehearsal (to run after the go)

Voters: the devnet node and the 3 spot servers, four new keys, quorum 3.

1. Build the PR image and note its digest. Generate four keys and node
   identities, one per host.
2. Stop every validator at the same height H. With several voters, nodes can
   hold different valid certificates for H: export from one node, and rebuild
   the others from its archive (this rehearses follower recovery).
3. Backup, export and independent check as in steps 3 to 5 above.
4. Build a rehearsal release with a devnet record (never in the mainnet
   release), deploy by digest with `--authority-network devnet`.
5. Restart one validator at H before the set starts, and one at H+1 after.
6. Join a fresh follower from the H archive, and one by full replay.
7. Stop one of the four voters: the other three keep finalizing; restart it and
   check it catches up.
8. Pass: above H every block is sealed and certified by the four keys only,
   `/status` shows `validator_set_source=authority_amendment` and the four keys,
   all nodes agree on every height.

Local equivalent: `VOTERS=4 SHAPE=hardened scripts/validator-join/run-authority-switch.sh`.
