# Validator authorization policy

`mldsa65-slh128s-v1` pairs an account's registered ML-DSA-65 key with
an SLH-DSA-SHA2-128s key. `auth_policy_enroll_v1` enables `auth_policy.enroll`.
`auth_policy_admission_v1` requires both keys for `validators.approve` and
`validators.revoke`. The caller must still be an active validator. The enrolled
record belongs to the existing SQ address and starts at version and epoch `1`.
Each account can enroll once. Rotation and recovery require a separate policy.

## Signing bytes

Each string is UTF-8 prefixed by its unsigned 16-bit big-endian byte length.
All numeric proof fields are unsigned 64-bit big-endian. The genesis hash is
the 32 raw bytes of block 0's hash. Caller and target addresses are 32 raw
bytes each. The primary and secondary public keys occupy 1,952 and 32 bytes.

| Proof | Fields in order | Signature context |
| --- | --- | --- |
| Enrollment | `sqc:auth:enroll:v1`, chain ID, genesis hash, caller, policy ID, transaction nonce, registered ML-DSA key, proposed SLH key | `SPLENDOR-QC-AUTH-ENROLL-v1` |
| Approval or revocation | `sqc:auth:admission:v1`, chain ID, genesis hash, caller, policy ID, epoch, transaction nonce, `approve` or `revoke`, target, expiry height | `SPLENDOR-QC-AUTH-ADMISSION-v1` |

Sign the SHA3-256 digest of those bytes. Enrollment signs it with SLH-DSA as
proof of possession. Approval and revocation sign it with both keys in the
enrolled record. The expiry height is inclusive. The primary key also signs
the outer transaction in all three cases, using the existing TxCall format.

### Golden vectors

Chain ID `splendor-devnet-vector`, policy ID `mldsa65-slh128s-v1`, nonce `7`,
epoch `1`, expiry height `42`. The genesis hash contains bytes `0` through
`31`, the caller `32` through `63`, the target `64` through `95`, and the SLH
public key `96` through `127`. ML-DSA public key byte `i` is `i % 256` for
`0 <= i < 1952`. These values exercise the encoder without requiring a wallet.

| Action | Preimage bytes | SHA3-256 |
| --- | ---: | --- |
| `enroll` | 2,120 | `fe38e40ddd1e100eae4d985e163bcb5ab5236bdc5cfa4099cfccc224b2272eb4` |
| `approve` | 196 | `231f493a7e9cbcd75183c55bafc3b0220878548b69d47b84442b25746385fc25` |
| `revoke` | 195 | `abd7060b5c7334e0648f5969cc5f9ce854e43dd190478dd2b43d99483972763f` |

The shared Go encoder is in [`core/authpolicy/signing.go`](../../core/authpolicy/signing.go).
Go and the SDK's rebuilt WASM signer exercise the same
[vector fixture](../../core/authpolicy/testdata/vectors.json). The TypeScript
`authPolicyDigest` helper takes the chain ID, block-0 hash, caller and nonce
along with the fields for the selected action. Pass nonce, epoch and expiry
as decimal strings to preserve the full unsigned 64-bit range. Enrollment keys
use standard Base64. The returned digest is hex for use by an approved signer.

## JSON on the wire

The module calldata for enrollment has this shape. Replace the placeholders
with standard padded Base64 for the 32-byte SLH public key and 7,856-byte proof.

```json
{
  "module": "auth_policy",
  "action": "enroll",
  "params": {"slh_pubkey": "<base64 public key>", "slh_pop": "<base64 SLH signature>"}
}
```

Approval calldata uses `params.proof`. For revocation use `revoke` and sign the
digest for that action. Use unsigned JSON integers for the epoch and expiry.

```json
{
  "module": "validators",
  "action": "approve",
  "params": {
    "address": "SQ:404142434445464748494a4b4c4d4e4f505152535455565758595a5b5c5d5e5f",
    "proof": {
      "epoch": 1,
      "expiry_height": 42,
      "sig_mldsa": "<base64 3309-byte signature>",
      "sig_slh": "<base64 7856-byte signature>"
    }
  }
}
```

