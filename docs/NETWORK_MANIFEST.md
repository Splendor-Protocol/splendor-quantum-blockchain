# Network identity manifest

The compiled chain ID and block-0 hash identify the network. An operator
also needs the current genesis document, fork schedule and peer identity.
Those values can change while the chain keeps the same history.

Follower start: [`RPC_NODE.md`](RPC_NODE.md). API field names:
[`RPC_API.md`](RPC_API.md).

## Immutable genesis (verified)

The compiled [authority records](../core/authority/networks.go) bind each
chain ID to its block-0 hash. Use the [observed network status](NETWORK_STATUS.md)
to compare a live endpoint with these identities.

| Network | Chain ID | Block 0 (`--genesis-hash`) |
| --- | --- | --- |
| Mainnet | `splendor-quantum-1` | `d865193d3bd88fb4446626940e63b5658275342a0153638079cf9e962332a257` |
| Testnet | `splendor-quantum-testnet-1` | `324d7f561493ae6d08062288cb99adfbb3f83297d352b783f611171251a1289f` |
| Devnet | `splendor-quantum-devnet-1` | `7eebab40716e1f884a331b8902ee99d447ff4f98c8479d56a7e0f1a94c7ac04c` |

The genesis document includes the fork schedule. Use the independently
confirmed document for the intended network. The repository template
`genesis-production.json` is for local setup.

## Operator inputs

See the [dated observations](RPC_NODE.md#observed-public-pins-2027-01-02-ist)
and re-derive them before use. Confirm the document and peer identity
with a separate trusted source.

| Input | Flag or check |
| --- | --- |
| Genesis document hash | `--genesis-doc-hash` from `sqc-node genesis-hash <file>` |
| Peer URL and identity | `--peer` and `--peer-pin URL=HEX` using the ML-DSA-65 key served by `/p2p/identity` |
| Release commit | Compare `/status.commit` with the release tag. Verify a container digest separately. |
| Authority record | `--authority-network mainnet`, `testnet` or `devnet` for the matching chain |

`--require-peer-pins` refuses trust-on-first-use once the identity hex is
known. Do not use `--trust-peer-genesis` for a mainnet join.

## Mutable: fork schedule

The fork schedule is **not** part of immutable genesis. It is the map
`/status.forks` (`name → activation height`) on a live node. Nodes that
disagree about an activation height do not fail at start-up — they split
at that height.

Read the schedule from `/status.forks` on an independently verified RPC
(see the [status snapshot](NETWORK_STATUS.md)). Do not copy a schedule from
`genesis-production.json`. Adopting a new fork on an existing chain is
`--allow-fork-extension` and is a network-wide decision, not a join-time
pin.

## What this file is not

- Not a hardware spec.
- Not a validator-admission announcement.
- Not a substitute for comparing a shared height's block `hash` and
  `header.state_root` after sync.
