# Validator authority switch

Replaces the key that sealed block 0 with a new validator set at a checkpoint H.
No reset: block 0, the genesis document and every block up to H are unchanged.

The record is compiled in (`core/authority/networks.go`): chain id, genesis
hash, retired genesis validator, H, and block H's hash, state root and
certificate hash, plus the new public keys. The mainnet record holds
placeholders, so a mainnet node on this build refuses to start until they are
filled in.

Rules: up to H the old rules, and block H must be the pinned one. Above H only
the new set seals, votes and certifies, every block needs a certificate, H+1
must extend the pinned H, and the old key cannot register, approve or revoke.
Snapshots are accepted only at the pinned H.

## Procedure

1. Generate the new key on its host; start it later with `--separate-node-key`
   so peers pin a stable node identity.
2. Stop the producer. H is its final head. Read the values from its stopped
   data dir: `sqc-node export-checkpoint DATA NEW_DIR` (prints height,
   block_hash, votes_hash, state_root). Check the hash on one follower.
3. Fill in the record, build, release.
4. Every follower runs the release with `--authority-network mainnet` and the
   new peer pin. Each one proves H at start-up or refuses to start.
5. Start the new validator on a copy of the chain up to H. If that copy holds
   the old validator's vote journal, clear it on this first start only
   (`--clear-vote-journal`); the node refuses a copied lock above H. It seals H+1.
6. Never run the old key as a validator again.

New nodes join by full replay or from the step 2 archive (`--state-checkpoint`).
Lab: `scripts/validator-join/run-authority-switch.sh`.