Set `data` in the outer transaction to Base64 of the module calldata. Encode
both addresses as 32-byte JSON arrays, use the reserved router for `to`, and
use the same nonce and chain ID as the proof. Include the primary `public_key`
on first use. These are example fields. The CLI emits the complete signed JSON.

```json
{
  "version": 1,
  "chain_id": "splendor-devnet-vector",
  "type": 3,
  "alg_id": "ML-DSA-65",
  "from": [32, 33, 34, 35, 36, 37, 38, 39, 40, 41, 42, 43, 44, 45, 46, 47,
           48, 49, 50, 51, 52, 53, 54, 55, 56, 57, 58, 59, 60, 61, 62, 63],
  "to": [176, 112, 67, 244, 239, 116, 153, 81, 137, 57, 133, 214, 100, 148, 208, 244,
         228, 76, 136, 18, 5, 51, 97, 192, 126, 162, 75, 199, 10, 68, 77, 205],
  "amount": 0,
  "fee": 100000,
  "nonce": 7,
  "timestamp": 1796169600,
  "data": "<base64 module calldata>",
  "signature": "<base64 outer transaction signature>"
}
```

## Devnet signing

Use synthetic accounts. Obtain the chain ID and block-0 hash from the trusted
devnet configuration and set the nonce to the account's next nonce. The
block-0 hash used for signing differs from the genesis document hash used for
`--genesis-doc-hash`.

```sh
sqc-modcall auth-policy-keygen --slh-key-file pilot.slh

sqc-modcall sign-auth-policy \
  --wallet "$WALLET" --pass-file "$PASS_FILE" --slh-key-file pilot.slh \
  --chain-id "$CHAIN_ID" --genesis-hash "$BLOCK_ZERO_HASH" \
  --nonce "$NONCE" --fee "$FEE" --action enroll > enrollment.json

curl --fail-with-body -H 'Content-Type: application/json' \
  --data-binary @enrollment.json "$NODE/tx/submit"
```

Wait for enrollment to commit. Set `NONCE` to the next nonce and set
`EXPIRY_HEIGHT` to the last height at which the approval may execute.

```sh
sqc-modcall sign-auth-policy \
  --wallet "$WALLET" --pass-file "$PASS_FILE" --slh-key-file pilot.slh \
  --chain-id "$CHAIN_ID" --genesis-hash "$BLOCK_ZERO_HASH" \
  --nonce "$NONCE" --fee "$FEE" --action approve \
  --target "$JOINER" --epoch 1 --expiry-height "$EXPIRY_HEIGHT" > approval.json
```

Use `--action revoke` to build the corresponding revocation. The key generator
creates a private raw SLH key file for the devnet CLI and refuses to overwrite
an existing file. Use `sqc-modcall auth-policy-pubkey --slh-key-file pilot.slh`
to print the Base64 public key from an existing file. `--include-public-key`
embeds the primary key when needed
with a nonzero nonce. An HTTP `202` response gives the transaction hash for
polling `GET /tx/{hash}/receipt`.

### Separate key custody

The secondary operator can sign the same enrollment, approval, or revocation
request on a separate machine. Use the committed primary ML-DSA public key in
standard Base64 and the same chain, nonce, action, and admission fields on both
machines. The primary operator pins the intended secondary public key with
`--expected-slh-public-key`. For enrollment, confirm the public key printed by
the secondary operator's key generator over a trusted channel. For approval
or revocation, use the key from the account's committed enrollment.
Set `OPERATOR` to the confirmed current validator address and pass it to
both signers. Each signer checks that the primary key derives that address.
Obtain the committed nonce from the node and coordinate its use before
signing. If another transaction changes the nonce before submission,
both signers must use the new nonce. After an ambiguous submission
response, check the receipt and enrollment record before retrying.

```sh
sqc-modcall auth-policy-sign-secondary \
  --slh-key-file pilot.slh --primary-public-key "$PRIMARY_PUBLIC_KEY" \
  --expected-caller "$OPERATOR" \
  --chain-id "$CHAIN_ID" --genesis-hash "$BLOCK_ZERO_HASH" \
  --nonce "$NONCE" --action enroll > enrollment-proof.json

sqc-modcall sign-auth-policy \
  --wallet "$WALLET" --pass-file "$PASS_FILE" --slh-proof-file enrollment-proof.json \
  --expected-slh-public-key "$SECONDARY_PUBLIC_KEY" \
  --expected-caller "$OPERATOR" \
  --chain-id "$CHAIN_ID" --genesis-hash "$BLOCK_ZERO_HASH" \
  --nonce "$NONCE" --fee "$FEE" --action enroll > enrollment.json
```

