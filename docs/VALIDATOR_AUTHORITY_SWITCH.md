# Validator authority switch at a pinned checkpoint

How a running network replaces the key that sealed its block 0 with a new
validator set, without a reset: every block, balance and the genesis document
stay as they are. The code is `core/authority` (the record), the executor rule
in `core/block/authority.go`, and its call sites in consensus, network, RPC and
snapshot import.

## The rule

A compiled-in **authority amendment** names, for one network:

| Field | Meaning |
|---|---|
| `chain_id`, `genesis_hash`, `genesis_validator` | the network, as `/status` and `/block/0` report it today |
| `height` (H) | the last block sealed under the historical rules |
| `block_hash`, `state_root` | block H's hash and the state root it commits |
| `validators` | the replacement ML-DSA-65 public keys |

- **Heights 1..H**: the historical rules, unchanged, plus one condition: block H
  must be exactly the pinned block. A node whose database holds blocks at or
  above H must prove the pin when it starts, or it stops.
- **Heights above H**: only the replacement set may propose, vote, certify or be
  selected as producer. Block H+1 must name the pinned block H as its parent.
  Every block needs a quorum certificate, even from a one-member set. The
  retired genesis key holds no membership, vote or admission power (it may not
  `register`, `approve` or `revoke`, and may not be approved). The registry is
  not consulted for who seals: an empty, small, stale or unreadable registry
  cannot bring the retired key back.
- **Snapshots**: only the pinned checkpoint is accepted (height H, block hash and
  state root, the root recomputed from the leaves). Every later block is
  verified one by one. Live peer state sync above H is refused at once.

A matching record with a missing or inconsistent value refuses to start.
`--authority-network NAME` makes a node refuse to start unless this binary
carries a complete amendment for NAME and the node's chain matches it.

The mainnet record in `core/authority/networks.go` carries placeholders: a
mainnet node on a build with placeholders refuses to start.

## Procedure

Prepare everything that does not depend on H first, so the network is halted
only for the time it takes to fill in four values, build and roll.

1. **Replacement key.** Generate it on the host that will run it
   (`sqc-wallet generate`). Only its public key hex leaves that host. Start the
   new validator with `--separate-node-key` so its P2P identity is a separate
   persisted key; record that identity's public key for follower pins.
2. **Followers.** Tell every follower operator (RPC nodes, indexer, explorer,
   exchange) the window, the new peer pin, and that they must run the new
   binary with `--authority-network mainnet` before the network resumes.
   `--require-peer-pins` is recommended so a node never dials a peer it was
   not told about.
3. **Choose H by stopping the producer.** Stop the sole producer cleanly. H is
   its final head. Read the values from its stopped data directory:

   ```sh
   sqc-node export-checkpoint /path/to/data /path/to/new-archive-dir
   # height=H block_hash=... votes_hash=... state_root=...
   ```

   Cross-check `block_hash` against `/block/H` on at least one independent
   follower. The archive directory is also the checkpoint new joiners import.
4. **Release.** Fill `Height`, `BlockHash`, `StateRoot` and `Validators` in the
   mainnet record, build, test, tag.
5. **Roll followers** to the release with `--authority-network mainnet` and the
   new peer pin. Each one proves the pin at start-up.
6. **Start the replacement validator** on a data directory that holds the chain
   up to H (a copy of a follower's, or of the stopped producer's) with the new
   wallet. It seals H+1 on the pinned parent with its own certificate.
7. **Retire the old key.** Never run it again as a validator on the old rules:
   any node that did would only fork itself and anyone still on the old binary.
   SPLD held at the old validator address stays spendable by whoever holds that
   key; move it before step 3 if it matters.

New nodes join by full replay (any `--genesis-hash` or
`--validator-pubkey-hex` pin selects the amendment), or from the archive of
step 3:

```sh
sqc-node --state-checkpoint DIR --checkpoint-block-hash H_HASH \
  --checkpoint-votes-hash VOTES_HASH --genesis ... --genesis-doc-hash ... \
  --genesis-hash ... --authority-network mainnet --peer ...
```

## What can go wrong

| Case | Result |
|---|---|
| A follower applied a block above H sealed by the old key (it stayed on the old binary while someone fed it one) | it refuses to start on the release; rebuild it from the step 3 archive |
| A follower still on the old binary | it cannot apply the replacement validator's H+1 and stops at H, or follows an old-key fork if one reaches it |
| Values typed wrong in the record | every node refuses at start-up or at block H; nothing above H is ever accepted |
| The replacement validator's data directory is below H | it syncs to H from peers, proves the pin, then seals |

## Testing

- Unit tests: `core/authority`, `core/block` (`TestAuthority*`,
  `TestVerifyAuthorityCheckpointAtStartup`), `consensus`
  (`TestEngineAppliesTheAuthorityAmendmentPerHeight`), `network`
  (`TestVerifyBlockProducerAtDropsTheGenesisShortcutAboveTheCheckpoint`), `vm`
  (`TestRetiredGenesisValidatorHoldsNoAdmissionPower`), `cmd/node`.
- Multi-node lab on real processes:
  `scripts/validator-join/run-authority-switch.sh` (`SHAPE=mainnet` or
  `SHAPE=hardened`). It builds `sqc-node` with `-tags authoritylab`, the only
  build that reads a lab amendment from `SQC_AUTHORITY_LAB_FILE`.
