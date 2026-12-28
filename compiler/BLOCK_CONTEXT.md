# QSol block context

The read-only expressions `block.timestamp` and `block.height` return unsigned integers. Time is the block header's Unix timestamp in seconds. Height is the executing block number. The compiler emits the existing VM TIMESTAMP and BLOCKHEIGHT instructions. A read-only call sees the context provided by the caller. In historical replay use the original block header. Consecutive blocks can have equal timestamps.

For a validity interval that includes the start and excludes the deadline, use `block.timestamp >= start && block.timestamp < deadline`. These fields are available in ordinary and view functions. A pure function cannot read them, including through internal helpers. Existing identifiers named `block` retain their meaning outside member access.

Run `go test ./compiler ./vm ./core/block`. The block context tests cover exact boundaries, repeat execution, rejected fields, pure functions, and helper calls that update mapping entries while caller locals remain live. This change introduces no opcodes or consensus rule changes.
