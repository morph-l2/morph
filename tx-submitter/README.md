# tx-submitter

### install dependency
`go mod tidy`
### build
`make build`
### run
`make run`

### Rollup gas estimation
Leave `TX_SUBMITTER_ROUGH_ESTIMATE_GAS` off (the default) in production. When
enabled, a new commit can fall back to a rough limit if `eth_estimateGas`
fails without an execution revert. `TX_SUBMITTER_ROLLUP_TX_GAS_BASE` defaults
to 900,000 and lower values are raised to that minimum to cover batch ring
growth. The per-L1-message cost and gas buffer are applied on top.
Commit retries always require a fresh estimate, even when the fallback is enabled.
The rollup loop submits `lastCommittedBatchIndex + 1` unless it is already
tracked. After a parent rollback, a timed-out pending commit or a commit
missing for five lookups waits for earlier uncommitted transactions at lower
nonces. Otherwise the submitter cancels the child at its original nonce so
the next required batch can execute.

### commands useful for debugging
```bash
cast call $ROLLUP_ADDR "lastFinalizedBatchIndex()" -r  $L1RPC
cast call $ROLLUP_ADDR "lastCommittedBatchIndex()" -r  $L1RPC
cast call $SUBMITTER_ADDR "isActive(address)(bool)" $WALLET_ADDR -r $L1RPC
cast call $ROLLUP_ADDR "batchBlobVersionedHashes(uint256)(bytes32)" $BATCH_INDEX -r $L1RPC
```
