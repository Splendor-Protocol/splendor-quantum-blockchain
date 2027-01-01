# Public network status

This snapshot records what the public RPCs reported at the time shown.
For a fresh observation, use [mainnet](https://quantum-rpc.splendor.org/status),
[testnet](https://quantum-rpc-testnet.splendor.org/status) or
[devnet](https://quantum-rpc-devnet.splendor.org/status). The [network manifest](NETWORK_MANIFEST.md)
explains the identity pins. The [authorization paper](VALIDATOR_AUTHORIZATION.md)
explains which actions need two signatures.

<!-- tiers:begin -->
Observed at **2027-01-01T21:35Z** using `npm run readme:tiers`. The command reads
`/status`, `/block/0`, the reported head block and `/idx/v1/health`.

| | Devnet | Testnet | Mainnet |
|---|---|---|---|
| Purpose | Sandbox for candidate builds | Release rehearsal | Production with real balances |
| Node RPC | `https://quantum-rpc-devnet.splendor.org` | `https://quantum-rpc-testnet.splendor.org` | `https://quantum-rpc.splendor.org` |
| Indexer read API | `https://quantum-rpc-devnet.splendor.org/idx/v1` | `https://quantum-rpc-testnet.splendor.org/idx/v1` | `https://quantum-rpc.splendor.org/idx/v1` |
| Explorer | `https://quantum-devnet-explorer.splendor.org` | `https://quantum-testnet-explorer.splendor.org` | `https://quantum-explorer.splendor.org` |
| Faucet | `https://quantum-faucet.splendor.org` | `https://quantum-faucet.splendor.org` | none, by design |
| Chain id | `splendor-quantum-devnet-1` | `splendor-quantum-testnet-1` | `splendor-quantum-1` |
| Node image / commit | `sqc-node:v1.6.0` / `3f945dd83a0d` | `sqc-node:v1.6.0` / `3f945dd83a0d` | `sqc-node:mainnet-switch-5908121-6c03840` / `6c03840583f0` |
| Indexer image | `sqc-indexer:v0.3.8` | `sqc-indexer:v0.3.8` | `sqc-indexer:v0.3.8` |
| Height | 7,409,549 | 9,244,668 | 7,306,325 |
| Fork schedule (`/status.forks`) | `bft_rounds_v1`, `exchange_v1`, `module_revert_v1`, `modules_v2`, `multi_validator`, `qrc1155_v1`, `qrc20_v2`, `validators_admission_v1`, `validators_v1`, `vm_revert_v1` at 1; `vm_call_v1`, `vm_gas_v1` at 5,765,000; `qc_round_v1`, `receipt_root_v1`, `vm_native_assets_v1` at 5,765,300; `auth_policy_enroll_v1` at 5,856,736 | `bridge_v1`, `exchange_v1`, `module_revert_v1`, `multi_validator`, `qrc1155_v1`, `qrc20_v2`, `validators_v1` at 1; `modules_v2` at 74,674; `vm_call_v1`, `vm_gas_v1`, `vm_native_assets_v1`, `vm_revert_v1` at 7,440,000 | `module_revert_v1`, `modules_v2`, `multi_validator`, `qrc1155_v1`, `qrc20_v2`, `validators_admission_v1`, `validators_v1` at 1; `vm_call_v1`, `vm_gas_v1`, `vm_native_assets_v1`, `vm_revert_v1` at 5,908,466 |
| RPC mode | bft | follower | follower |
| Voting validators | 4 | 1 | 1 |
| Voting set source | authority_amendment | authority_amendment | authority_amendment |
| Voting addresses | `SQ:ad2ab53d6b5fe23d193544b4b791d61a87304b375913816edb77da2fe5c70b64`<br>`SQ:b2dc7d9dc3557c9f5e2ea3b15aa2bed624a6f2910949838aad3b7875ae9f474c`<br>`SQ:ff0c853afd80e117ce2d7864a4fa1a1196b12b01f92c51dfec8735ebfe8177f2`<br>`SQ:f5447445b589a3cc2f4e0e38c7d63abc76fbc9b2a354aab7b766fc354eb5e354` | `SQ:f4b3a20cd7a24b83375d5f38fa46a333cf72bea092513040fdfadc9b22d8d297` | `SQ:bc61f7118a3d7008f630ab126ba9ca46c196b652cd0905a69ef5c517dd33a049` |
| Head certificate | valid, 3 votes, quorum 3 | valid, 1 vote, quorum 1 | valid, 1 vote, quorum 1 |
| Head transactions | 0 | 1 | 0 |
| Indexer checkpoint | 7409549 | 9244668 | 7306325 |
| Genesis block hash (`/status.genesis_hash`) | `7eebab40716e1f884a331b8902ee99d447ff4f98c8479d56a7e0f1a94c7ac04c` | `324d7f561493ae6d08062288cb99adfbb3f83297d352b783f611171251a1289f` | `d865193d3bd88fb4446626940e63b5658275342a0153638079cf9e962332a257` |
| Genesis validator (`/block/0`) | `SQ:bcc5a8257f479089528bc144df5a2fad69752c089747cd7798325467ac7e2229` | `SQ:09f44c419a48c70579b1a532c60e5786ecacf4de76e606d1901dfaf21e9745a9` | `SQ:442e905612311035b942f3362ea9d4efa632c1d2581d36356afd2f281afacf7e` |
| Peers reported | 3 | 1 | 1 |
<!-- tiers:end -->

## Reading the numbers

The following interpretation refers to the January 2, 2027 (IST) observation.

- The voting set counts keys. A single organization may operate several.
  Mainnet has one voting key and requires one vote. Devnet has four voting
  keys and requires three votes. Independent ownership needs separate evidence.
- RPC mode describes the responding process. A follower can validate a
  certificate without producing blocks. The head certificate and transaction
  count refer to the displayed height. The indexer checkpoint is a separate
  read and may advance between requests.
- A fork is active when the head reaches its scheduled height. Mainnet has
  `validators_admission_v1` at height 1. Both `auth_policy_enroll_v1` and
  `auth_policy_admission_v1` are absent from its schedule. Devnet enables
  enrollment at 5,856,736 and still has no two-key enforcement height.
- Compare the full RPC `commit` with the release tag. Mainnet's image label
  `mainnet-switch-5908121-6c03840` resolves to [v1.6.1](https://github.com/Splendor-Protocol/splendor-quantum-blockchain/releases/tag/v1.6.1).
  Devnet and testnet correspond to [v1.6.0](https://github.com/Splendor-Protocol/splendor-quantum-blockchain/releases/tag/v1.6.0).

## Reproduce the observation

Run `npm run readme:tiers -- --dry-run` for a fresh table. The command makes
three status reads per network. A mixed value indicates disagreement between
responses. A dash means the field was unavailable. Run `npm run readme:tiers`
to refresh this page manually. Use `npm run readme:tiers -- --check` to
compare stable fields while ignoring changing heights, peers and head data.
An incomplete set of status probes or inconsistent stable fields prevents
an update. Review the dated commentary separately after each refresh.

```sh
rpc=https://quantum-rpc.splendor.org
curl -fsS "$rpc/status" | jq '{chain_id,commit,genesis_hash,height,forks,voting_set,validator_set_source,head_qc_valid,head_qc_votes,head_quorum_required}'
git rev-parse 'v1.6.1^{commit}'
curl -fsS "$rpc/idx/v1/health" | jq '{state,checkpoint,node_height,lag}'
```

## Mainnet activation record

As of January 2, 2027 (IST), **mainnet has no scheduled or observed
two-key admission activation**. The following events are separate from
the enrollment and enforcement gates in the [authorization paper](VALIDATOR_AUTHORIZATION.md).

| Height | Event | Block hash |
| --- | --- | --- |
| [5,908,121](https://quantum-rpc.splendor.org/block/5908121) | Last block under the previous authority | `fa34a0d7f71ddf8fae61014308b7c66a3f209431631c29910ad01a0f93004877` |
| [5,908,122](https://quantum-rpc.splendor.org/block/5908122) | First block signed and certified by the replacement key | `3b78fcd8c978c9517996b7b5896a8d5beea936d132ea9c79f85d25d97ab4c7f9` |
| [5,908,466](https://quantum-rpc.splendor.org/block/5908466) | Scheduled start of `vm_call_v1`, `vm_gas_v1`, `vm_native_assets_v1` and `vm_revert_v1` | `f348ceadf63d6a3064b9923ffd1d8c09b0c6f5249c9ecb7c8717cf52d82c7fb1` |

The [compiled mainnet record](../core/authority/networks.go) pins two
additional values at 5,908,121. Compare all three when checking an archive.

- State root `f0fd4adaf7846f3af8c365aa72a4528ed79b125517fe4596afb9a4902e0f8db9`
- Certificate hash `53eb98f6ebbd3f7cc372aee89a9115c225dd918130e18512ca07611b93756212`

The key that signed block 0 signed the checkpoint. The replacement key
`SQ:bc61f7118a3d7008f630ab126ba9ca46c196b652cd0905a69ef5c517dd33a049`
signed its direct child and cast the single vote required for that block.
This switch retained the chain history. It left mainnet dependent on a
single signer for progress. A second RPC endpoint would improve read
availability while leaving that dependency in place.

### Activity sample

From [7,305,777](https://quantum-rpc.splendor.org/block/7305777) through
[7,305,796](https://quantum-rpc.splendor.org/block/7305796), the 20 linked
blocks had one distinct producer, one verified vote each and zero transactions.
The first and last timestamps were 2027-01-01 21:26:41 and 21:27:00 UTC,
an average of one second across 19 intervals. This short sample establishes
block production during that window only. It cannot establish daily usage,
capacity, uptime or the number of independent operators.

### Verify the historical sample

From the repository root with Bash, Go, curl and jq, run the following
against an archive RPC. Substitute an independently operated endpoint
to cross-check. The [offline verifier](../scripts/verify-mainnet-sample/main.go)
takes a JSON array on standard input.

```bash
set -o pipefail
rpc=https://quantum-rpc.splendor.org
for height in 5908121 5908122 5908466 {7305777..7305796}; do
  curl -fsS --max-time 30 "$rpc/block/$height" || exit 1
  printf '\n'
done | jq -s '.' | go run ./scripts/verify-mainnet-sample
```

Compare the printed hashes with the table. Expect 23 verified blocks and
zero transactions in the 20-block sample. The verifier checks the compiled
checkpoint pins, block structure, producer and vote signatures, and parent
links at adjacent heights. It skips the gaps between samples. It does not
replay transactions, recompute state or prove execution of a VM feature.
The [genesis document](https://quantum-rpc.splendor.org/genesis) and
`/status.forks` supply the schedule. Verify the document against an
independent [pin](RPC_NODE.md#observed-public-pins-2027-01-02-ist).
