# Splendor Quantum Chain

Splendor Quantum Chain is a Layer-1 blockchain built with post-quantum cryptography. Native accounts, transactions, and blocks use ML-DSA-65 signatures, ledger commitments use SHA3-256, and peer traffic can be secured with ML-KEM-768. This repository contains the node, command-line wallet, virtual machine, and SDKs.

## Version

The latest release is **[v1.6.1](https://github.com/Splendor-Protocol/splendor-quantum-blockchain/releases/tag/v1.6.1)**, which corresponds to the build running on mainnet since 16 December 2026. Devnet and testnet run [v1.6.0](https://github.com/Splendor-Protocol/splendor-quantum-blockchain/releases/tag/v1.6.0). See [all releases](https://github.com/Splendor-Protocol/splendor-quantum-blockchain/releases) for changes and operator requirements.

<a id="20-live-networks-and-endpoints"></a>

## Networks

| Network | Chain ID | Node RPC | Explorer |
|---|---|---|---|
| Mainnet | `splendor-quantum-1` | `https://quantum-rpc.splendor.org` | [Explorer](https://quantum-explorer.splendor.org) |
| Testnet | `splendor-quantum-testnet-1` | `https://quantum-rpc-testnet.splendor.org` | [Explorer](https://quantum-testnet-explorer.splendor.org) |
| Devnet | `splendor-quantum-devnet-1` | `https://quantum-rpc-devnet.splendor.org` | [Explorer](https://quantum-devnet-explorer.splendor.org) |

Each network's `/status` endpoint reports its current build, height, and active protocol rules. Genesis and peer information for node operators is in the [network manifest](docs/NETWORK_MANIFEST.md).

## Core principles

- **Validators:** The software supports multiple validators and Byzantine fault-tolerant consensus. Under `validators_admission_v1`, an active validator must approve new registrations. The archived dual-gate lab design, which is not used by the published networks, defines eligibility as `CanProduce = pass AND (bond-exempt OR active stake ≥ Bronze minimum)`.
- **Dual-signed verification:** The native verification module, SQVL, requires both **ML-DSA-65 and SLH-DSA** signatures on verification instructions and attestations. Ordinary transactions and blocks use ML-DSA-65. Where `auth_policy_admission_v1` is active, validator approvals and revocations also require both signature schemes. These rules take effect at heights scheduled by each network.
- **Backward compatibility:** Protocol changes are activated at scheduled heights while preserving existing block hashes for earlier blocks. Validator keys can be replaced at a pinned checkpoint without resetting the chain.

## Quick start

Requires the Go version specified in [go.mod](go.mod) and a C compiler.

```bash
git clone https://github.com/Splendor-Protocol/splendor-quantum-blockchain.git
cd splendor-quantum-blockchain
git checkout v1.6.1
make build
make test
```

This builds `sqc-node` and `sqc-wallet`. To start a local development chain, create a wallet and a local genesis file following the [deployment guide](DEPLOY.md#4-installation--validator-node):

```bash
./sqc-wallet generate --out validator.sqwallet

# Enter the local wallet password (input is hidden)
read -r -s SQC_WALLET_PASS
export SQC_WALLET_PASS
./sqc-node --validator \
  --wallet validator.sqwallet \
  --genesis genesis.json \
  --data-dir ./sqc-data \
  --rpc-addr 127.0.0.1:8080

# In another terminal
curl -s http://127.0.0.1:8080/status
```

Use a fresh data directory and a dedicated local wallet for development. To follow a published network, see [running an RPC follower](docs/RPC_NODE.md).

## Documentation

- [Running an RPC follower](docs/RPC_NODE.md)
- [Validator lifecycle](docs/VALIDATOR.md) and [validator authority changes](docs/VALIDATOR_AUTHORITY_SWITCH.md)
- [Dual-signed verification](docs/modules/verify.md) and [validator authorization policy](docs/modules/auth_policy.md)
- [RPC API](docs/RPC_API.md) and [SDK](sdk/sqc-sdk/README.md)
- Lab reference (archived): [validator lab overview](docs/FEAT_VALIDATOR.md), [validator FAQ](docs/VALIDATOR_FAQ.md), and [staking](docs/modules/staking.md)
- [Contributing](CONTRIBUTING.md)

## License

Released under the [MIT License](LICENSE).

## Contact

For questions and general issues, use [GitHub Issues](https://github.com/Splendor-Protocol/splendor-quantum-blockchain/issues) or visit [splendor.org](https://splendor.org). Report security vulnerabilities privately as described in the [security policy](SECURITY.md).
