# Peer identity and message authorization

The sealed peer transport verifies an ML-DSA-65 node identity and uses the peer's signed ML-KEM-768 key. Configure a peer's verified identity with `--peer-pin URL=PUBKEY_HEX`. The hex value encodes the full ML-DSA public key. `--require-peer-pins` restricts connections to configured identities.

| Message | What authorizes it |
| --- | --- |
| Committed blocks and snapshot reads | Authenticated sealed channel. A follower validates the returned chain or its pinned checkpoint. |
| Transaction relay | The receiving node checks the signed transaction, sender, nonce, balance and admission rules. |
| Proposals, votes and round changes | The consensus handlers check the validator's signature and membership for the relevant height and round. |
| Block push and peer announcements | The receiving node requires its write-plane token inside the sealed envelope. Block processing also verifies consensus rules. |
| Public HTTP reads and transaction submission | HTTP reads expose public data. Submission uses the regular signed-transaction admission path. |

Outbound nodes put the shared write-plane token only in sealed block pushes and announcements to explicitly pinned recipients. The token stays off transaction, proposal, vote, read and plaintext traffic. An independent follower can serve reads and forward signed transactions without holding this credential. The consensus process validates votes before counting them towards a quorum. [Receiving rules](../rpc/p2p_routes.go) · [Outbound credential handling](../network/p2p_secure.go) · [Follower configuration](RPC_NODE.md)
