# Validator authorization and the limits of dual signatures

Technical note for the v1.6.1 mainnet release · January 2, 2027 (IST)

## Summary

Splendor has three separate decisions. Consensus determines who can sign
blocks. Admission determines who can authorize a registry entry. An account
policy can require two keys for an admission decision. Changing one of
these rules does not automatically change the others.

The [public network observation](NETWORK_STATUS.md#mainnet-activation-record)
shows a single mainnet voting key with a quorum of one. Mainnet had
`validators_admission_v1` active from height 1. Its schedule contained
neither `auth_policy_enroll_v1` nor `auth_policy_admission_v1`. Devnet
enabled enrollment at 5,856,736 and had no enforcement height. An
enrollment alone leaves the previous admission rules in force.

## What each signature authorizes

| Operation | Required authorization | Scope |
| --- | --- | --- |
| Ordinary transaction | Account's ML-DSA-65 signature | Signs the outer transaction under the usual nonce and fee rules |
| Block proposal and vote | ML-DSA-65 signatures from eligible consensus keys | The effective voting set and quorum decide finality |
| `auth_policy.enroll` | Primary signature on the transaction and SLH-DSA-SHA2-128s proof of possession | Binds a secondary public key to one existing account after the enrollment gate |
| `validators.approve` and `validators.revoke` after enforcement | Primary outer signature plus ML-DSA-65 and SLH-DSA-SHA2-128s signatures on the same authorization digest | Both signatures belong to the enrolled caller, who must also be eligible to act |
| SQVL instructions and operator attestations | A separate pair of signatures under the verification module's rules | Only applies to the verification workflow described below |

Two keys on one account still represent one caller. Consensus requires
`floor(2n/3) + 1` votes for a replacement set of size `n`. Four keys
require three votes. A count of four cannot establish four separate
operators, hosts or custodians.

## Enrollment and admission

The [fork schedule validator](../core/forks/forks.go) requires
`module_revert_v1` by enrollment. Enrollment and
`validators_admission_v1` must both be enabled by enforcement. Operators
should leave time between enrollment and enforcement so every intended
admitter can check its committed record.

1. **Enroll once.** The primary key authenticates the outer transaction.
   The secondary key signs a proof binding the chain ID, block-0 hash,
   caller, policy ID, nonce and both public keys. The [stored record](../core/authpolicy/policy.go)
   starts at version 1 and epoch 1 under `mldsa65-slh128s-v1`. A repeat
   enrollment fails. The address and its account balance remain associated
   with the same primary key, subject to the normal transaction fee.
2. **Bind the decision.** Both keys sign a SHA3-256 digest covering the
   chain ID, block-0 hash, caller, policy ID, epoch, transaction nonce,
   action, target and inclusive expiry height. Changing the target or
   turning approval into revocation invalidates the signatures. The nonce
   ties the proof to one account operation. The secondary proof does not
   separately bind the transaction fee. The primary signer must check it.
3. **Check eligibility and execution.** The [mempool](../core/mempool/auth_policy.go)
   checks the next height and committed state. The [executor](../vm/auth_policy.go)
   rechecks against the state at execution. Missing, malformed, expired or
   invalid required proofs fail before fees, nonce changes or module writes.
   A correctly authorized operation can still fail a business rule and
   produce a failed receipt under the module revert rules.
4. **Check the result.** Match the transaction hash to a successful
   receipt and check the resulting record or target approval in committed
   state. An HTTP acceptance response only establishes submission.

The [signing specification](modules/auth_policy.md#signing-bytes) gives
the exact lengths, domain strings and encodings. Use the raw block-0 hash
for signing. The genesis document hash can change with the fork schedule.
The [shared test vectors](../core/authpolicy/testdata/vectors.json) exercise
the canonical bytes. The [wire parser](../core/authpolicy/wire.go) rejects
duplicate, missing and unexpected fields to keep interpretation unambiguous.

## Registry, custody and availability

Above an [authority checkpoint](VALIDATOR_AUTHORITY_SWITCH.md), only
members of the compiled replacement set can issue admission decisions
when the admission module is enabled. On a registry-governed chain the
caller must be active. With admission enabled the producer can register
itself and other applicants need approval. The [registration handler](../vm/extra_dispatch.go)
also checks the bond and excludes the retired genesis key. Registry
approval grants no vote in a fixed replacement set. Revoking approval
does not evict an existing voter.

| Scenario | Consequence |
| --- | --- |
| Primary key compromised before enrollment | The holder could enroll a secondary key they control. Confirm the initial binding with the intended operator. |
| One key compromised after enrollment and enforcement | One key alone cannot produce a fresh valid approval or revocation. A compromised primary can still authorize ordinary transfers and, if it is a voter, sign consensus messages. |
| Both keys on the same compromised host | One incident may expose both. The protocol checks signatures and cannot verify independent custody. |
| Secondary key lost | The account loses its ability to issue protected decisions. Version 1 has no replacement or recovery action. Establish custody and tested backups before enrolling. |
| Sole mainnet signer unavailable | Block production can stop. Extra RPC replicas and dual admission signatures do not supply another vote. |

## Separate verification module

[SQVL](modules/verify.md) checks dual signatures on an instruction under
its own signing context. The read-only `/verify/check` endpoint verifies
the submitted material without recording settlement. On-chain writes
require `verify_v1`. Operator attestation also checks membership and
prevents double counting. Under `verify_identity_v1`, the [attestation
handler](../vm/verify.go) checks the registered secondary key and binds
the instance and attestor role into the signed digest. Earlier rules
accept a supplied secondary key without that binding. Neither verification
fork appeared in the observed mainnet schedule. SQVL success supplies no
evidence of validator enrollment or approval.

## Evidence required for a future enforcement claim

- Record each network's chain ID, genesis block hash, independently
  confirmed document hash, build commit and fork heights. Check each
  validator and RPC separately before either height.
- Record enrollment receipts for the intended admitters. Recheck the
  binding after a controlled restart. Keep private keys, seeds and
  unsubmitted signing material out of evidence bundles.
- At enforcement, record the boundary block hashes, certificate and
  committed state. On devnet demonstrate a dual-signed approval and
  revocation with matching receipts and resulting state. Record rejection
  of a single-key attempt, comparing nonce and fees before and after.
- Keep results network-specific. Publish a production activation only
  after the scheduled height is reached and independently checked.

The [consensus lifecycle test](../core/block/auth_policy_test.go),
[activation and rollback test](../core/block/auth_policy_enrollment_test.go)
and [mempool activation test](../core/mempool/auth_policy_test.go) cover local
behavior. To repeat the relevant checks from a checkout, run

```sh
go test -count=1 ./core/authority ./core/authpolicy ./core/forks
go test -count=1 ./core/block ./core/mempool ./vm ./rpc \
  -run 'Authority|AuthPolicy|Verify|Admission|Attest|HeadConsensus|Status'
```
