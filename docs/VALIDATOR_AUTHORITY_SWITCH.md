# Validator authority switch

Replaces the key that sealed block 0 with a new validator set at a checkpoint H.
No reset: block 0, the genesis document and every block up to H are unchanged.

Every build carries the records of the networks that have switched: devnet
(H = 6139085) and testnet (H = 7768427). Mainnet has none. A cutover release adds
one complete, reviewed record to `core/authority/networks.go`: chain id, genesis hash, retired
genesis validator, H, and block H's hash, state root and certificate hash, plus
the new public keys. A node started with `--authority-network NAME` refuses to
start unless its binary carries that record and its chain matches it.

Rules: up to H the old rules, and block H must be the pinned block with the
pinned certificate. Above H only the new set proposes, votes and certifies,
every block needs a certificate, H+1 must extend the pinned H, and the old key
cannot register. `/status` reports `validator_set_source`, `voting_set` and the
quorum.

Scope: a fixed-set emergency switch. Above H the voters are exactly the pinned
record. Only they may approve or revoke registrations, and an approval grants no
vote. Adding voters is a separate governance release (issue #121).

More than one voter needs `bft_rounds_v1` in force at H+1: without it, a leader
lost in the middle of a round can stop the set until it returns.

## Cutover

1. Prepare, before the stop.
   - Each operator generates the new key on its host (`sqc-wallet generate -o
     NEW.sqwallet`) and proves possession by signing a challenge. Only the
     public key (`sqc-wallet pubkey -w NEW.sqwallet`) goes into the record.
   - Each new validator gets a node identity of its own: start its node once
     without `--validator`, which creates `node_identity.key`, and read the pin:
     `curl -fsS URL/p2p/identity | python3 -c "import base64,json,sys;print(base64.b64decode(json.load(sys.stdin)['node_pubkey']).hex())"`
   - Have the release branch ready except for the record. Tell follower operators
     the window, the flag and the new pins.
   - Measure the archive size and disk space needed for a rebuild before the
     stop. Export and import each default to a 1 GiB limit for the unpacked
     `leaves.jsonl` file. Set `ARCHIVE_MAX_BYTES` above the measured size of that
     file with room for growth, and check that each recovery host has space for
     the archive, the retained databases and the rebuilt databases.
2. Stop every old validator. H is the highest block finalized before the stop.
3. Snapshot every validator's data volume and one follower's. Keep them read-only.
4. Run `sqc-node export-checkpoint --max-bytes "$ARCHIVE_MAX_BYTES" DATA NEW_DIR`
   on one stopped validator. It prints `height`, `block_hash`, `votes_hash`,
   `state_root` and `leaf_file_bytes`. NEW_DIR is the archive new nodes join from.
   Share `leaf_file_bytes` with follower operators so they can set
   `--checkpoint-max-bytes` at or above that value. For a compressed download,
   publish its download size and checksum separately.
5. Bring two followers to H, usually they stand at H-1. Restart that validator's
   node without `--validator` and with `--validator-pubkey-hex GENESIS_KEY`. Do
   not use `--vote-only`: it still signs. As a follower the node has a new
   identity, so read its pin as in step 1 and give it to its peers. Confirm that
   nobody passes H.
6. Verify on a second host. `/status` of the exporting node and of a follower
   shows height H and `head_qc_valid: true`. Stop the follower and export it with
   the same `--max-bytes` value. block_hash and state_root must match. votes_hash
   may differ when the old set had several voters. The record pins the exported
   archive's.
7. Add the record, review it, build and publish. Every node deploys the image by
   digest (`sha256:...`), not by tag.
8. Roll every follower and recovery job with `--authority-network NAME`, the new
   validators' pins (`--peer-pin URL=HEX`) and `--require-peer-pins`. Each one
   proves block H at start-up or refuses to start.
9. Start the new validators, each on a host that followed the chain to H, or on
   a copy from a stopped node at H. Copy only `chain/` and `state/` (`txindex/`
   too, to keep old receipts), never another node's `node_identity.key` or
   `vote-journal.json*`. Flags:
   `--validator --wallet NEW.sqwallet --wallet-pass-file FILE --separate-node-key
   --validator-pubkey-hex GENESIS_KEY`, plus those of step 8.
10. Check H+1 on two followers: its parent is the pin, its producer and voters
    are in the new set. `/status` shows `validator_set_source:
    authority_amendment`, the new `voting_set` and `head_qc_valid: true`.
11. Never run the old key as a validator again. Funds at its wallet address stay
    spendable by whoever holds it. Moving them is a separate custody task.

Whenever a signer restarts, restart the followers that relay transactions to it
afterwards. Until then a follower loses the next transaction it relays and
refuses that sender's later ones.

## Recovery

- To re-export a published checkpoint, work from a stopped copy whose
  committed state is at H. Pass `--expect-height H --expect-block-hash HASH
  --expect-votes-hash HASH` to `export-checkpoint` with the published pins.
  The command checks the committed head before creating the archive. Keeping
  block H in a database that has advanced past H is insufficient because the
  export reads the current committed state.
- "authority checkpoint not proven" at start-up: the database holds another
  block H, another certificate, or blocks above H made under the old rules.
  Rebuild it from the archive into empty `chain/` and `state/`:
  `--state-checkpoint NEW_DIR --checkpoint-max-bytes "$ARCHIVE_MAX_BYTES"
  --checkpoint-block-hash HASH
  --checkpoint-votes-hash HASH --genesis FILE --genesis-doc-hash HASH
  --genesis-hash HASH --peer URL`, with the same `--authority-network`. Use
  the checkpoint and genesis pins on every rebuild. A validator also needs
  a peer. The archive holds no earlier blocks, so keep a full-history node.
- Rebuilding a validator that has signed above H: stop every instance of it, keep
  its own latest `vote-journal.json*` and `node_identity.key`, and rebuild only
  `chain/` and `state/`. Never clear a journal this key wrote, and never keep
  `--clear-vote-journal` in a service definition.
- A node still on the old binary stops at H, or follows an old-key fork if one
  reaches it. Upgrade it. If it applied any block above H, rebuild it as above.
- Wrong values in a release: keep every node halted on the pinned history,
  correct the record and release again. Do not roll back to the old binary, which
  accepts the old key again. No check catches a valid but unintended public key,
  hence the possession proof in step 1.

## Rehearsal

Local: `scripts/validator-join/run-authority-switch.sh` (one voter), and with
`VOTERS=4 SHAPE=hardened` (four voters, quorum 3).

On four hosts, with four new keys and a record that never enters the mainnet
release, follow the cutover steps and also:

1. Rebuild the other nodes from the exporting node's archive, keeping their
   journals. Copies of H may carry different valid certificates.
2. Restart one validator at H before the set starts, and one at H+1 after.
3. Join a fresh follower from the archive, and one by full replay.
4. Stop one voter: the other three keep finalizing. Restart it, it catches up.

Pass: above H the four keys alone seal and certify every block, `/status` shows
them as `voting_set`, and all nodes agree on every height.
