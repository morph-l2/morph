# Morph Smart Contracts

This package contains the smart contracts that compose the on-chain component.

## upgrade Contracts steps

- update contract code

- compile updated contract
`yarn hardhat compile`

- run deploy Impl contract, e.g.
`yarn hardhat upgradeRollupImpl --l1cdmproxyaddr 0xcf7ed3acca5a467e9e704c703e8d87f634fb0fc9 --network l1`

- run upgrade's command
`yarn hardhat upgradeProxy --proxyaddr 0xb7f8bc63bbcad18155201308c8f3540b07f84f5e --newimpladdr 0x9d4454B023096f34B160D6B654540c56A1F81688 --network l1`

- check upgraded proxy contract, e.g.
`yarn hardhat upgradeProxy --proxyaddr 0xb7f8bc63bbcad18155201308c8f3540b07f84f5e --newimpladdr 0x1429859428C0aBc9C2C47C8Ee9FBaf82cFA0F20f --network l1`

or

`yarn hardhat upgradeProxyWithProxyAdmin --proxyadminaddr 0x5FbDB2315678afecb367f032d93F642f64180aa3 \
--proxyaddr 0x8a791620dd6260079bf849dc5567adc3f2fdc318 --newimpladdr 0x4ed7c70f96b99c776995fb64377f0d4ab3b0e1c1 \
--network l1`

For the one-time Rollup cutover to Submitter, use the dedicated task instead of
the generic proxy upgrade. Stop legacy submissions, challenges, and revert
requests before running it. The task verifies the expected last committed batch,
requires no active challenge or revert request, and validates that the target is
an initialized Submitter proxy configured for this Rollup with valid owner and
staking parameters. The supplied operator must already be active. The task reads
the L2 chain ID from the existing Rollup, deploys the replacement with that value,
and calls `ProxyAdmin.upgradeAndCall(initialize4)` atomically:

`yarn hardhat upgradeRollupProxy --proxyadminaddr <proxy-admin> \
--rollupproxyaddr <rollup-proxy> --submitterproxyaddr <submitter-proxy> \
--submitteroperatoraddr <active-operator> --expectedcutoverbatchindex <K> \
--network <l1-network>`

For the one-time switch of an existing Rollup to the per-batch storage ring, use
`upgradeRollupBatchRing`. Batches committed before the upgrade keep their data in
the legacy mappings until they are finalized, so submissions, challenges, and
finalization do not have to stop. The task requires that the Rollup has already
been cut over to the Submitter, that the ring has not been started, that no
reverted batch is waiting to be committed again, and that fewer than
`BATCH_RING_SIZE - 1` batches await finalization. It reads the L2 chain ID from
the existing Rollup, deploys the replacement with that value, and calls
`ProxyAdmin.upgradeAndCall(initialize5)` atomically:

`yarn hardhat upgradeRollupBatchRing --proxyadminaddr <proxy-admin> \
--rollupproxyaddr <rollup-proxy> --network <l1-network>`

The task checks all of these conditions against the state of one block, before
it deploys anything. `initialize5` enforces them on chain as well, so an upgrade
that is sent without the task, for example from a multisig, reverts when one of
them does not hold.

The task makes one more check that `initialize5` does not: the Submitter has to
report this Rollup in `rollupContract()`. That link is set up by the Submitter
cutover and the ring does not change it, but an upgrade sent without the task
should confirm it by hand.

A new deployment starts the ring in `initialize` and does not need this task.

`BATCH_RING_SIZE()` is the **hard limit** (16,384 entries including the last
finalized parent), not the number of currently allocated entries. `currentRingSize()`
is zero before activation and starts at 1,024. A commit that would overwrite live
data grows the ring automatically to 2,048, 4,096, 8,192 or 16,384, emitting
`BatchRingExpanded` per doubling. The first write after a legacy cutover may grow
several times. Do not suppress that commit at an intermediate boundary. At most
16,382 legacy batches can be pending at upgrade, leaving room for the first write.

Use the Rollup-specific Hardhat build (optimizer runs 200) and verify the runtime
size before deployment. Never apply this implementation directly to a proxy with
an active fixed-size ring. Its previous slot routing is not interchangeable with
this one. Verify the ProxyAdmin owner and the legacy deadlines before the cutover;
the task does not migrate an active ring or scan historical timestamps.

For a new deployment, the `register` task reads `batchSubmitterAddresses` from
the selected deployment configuration and does not require operator private
keys. The owner authorizes each configured work or backup submitter and calls
`stake(address)` to fund its deployment-time stake. The operator address does
not need to send the staking transaction.
