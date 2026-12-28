# QSol block context

The read-only expressions `block.timestamp` and `block.height` return unsigned integers. Time is the block header's Unix timestamp in seconds. Height is the executing block number. The compiler emits the existing VM TIMESTAMP and BLOCKHEIGHT instructions. A read-only call sees the context provided by the caller. In historical replay use the original block header. Consecutive blocks can have equal timestamps.

For a validity interval that includes the start and excludes the deadline, use `block.timestamp >= start && block.timestamp < deadline`. These fields are available in ordinary and view functions. A pure function cannot read them, including through internal helpers. Existing identifiers named `block` retain their meaning outside member access.

Run `go test ./compiler ./vm ./core/block`. The block context tests cover exact boundaries, repeat execution, rejected fields, pure functions, and helper calls that update mapping entries while caller locals remain live. This change introduces no opcodes or consensus rule changes.

## Memory layout

The compiler sizes inline call frames before placing cached mapping slots and event data. A discarded helper result has private storage, and a callee cannot reuse a caller's cached mapping key by name. Historical deployed sources are also compared against the earlier visibility-aware layout for an exact byte match. Recompile and review code hashes before deploying changes. Existing deployments retain their original bytecode.