Transfer only the proof JSON to the primary operator. It contains the
secondary public key and a signature for that request. The primary CLI checks
that the proof key matches the pin before producing a signed transaction. For
approval or revocation, add the matching `--target`, `--epoch` and
`--expiry-height` to both commands.

### Check enrollment on shared devnet

At a network with a validator authority switch, use `/status` to find the
current voting set. Enrollment belongs to the SQ address that signed it.
The new key's address needs its own enrollment even if the earlier validator
address has a successful enrollment receipt.

```sh
sqc-modcall auth-policy-status --node "$NODE" \
  --chain-id "$CHAIN_ID" --genesis-hash "$BLOCK_ZERO_HASH"
```

Supply the trusted chain ID and block-0 hash. The command reads the current
voters and their enrollment records using the existing RPC endpoints. It
reports the fork schedule, the head certificate, the height range covered,
and each voter's enrollment status. Retry if the voting set or schedule
changes during the check.

Use an RPC you trust. The command queries the exact endpoint you supply and
rejects redirects. It checks that each reported enrollment's primary key
derives the voter's address before reporting the secondary key and epoch.

After an enrollment receipt confirms success, compare the voter's
`slh_pubkey` with the operator's independently confirmed secondary public
key. Use that public key and the reported epoch when signing. Repeat the
check after a controlled restart to verify persistence.

For rollout automation, check the selected operators before scheduling and
check the agreed height on each RPC endpoint after rolling out the schedule.
The checks can be used together. Repeat `--require-enrolled` for each actual
approver or revoker selected by the operators.

```sh
sqc-modcall auth-policy-status --node "$NODE" \
  --chain-id "$CHAIN_ID" --genesis-hash "$BLOCK_ZERO_HASH" \
  --require-enrolled "$OPERATOR" --require-quorum
```

After the schedule is rolled out, add
`--expect-admission-height "$ADMISSION_HEIGHT"`. When a requested check
fails, the command still writes the completed JSON report and exits
unsuccessfully with diagnostics on stderr. A failed RPC read or a changed
roster or schedule produces no report.

To compare validators directly, repeat `--node` with each validator's
individual RPC URL. Do not use a load-balanced URL for this check. The same
chain identity, required operators, quorum setting and expected height
apply to every endpoint. The combined report has a `nodes` array. Each
entry names its endpoint and contains the same fields as the single-node
report. The command exits unsuccessfully if the endpoints disagree on the
fork schedule, voting set or enrollment records, and retains the completed
reports for comparison. Heights and vote counts may differ across healthy
nodes as blocks finalize.

## Activation on an existing chain

1. Deploy the binary and rehearse on devnet with an existing chain database.
   Replay historical blocks and compare the resulting state roots. Confirm the
   block-0 hash and chain ID match across the rehearsal nodes.
2. When operators agree on the devnet heights, extend the existing schedule
   with a future enforcement height. If enrollment has yet to be scheduled,
   add it at an earlier future height. Keep any existing enrollment height.
   `module_revert_v1` must be active by enrollment, and
   `validators_admission_v1` must be active before enforcement.
3. Adopt the matching extended document using `--allow-fork-extension` and
   update its `--genesis-doc-hash` pin where configured. Verify the scheduled
   heights in `/status` across all nodes. Use the same block-0 hash and chain ID
   in proofs throughout the activation. See [fork scheduling](../../DEPLOY.md#fork-schedule).
4. Before enforcement, confirm that the current operators who need admission
   access have enrolled and their records survive restart. At enforcement,
   verify that legacy approval is rejected and signed approval and revocation
   update the membership approval correctly.

Keep production heights unset pending review, rehearsal evidence and sign-off.
Other validator actions, consensus signatures, payments and native modules use
their existing authorization rules.
