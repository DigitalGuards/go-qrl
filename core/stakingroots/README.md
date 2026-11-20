# Experimental beacon-root history

Prior art: [EIP-4788](https://eips.ethereum.org/EIPS/eip-4788) (beacon block root in the EVM). This package ports its timestamp/root ring contract, system address and 8191-entry buffer to native QRVM code with 64-byte words and addresses.

This package implements a native QRVM history runtime and an isolated system-call helper. The experimental fork that uses them is wired through `core.ProcessBeaconRoot`, the block header, the payload builder and the Engine API. It stays off unless `qrlBeaconRootsTime` is set. The history address and system caller are local research assignments with no public-network allocation.

`Runtime` assembles code using this client's opcode constants. Ordinary calls accept one exact 64-byte big-endian timestamp, limited to a nonzero uint64, and return 32 raw root bytes. The configured 64-byte system caller writes a 32-byte root using the execution block timestamp. Ring reads verify the stored timestamp before returning a root.

`WriteParentRoot` verifies the installed runtime and executes the write with bounded experimental gas. `ExecuteSystemCall` isolates storage originals, access warmth, refunds, logs and preimages, and rolls back persistent changes on failure. This revision has no transient-storage interface. A future interface must be included in that isolation.

The caller must supply authenticated protocol context, because the helper cannot authenticate a beacon root by itself. The fork integration supplies it: the header commits to the parent root, dedicated Engine methods carry the root from the consensus client, payload IDs separate builds by root, and genesis and scheduled activation install the runtime under a collision rule. One pre-block operation serves construction, import, historical replay and tracing.

## Pending view

The `pending` RPC view has no consensus-selected beacon parent, so it skips the history write for its own timestamp. go-ethereum's pending block skips the EIP-4788 write the same way. Reads of earlier, canonical timestamps work in the pending view; a read for the pending block's own timestamp reverts until a block with that timestamp is sealed. Calls against `latest` (the `qrl_estimateGas` default) execute with the latest sealed block's timestamp, whose entry exists. A contract that reads `block.timestamp` should therefore be simulated against `latest`. Writing a placeholder root would let simulations succeed with a value that no consensus client authenticated.

## Local checks

```sh
GOMAXPROCS=2 go test -p 2 ./core/stakingroots
GOMAXPROCS=2 go vet -p 2 ./core/stakingroots
GOMAXPROCS=2 go build -p 2 ./core/stakingroots
```

Tests execute real QRVM code against StateDB, including commit/reopen, snapshots, native widths, caller authorization, stale history, code identity, failure rollback and system accounting. They establish component behavior. The fork integration has its own tests in `core`, `core/types`, `miner`, `params` and `qrl/catalyst`. Gas qualification, reorgs and multi-node operation remain pending.
