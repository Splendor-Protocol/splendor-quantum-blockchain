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

1. Prepare before the stop: new keys generated on their hosts; each operator
   proves possession by signing a challenge with the new key before its public
   key goes into the record; each new validator's node identity
   (`--separate-node-key`) public key; the release branch with everything except
   the record; follower operators told the window, the new peer pin and the flag.
2. Stop at H: stop every validator of the old set (with one validator, the
   producer). H is the highest height finalized before the stop; a node below
   it syncs up to it from the others with `--vote-only`, which seals nothing.
   Confirm on two followers that their height stays at H.
3. Backup: snapshot every validator's data volume and one follower's before
   anything else. Keep them read-only.
4. Read the checkpoint: `sqc-node export-checkpoint DATA NEW_DIR` on one stopped
   validator prints height, block_hash, votes_hash, state_root. Keep NEW_DIR: it
   is the archive new nodes join from.
5. Verify independently, on a second host: block H's hash and state root from a
   follower other than that validator, and that the exported certificate is a
   valid quorum of H's historical set (on mainnet, the genesis key's vote).
   With several voters, copies of H may carry different valid certificates;
   check the exported one, not equality between nodes.
6. Release: add the record, review it, build, publish. Note the image digest
   (`sha256:...`) in the release; every node deploys that digest, not a tag.
7. Peer pins: give every node the new validators' `URL=PUBKEY` pins; run them
   with `--require-peer-pins`.
8. Roll every node, followers, validators and recovery jobs alike, with
   `--authority-network NAME` in its service definition and the new pins. Each
   one proves block H (with the pinned certificate) at start-up or refuses.
9. Start the new validators on copies of the chain up to H (from the backups in
   step 3), each with its own signer directory: do not reuse another key's vote
   journal (a copied one is refused; `--clear-vote-journal` once, on that first
   start only, if the copy came with it). They seal H+1. Check H+1 on two
   followers: producer, certificate, parent equals the pin.
10. Never run the old key as a validator again. Retiring it changes its
    consensus role only: funds at its wallet address stay spendable by whoever
    holds that key. Moving or securing them is a separate custody task.

## Recovery

- "authority checkpoint not proven" at start-up: the database holds another
  block H, block H with another certificate, or blocks above H made under the
  old rules. Rebuild chain and state: empty chain and state directories,
  `--state-checkpoint NEW_DIR --checkpoint-block-hash ... --checkpoint-votes-hash
  ...`, the genesis document and pins `--genesis`, `--genesis-doc-hash`,
  `--genesis-hash`, and the same flag. The archive holds no earlier blocks; keep
  a full-history node for history.
- Rebuilding a validator that has signed above H: stop every instance of it and
  keep its vote journal, its sidecar files and its node identity; rebuild chain
  and state only. Never clear a journal this key wrote, and never keep
  `--clear-vote-journal` in a service definition.
- A sole validator restarted with a vote lock but no saved block body holds
  (it will not sign another value at that height). If that block was never
  broadcast, start it once with `--clear-vote-journal-at-height` for that height.
- A node still on the old binary stops at H, or follows an old-key fork if one
  reaches it. Upgrade it; if it applied any block above H, rebuild it as above.
- Wrong values in a release: keep every node halted on the pinned history,
  correct the record and release again. Do not roll back to the old binary: under
  the old rules the old key is accepted again. A valid but unintended public key
  is not caught by any check, hence the possession proof in step 1.

## Membership after cutover (not implemented, decision needed)

A. **Epoch records (recommended).** Each change of the voting set is a new
   record entry: an activation height Hn and the new set, shipped in a release
   before Hn. Unlike H, Hn needs no stop: the current set certifies every block
   up to Hn, and the entry is anchored to the already pinned checkpoint. Pros:
   small change, every set reviewed before use. Cons: a release and a
   coordinated roll per change; no on-chain entry. Code: the record holds a
   list of (height, set) entries and the executor picks the one for a height.

B. **Registry hand-over with set-signed admission.** Above H, approve and revoke
   need k-of-n signatures of the current set (two-key approval); the registry
   becomes the voting set once it holds m members admitted after H; the old key
   stays excluded. Pros: on-chain, no release per change. Cons: largest
   consensus change (staking admission, set selection, hand-over height), needs
   its own fork and review. Code: staking module, executor set selection and a
   new fork.

C. **Hybrid.** The registry handles candidacy and bonds (approve by the
   current set); a release promotes candidates to voters as in A. Pros: bonds and
   candidates on-chain, promotion still reviewed. Cons: two mechanisms, still a
   release per promotion. Code: A plus a staking approval rule.

## Devnet rehearsal (to run after the go)

Voters: the devnet node and the 3 spot servers, four new keys, quorum 3.

1. Build the PR image and note its digest. Generate four keys and node
   identities, one per host.
2. Stop every validator and settle H as in cutover step 2. With several voters,
   copies of H can carry different valid certificates: export from one node,
   verify that certificate (cutover step 5), then rebuild the other nodes' chain
   and state from its archive, keeping their journals (this rehearses recovery).
3. Backup before any rebuild, as in cutover step 3.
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
