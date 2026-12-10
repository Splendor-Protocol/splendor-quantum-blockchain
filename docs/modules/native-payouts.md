# Native QRC-20 settlement

An ordinary account can issue a native QRC-20 through the module router. A sponsor, faucet, exchange or claim contract can hold that asset and pay it from its own balance. Wallets use the token address to read its metadata and balances.

| Asset policy | Create | Authority after creation |
| --- | --- | --- |
| Managed | `qrc20.deploy` | Existing owner, cap, pause, mint and transfer rules apply. |
| Fixed supply | `qrc20.deploy_fixed` | Entire supply goes to the creator at issue. The cap equals initial supply. Holders can transfer or burn. No administrator can mint or freeze it. |

Use the SDK's `deployQRC20(wallet, {name, symbol, decimals, totalSupply, fixedSupply: true})` with integer base units. Fund a contract through the regular native `qrc20.transfer` to its address. Managed tokens issued before activation can also be used. Check `qrc20.token_info` for asset identity, decimals, cap, owner and `fixed_supply`.

| QSol function | VM instruction | Execution |
| --- | --- | --- |
| `qrc20Balance(token, account)` | `0xb0` | Pushes the native balance. Valid in a view call. Costs 1,000 gas. |
| `qrc20Transfer(token, receiver, units)` | `0xb1` | Uses the executing contract's balance. Charges 50,000 gas. Emits the token's native Transfer event. |

Apply the application's eligibility or payment authorization before executing the transfer. A caller cannot select another debit address. A delegated call uses the delegating contract's storage identity. The VM rolls back the transfer, logs and contract accounting together if execution fails. An independent, ordinary wallet-to-wallet transfer still uses the module router.

Validators enable `vm_native_assets_v1` at an agreed height. `qrc20_v2`, `vm_revert_v1`, `vm_gas_v1` and `vm_call_v1` must be active by that height. The optional `receipt_root_v1` fork commits ordered transaction outcomes to the voted header. Before activation the original header encoding and execution rules apply.

For proof-backed confirmation, obtain the authenticated block header, request `GET /block/{height}/receipt-proof/{index}`, call the Go proof's `Verify(header)`, then compare the committed transaction hash, status, amount and event emitter/topics with the expected payment. The amount of a token transfer is in its event data. For a regular receipt request, compare the returned hash and status with the submitted transaction. [Go proof](../../core/types/receipt_proof.go) · [Signed settlement and rollback test](../../core/block/native_assets_test.go)
