# SQPL private RPC devnet pilot

Build the services from the chain repository root.

```sh
go test ./internal/sqpl -run '^TestRFC9458AppendixA$'
go test ./rpc ./internal/sqpl ./cmd/sqpl-relay ./cmd/sqpl-gateway
go build -o sqpl-relay ./cmd/sqpl-relay
go build -o sqpl-gateway ./cmd/sqpl-gateway
```

The relay accepts `POST /sqpl/relay`. It provides the authenticated HTTPS
gateway with the opaque `message/ohttp-req` and returns the opaque
`message/ohttp-res`. The gateway accepts `POST /sqpl/gateway` only from the
configured relay TLS identity. The gateway opens the message and sends a fresh
request to the configured devnet node. Only these operations are supported.

| Method | Node route |
| --- | --- |
| `GET` | `/balance/{address}` |
| `GET` | `/nonce/{address}` |
| `GET` | `/tx/{hash}/receipt` |
| `POST` | `/tx/submit` |

The inner URL uses `https://` and the configured `--target-authority`. The sole
approved query is `?amounts=string` on receipt lookups, which preserves exact
amounts and fees as decimal strings for JavaScript clients. Addresses use `SQ:`
and 64 hex digits. Receipt lookups use the canonical hash from the node's
submission response. The gateway preserves the signed JSON bytes, node HTTP
status and response body.
Clients must open the response envelope to read its status. An outer `200`
indicates the encrypted response arrived. A missing or ambiguous submit
response requires a receipt lookup when the client already knows the canonical
hash. The services initiate no submit retries. Exact duplicate submission
envelopes return inner `409`.

## Hosts and credentials

- Install the [relay unit](sqpl-relay.service) and [gateway unit](sqpl-gateway.service)
  on separate hosts under dedicated `sqpl-relay` and `sqpl-gateway` accounts.
  Replace the example hostnames and addresses with the pilot endpoints.
- Give the relay its public TLS server pair and a separate mTLS client pair.
  Set the client certificate's DNS SAN to the gateway's `--relay-name` and
  give the gateway the relay client CA. Put the gateway's server CA on the
  relay and scope gateway ingress to the relay's network. The relay's client
  quota keys off the socket peer IP. If ingress terminates TLS or hides socket
  addresses, enforce individual quotas at that ingress and review its logs.
- For a browser client, configure the relay's `--cors-origins` with the exact
  app origins. The relay answers preflight locally and allows envelope POSTs
  with `Content-Type`.
- Run a devnet node with its transaction index available. The example gateway
  and node share a host through `127.0.0.1:8080`. A remote node requires a fixed
  HTTPS origin and a trusted certificate. Restrict the node RPC listener to
  the gateway and approved operator access.
- Assign separate service operators, credentials, collectors and backup access
  for relay and gateway. Review CDN, proxy, tunnel and listener logs on each
  path. Keep traffic debugging and access logging of private request material
  disabled, including `GODEBUG=http2debug`. Service application logs omit
  request bodies, paths and client identities. Run the node with RPC log
  redaction before enabling the pilot.

## Key configuration and rotation

Generate the key on the gateway host. Set the shell variable `SQPL_KEY_EXPIRY`
to a future RFC3339 timestamp and protect the private file. Standard output
contains only the public configuration and expiry.

```sh
sqpl-gateway keygen --id 1 --expires "$SQPL_KEY_EXPIRY" \
  --out /etc/sqpl-gateway/ohttp-keys.json > sqpl-public.json
```

Distribute the public artifact through the pilot client's authenticated
configuration channel. Pin the relay URL, gateway key-config bytes and expiry,
inner target authority, and expected devnet chain ID in that channel. The
`ohttp_keys_hex` field encodes the RFC 9458 `application/ohttp-keys` collection.
Use X25519, HKDF-SHA256 and AES-128-GCM for this pilot. Maintain the existing
direct SDK and bridge endpoints alongside this opt-in service.

For rotation, generate a fresh private key under a different key ID, then add
its record to the private JSON array. Restart the gateway with both records and
publish the new public configuration before the previous expiry. Keep the old
record only while accepting clients using its public configuration. Expired
keys are rejected. Keep each key's original expiry so submission replay
records remain valid for its entire lifetime.

## Submission and acceptance

Start with reads. Verify duplicate rejection against a fixture node or staging
gateway. After the deployment review, append
`--replay-dir /var/lib/sqpl-gateway/replay` to the gateway's service command to
enable submission. Keep this private
database across restarts for as long as an active key could accept a previously
used envelope. Run a single gateway instance for the pilot and retain the
database when rotating keys. The store retains up to `--replay-capacity`
digests, prunes expired digests, and declines new submissions when full.

Use synthetic accounts to compare direct and private statuses, signed bytes, and
canonical receipts. Exercise invalid routes, lost responses, exact duplicate
envelopes, throttling, timeout, and key expiry and replacement. Confirm the
gateway sees only the relay connection and that neither logging system records
client IP together with decrypted request data. Record the operators,
independent reviewer and evidence for the deployed endpoints before admitting
pilot clients.

## Service ownership

Three separate operational roles; credentials and backups must not be shared
across them.

| Role | Owns | Must not |
| --- | --- | --- |
| **Relay operator** | Public relay TLS, browser CORS origins, client IP quota at the relay socket, relay logs | Gateway private keys, node RPC auth, decrypted request bodies |
| **Gateway operator** | Gateway TLS, OHTTP key material (`keygen` / rotation), mTLS trust to relay, replay store (`--replay-dir`), upstream node origin | End-user wallet seeds, relay client certs (issued to relay operator) |
| **Node operator** | Devnet chain process, mempool, tx index, `--rpc-auth-token` for writes, direct RPC access policy | OHTTP keys, relay ingress configuration |

Incident response and log review stay within each tier. The relay sees only
opaque envelopes; the gateway sees only relay-authenticated connections; the
node sees only gateway-forwarded HTTPS.

## `@splendor/sqc-sdk` client compatibility

| Topic | SDK behavior |
| --- | --- |
| Entry | `Connection` / `SqRpc` with `RpcOptions.privateRpc` |
| Operations | `getBalance`, `getNonce`, `submitTransaction`, `getTxReceipt` only |
| Receipt query | `getTxReceipt` appends `?amounts=string` in private mode |
| Chain id | Pinned `privateRpc.chainId`; submit JSON must match |
| Submit body | Lossless signed JSON string (no re-`JSON.stringify` of validated text) |
| Failover / retries | Disabled in private mode (`retries: 0`, single relay URL) |
| Duplicate envelope | RPC error on inner **409** (relay or gateway replay) |
| Ambiguous submit | `BridgeError` code `TX_OUTCOME_UNKNOWN` — poll receipt by known hash |
| Demo | `sdk/sqc-sdk/examples/sqpl-devnet-demo.mjs` (`--fixture` or live env) |

Direct `SQC_RPC` / gateway REST remain supported alongside this opt-in lane;
do not mix private and direct URLs on the same `Connection` expecting failover.
