# Problems and how they were handled

In time order, one record per item: symptom, cause, handling, effect on the plan.

---

## 2026-11-18

### I-001 morph-geth fails to build with the command in the plan - solved

- **Symptom:** `cd repos/morph/go-ethereum && go run build/ci.go install ./cmd/geth` fails with
  `build/ci.go:63:2: use of internal package github.com/morph-l2/go-ethereum/internal/build not allowed`
- **Cause:** the `go-ethereum` directory lives inside the Morph repository, the repository root has a `go.work`, but `go.work` does not list `./go-ethereum`. Go therefore treats `github.com/morph-l2/go-ethereum` as a **downloaded external dependency** instead of a local directory, and `internal` packages may not be accessed. The Docker build has no such problem because it copies `go-ethereum` on its own to `/go-ethereum`, where no `go.work` sits above it.
- **Handling:** add `GOWORK=off`. Morph's own top-level Makefile does the same for its `geth` target (`env GO111MODULE=on GOWORK=off go run build/ci.go install ./cmd/geth`). I had copied the command from the Dockerfile and missed this.
- **Result:** the build succeeds in 23 seconds; `geth version` shows `Version: 2.2.8-mainnet`, matching the submodule tag `morph-v2.2.8`.
- **Effect on the plan:** the command of TODO P1-2 was changed.

### I-002 morphnode does not support `--version`

- **Symptom:** `morphnode --version` fails with `flag provided but not defined: -version`.
- **Handling:** the version is confirmed by checking that `morphnode --help` runs, and by `tendermint version` (0.37.0-alpha.1) for tendermint. tx-submitter supports `--version` and prints `v1.0.0-2.2.8-mainnet-ae987b15-...`.
- **Effect on the plan:** none. In the acceptance criteria of P1, "can print its version" becomes "`--help` prints normally" for morphnode.

### I-003 the version string of tx-submitter contains `mainnet`

- **Symptom:** `tx-submitter version v1.0.0-2.2.8-mainnet-ae987b15-...`; morph-geth is also `2.2.8-mainnet`.
- **Note:** this is only a build tag, it does not mean they connect to mainnet. The chain used at run time is decided by the configuration and the genesis (`TX_SUBMITTER_BUILD_ENV=dev`, `--networkid=53077`). Recorded here to avoid confusion when the word `mainnet` shows up later.

### I-004 gas-oracle panics at start: the log directory is not writable - a way around was found

- **Symptom:** running `bin/gas-oracle/app` directly panics at `src/main.rs:58` with `OutputIo(PermissionDenied)`.
- **Cause:** the log directory defaults to `/data/logs/morph-gas-price-oracle` (`setup_logging` in `main.rs`). In Docker it runs as root and the path is writable; on this machine there is no root and `/data` is not writable.
- **Handling:** set the environment variable `GAS_ORACLE_LOG_DIR` to a writable directory (the plan uses `run/logs/gas-oracle/`). With it set, the program starts normally and prints `Starting update gas oracle...`, then panics because `L2_GAS_ORACLE_PRIVATE_KEY` is missing, which is expected.
- **Effect on the plan:** the list of gas-oracle environment variables in P6-3 has to include `GAS_ORACLE_LOG_DIR`.

### I-005 the beacon address of gas-oracle supports only one endpoint - confirmed

- **Symptom / evidence:** `l1_beacon_rpc: String` at `gas_price_oracle.rs:36`; `da_scalar/blob_client.rs` uses it as a URL prefix and appends `/eth/v1/beacon/blob_sidecars/<slot>` directly, with no comma splitting and no fallback.
- **Conclusion:** `GAS_ORACLE_L1_BEACON_RPC` **cannot** take several comma separated endpoints, only one. This differs from morphnode (several, tried in order).
- **Handling:** gas-oracle uses `https://beacon.hoodi.ethpandaops.io`; morphnode gets two.
- **Effect on the plan:** this was the "to be confirmed" item of TODO P6-3; it is confirmed now and the comment in `env/hoodi.env.example` was corrected to match.

### I-006 the contracts toolchain works on Node 24 - risk R8 is gone

- **Result:** `yarn hardhat compile` and the full `yarn build` both pass on Node v24.19.0.
- **Effect on the plan:** the fallback "install Node 18/20 if it fails" of TODO P1-6 is no longer needed. Risk R8 of the PLAN can be closed.

### I-007 node-1 does not run Tendermint, only node-0 does - this simplified P5

- **Evidence:** the comment in `ops/devnet-morph/devnet/setup_nodes.py`: "node-1 runs with `MORPH_NODE_DERIVATION_VERIFY_MODE=layer1` and never starts tendermint; node-2 has no compose service at all". `TENDERMINT_PEERS = ("node0", "ha-node0", "ha-node1", "ha-node2")` does not contain node1.
- **Conclusion:** in single-sequencer mode only node-0 is a Tendermint node; node-1 rebuilds blocks entirely from the L1 batches and blobs. The `persistent_peers` of PBFT peers therefore has almost no use in this mode.
- **Effect on the plan:** node-1 loses its Tendermint ports in the port table of section 6 of the PLAN; TODO P5-1 gets a smaller scope. It also means that **whether node-1 agrees with node-0 depends entirely on whether the beacon chain blobs can be fetched**, which makes P7-2 more important.

### I-008 setup_nodes.py uses only the standard library - P1-8 passes

- **Result:** its only imports are `base64 hashlib json os re shutil subprocess sys`; Python 3.12.3 runs it directly, no `pip install` needed.
- **Note:** the script starts by checking whether `tendermint` is on PATH and calls `make install-tendermint` if not. When our driver copies that logic it must use the full path `bin/morphnode/tendermint` and not depend on PATH.

### I-009 a git commit is stopped by GPG signing - staged changes plus a patch instead

- **Symptom:** `git commit` fails with `gpg failed to sign the data ... Operation cancelled`.
- **Cause:** the git configuration of the repository forces commit signing, and this environment has no interactive GPG signing.
- **Handling:** I did **not** turn signing off to be able to commit (that is your signing policy). The three changed files stay in the **git index**, and a patch was exported to `patches/0001-hoodidev-config.patch` (166 lines).
- **Check:** none of our private keys appears in the patch; the public Anvil private key appears once, in the "forbidden" comparison constant of `hardhat.config.ts`.
- **For you to do:** if you want a commit on the `native-hoodi` branch, commit once yourself (with your signing), or tell me that I may skip signing on this branch for now.

### I-010 the "to be confirmed" items of P3 in the original plan are now all confirmed

See `notes/config-audit.md`. The two most important: `BLOCK_SIGNER_PRIVATE_KEY` is only used by the devnet to fund the staking addresses and is simply deleted on Hoodi; the stake of `register` is paid by the deployer, and the amount was lowered from 1 ETH to 0.01 ETH.

### I-011 `printf '%x'` overflows for 1e20 in the dry-run script - fixed

- **Symptom:** `printf: warning: 100000000000000000000: Numerical result out of range`; the balance set for the accounts in the fork was cut to 2^64-1 (about 18.4 ETH).
- **Cause:** bash `printf` only handles 64-bit integers.
- **Handling:** use `cast to-hex` instead. It made no difference to this dry run (18.4 ETH is enough), only the balance was not the 100 ETH that was intended.

### I-012 the gas price in the fork is much lower than what I measured

- **Symptom:** at 09:19 I asked Hoodi directly and got `eth_gasPrice` of about 1.08 gwei, while the deployer's real gas spend in the dry run works out to about 0.15 gwei.
- **Cause (a guess, not verified):** the anvil fork starts from the base fee of the fork point block, and the gas price of Hoodi itself fluctuates.
- **Handling:** the budget multiplies the total gas (which is certain) by several price levels, see `notes/budget.md`. Check the live price again before the real deployment.

### I-013 the fork is closed after the dry run, so the on-chain state cannot be sampled

- **Note:** `dryrun-fork.sh` stops the anvil it started when it ends, so after the dry run `cast call` can no longer check the state of the Rollup / L1Sequencer (TODO P4-11).
- **Guarantees that exist:** every step exited successfully; `s11_verify_deploy` checked that every deployed contract has code; `s32` checked that the owner of the L1Sequencer equals the deployer.
- **Suggestion:** do the sampling of P4-11 after the real deployment; or start another fork that **stays up** and rehearse P5 to P7 on it (see below).

### I-014 `tendermint testnet --n` is the number of **non-validators**, not the total - fixed

- **Symptom:** `tendermint testnet --v 1 --n 2 --hostname ... --hostname ...` fails with `testnet needs precisely 3 hostnames (number of validators plus non-validators)`.
- **Cause:** the number of hostnames is `--v` + `--n`. Upstream uses `--v 1 --n 5` with 6 hostnames; I took `--n` for the total.
- **Handling:** changed to `--v 1 --n 1` (1 validator node0 + 1 non-validator node1).
- **Verification:** `scripts/setup-nodes.py` was run in `run/nodes-test/` with the genesis files left by the dry run: the genesis block hash `be3cbc..5540f9` produced by both geth initialisations equals the L2 genesis hash in the `rollup.json` of the dry run; the node0 configuration has rpc/p2p/abci 26657/26656/26658, prometheus 26660, `block_sync=true`, `pex=false`, `persistent_peers=""`; node1 has no validator key; the validator public key in the genesis matches the `priv_validator_key` of node0.
- **Note:** `run/nodes-test/` is only a test product (it uses the L1 starting point of the dry run) and **cannot** be used for a real run; for a real run use `--run-dir run/l2` and the `genesis-l2.json` produced by the real deployment.

### I-015 the default metrics ports of three processes collide - separated in morph-native.sh

| Process | Default | Collides with | Handling |
|---|---|---|---|
| gas-oracle | `GAS_ORACLE_METRIC_ADDRESS` defaults to `0.0.0.0:6060` | metrics 6060 of morph-el-0 | set to `127.0.0.1:6070` |
| morphnode (node-1, layer1 verify mode) | `MORPH_NODE_METRICS_PORT` defaults to 26660 | the Tendermint prometheus 26660 of node-0 | set `MORPH_NODE_METRICS_SERVER_ENABLE=true`, `MORPH_NODE_METRICS_PORT=27660` |
| tx-submitter | metrics off by default (also off in compose) | - | enabled with `TX_SUBMITTER_METRICS_PORT=8060` for easier observation |

### I-016 `scripts/morph-native.sh` is written and tested without side effects

- **Tested:** syntax, usage without arguments, `status` (with no processes), `up` refusing before a deployment, an unknown process name, reading the contract addresses from the deployment file of the dry run.
- **Not tested:** really starting the processes. Reason: another devnet on this machine still holds 8545 and 8551 (the `el-0 :8545` in `status` read the height of another chain, which confirms the collision). It has to wait until that one is stopped and the L1 deployment is done before it can be verified end to end.

### I-017 the deployer becomes the user's own account

- **Background:** the user supplied their own deployer private key (not recorded here), which holds 36 ETH on Hoodi.
- **Warned:** it is better that a private key does not pass through the conversation. The user still gave it in the conversation, so that key is in the conversation record. It is a testnet account; **from now on treat it as "exposed"**, do not use it to hold real assets and do not reuse it on mainnet.
- **Handling:** written to `env/secrets.env` with mode 600; checked that the derived address equals the given address; replaced the old deployer address everywhere (4 places in `hoodidev.ts` and 8 in `hoodidev-deploy-config.json`) with the new one, staged again and exported the patch. 0 private keys in the patch.
- **Effect:** the owner of every contract is this account of the user. The previously generated account `0x0129…1A2c` never received any coins and is retired.
- **1 ETH is sent from the deployer to the submitter** as running funds for batch submission (`SUBMITTER_FUND_ETH=1`).

### I-018 first real deployment fails: "not readable right after it was mined" on the public RPC - hardened, rerun

- **Symptom:** the first contract (ProxyAdmin) of the deployment on real Hoodi was mined (transaction `0xbbcab7c1…`), but the following `owner()` call returned empty data (`CALL_EXCEPTION, data="0x"`) and the deployment script exited. The same scripts work perfectly on the anvil fork.
- **Check:** querying again right after the failure, the contract has code (2059 bytes) and `owner()` is the deployer - the contract is fine, the read request was just too early.
- **Cause (partly verified):** for each contract the deployment code does `await contract.deployed()` and immediately `assertContractVariable(...)` to read state. Several nodes sit behind a public RPC, and the node that confirmed the block may differ from the one that handles the next read. I observed that the block height of `0xrpc.io` jumps between two adjacent values (consistent with this model); ethpandaops was very stable in my 30 quick probes, so **this mechanism is an inference, not a direct proof of that one failure**.
- **Handling:** in `contracts/src/deploy-utils.ts` the two assertion functions (51 call sites) get a retry that is **off by default**: `MORPH_READ_RETRIES` (default 0 = as before), `MORPH_READ_RETRY_DELAY_MS` (default 2000). `deploy-l1.sh` sets 15 retries, 2 seconds apart, by default. A failed read or a value mismatch is retried, the result of the last attempt is thrown unchanged, so the assertion still reports the real problem.
- **Side effect:** the failed run left an orphan contract `0x2637…EEF45` (ProxyAdmin) and the deployer nonce is 1. The rerun deploys a whole new set; the orphan can be ignored and cost only a few cents of testnet coins.
- **Limit:** only the reads inside the assertion functions are covered. The `register` step has a few other reads (such as `registered()`); if the same problem shows up there, it needs the same treatment.

### I-019 second real deployment fails + switch to a consistency proxy at the request layer - rerun

- **Symptom:** after adding the assertion retries the run failed at another place, `console.log(await IProxyContract.admin())` at `deploy/013-DeployProxys.ts:27/227` (a debug print). 9 transactions had been sent by then (up to `Proxy__L1GatewayRouter`). It is a second read point of the same root cause; later steps such as `register` have more read points, and patching them one by one is not a way.
- **Handling:** I wrote `scripts/rpc-consistency-proxy.js` (about 100 lines, no dependencies) and put it between hardhat / the genesis tool / cast and the public RPC:
  1. it remembers "the highest block seen so far" (from receipts and `eth_blockNumber`), called the floor;
  2. it rewrites every state read on `latest` / `pending` to that concrete floor block number;
  3. when the upstream has not caught up yet, it waits and retries (every 500 ms, at most 30 seconds);
  4. write transactions, requests with an explicit block number and all other methods pass through unchanged.
- **A detail that only verification revealed:** this upstream does **not return an error for a block it has not caught up with, it returns `result: null`** (`eth_call`, `getBalance`, `getCode`, `getTransactionCount`, `getStorageAt` and `getBlockByNumber` all do; only `eth_estimateGas` reports `header not found`). My first version only recognised error text, which means it fixed nothing. Now a `null` result of a rewritten read is also treated as "not caught up yet".
- **Verification:** (1) pass-through, rewriting, a monotonically increasing `eth_blockNumber` and batch requests all work; (2) with a test hook making the proxy believe it had seen head+2: `owner()` was held for 17 seconds (21 retries) and then returned the correct deployer address, later reads took 276 ms; (3) requests with an explicit block number return at once and are not affected.
- **Wiring:** `deploy-l1.sh` enables it by default for an `https://` RPC (`USE_CONSISTENCY_PROXY=auto`), not for a local anvil; the proxy is stopped automatically on exit.
- **Limit:** it was written for the behaviour we measured (`null` / `header not found`). With another upstream the "not caught up" behaviour may differ; the proxy only guarantees monotonic reads and not correctness across a reorg, which is enough for a devnet deployment.
- **Leftover:** the first two failures left about 10 orphan transactions (a few orphan contracts); the deployer balance is 35.99 ETH, the effect is negligible.

### I-020 third real deployment fails: the upstream returns `rate-limit exceeded` - the proxy gets backoff and fallback endpoints

- **Symptom:** after about 100 seconds of progress through the consistency proxy, an `eth_call` (`admin()`) got `ProviderError: rate-limit exceeded`, which ethers throws as `CALL_EXCEPTION`, and the deployment exited. The proxy log shows not a single read retry, so this was not read inconsistency but rate limiting.
- **Investigation:** with plain `curl`, 150 requests each of `eth_blockNumber`, `eth_call`, `eth_estimateGas`, `eth_getTransactionCount`, `eth_getTransactionReceipt` and `eth_getBlockByNumber`, plus 150 `eth_blockNumber` on each of the other two endpoints, in a row: **none was rate limited**. So the limit is not triggered steadily by "the number of sustained requests" or "one method"; it looks more like a **momentary limit** of the public service (a shared quota). This is an inference, with no direct proof for that one occurrence.
- **Handling:** the proxy now has:
  1. on rate limiting (HTTP 429/503, or an error message containing rate limit / too many requests / quota / exceeded) and on network errors it **switches to the next upstream at once**; when every upstream refuses it backs off exponentially 0.5 -> 1 -> 2 -> 4 -> 8 seconds, at most 8 rounds;
  2. support for fallback upstreams (comma separated); `deploy-l1.sh` uses `0xrpc.io` and `publicnode` as fallbacks by default;
  3. `/stats` counts requests per method, rate-limit hits and failovers, so the traffic makes up can be seen later.
- **Verification (with a local fake upstream):** (A) the primary is rate limited all the time and the fallback is real Hoodi: the failover completes in 332 ms and returns the correct chain id and balance; (B) a single upstream that is limited for the first 3 requests and then recovers: backoff 0.5+1+2 seconds, success after 3568 ms in total.
- **Risk:** the block headers of several upstreams may be slightly ahead of or behind each other. Reads are pinned to a concrete block number by the floor, a lagging node returns null and is retried, so this risk is covered; a sent transaction may go to any upstream, and the receipt is polled by the client, so it is eventually consistent.
- **Leftover:** the three failures left about 20 orphan transactions in total; the deployer balance is 35.98 ETH, about 0.017 ETH was spent.

### I-021 fourth real deployment hangs in `initialize`: the floor of the consistency proxy is frozen - a bug of the proxy, fixed

- **Symptom:** `s10_deploy` (deployment) passed at once, `s11`, `s20` (genesis) and `s21` also passed, then `s30_initialize` hung for more than 18 minutes at "Upgrading the L1CrossDomainMessenger proxy...". The process used almost no CPU; in the proxy statistics `rateLimited=0`, `retries=0`, `eth_sendRawTransaction` stood at 38 while `eth_call` and `eth_chainId` slowly increased.
- **Root cause (reproduced by a self-test):** `deploy/015-MessengerInit.ts` sends an `upgradeToAndCall` transaction **without waiting for the receipt** and then polls `implementation()` every 3 seconds until it becomes the new address. My proxy pins reads on `latest` to the floor, and the floor is only updated when the client calls `eth_blockNumber` or gets a receipt - neither happens here, so the floor froze at the block **before** the upgrade transaction and the polling read the old state forever. **This is a bug of the proxy I wrote, not a problem of the RPC or the chain.**
- **Fix:**
  1. before handling a rewritten read, ask the upstream for its latest height at most once per second and update the floor (`PROXY_HEAD_REFRESH_MS`, default 1000);
  2. the `pending` nonce is handled separately: take the maximum of "the upstream pending", "the count at the floor block" and "the next nonce of the transactions the proxy itself has seen being sent", so that a transaction that was sent but not mined is not missed and a nonce is not reused;
  3. a new optional throttle `PROXY_MIN_INTERVAL_MS` (default 0 = off), for the need of "sleep between requests when rate limited".
- **Verification:** `scripts/rpc-consistency-proxy.selftest.js` reproduces the bug with a fake chain that produces a block per second: with refreshing off the polling still read the old value after 12 seconds (FAIL); with it on the new value was read 3 seconds after the chain passed the changing block. All four checks pass (the floor follows the chain, the pending nonce, the latest nonce is not polluted, explicit block numbers pass through).
- **About adding sleeps:** the proxy statistics of the fourth run show `rateLimited=0` and `failovers=0`, so **rate limiting was not triggered** and no sleep between contract deployments was needed this time. If rate limiting is triggered later, turn on `PROXY_MIN_INTERVAL_MS` (for example 300); the deployment code does not need to change.
- **Cleanup:** the directory of the hung run stays in `run/l1-attempt4-stuck/`. The contracts it had deployed and the upgrade transaction stay on the chain as orphans; since `initialize` deploys the implementation contracts again and the genesis file embeds the contract addresses, it cannot be continued in place, so the whole set is redone.
- **Another observation:** the deployer balance went from 35.98 ETH to 68.93 ETH in the meantime (not sent by me); it looks as if someone sent more coins.

### I-022 `cast send` does not read `ETH_PRIVATE_KEY`, and the step runner swallows errors - `setFirstSequencer` was once not sent, fixed and checked

- **Symptom:** `s33_fund_submitter` reports `Error accessing local wallet`; tracing it showed that `s32_first_sequencer` had **failed the same way** but was marked "ok" within 0 seconds. On the chain `getSequencer()` was still `no sequencer configured`.
- **Root cause 1:** the `cast send` of this cast version (Foundry 1.9.0) does not read the environment variable `ETH_PRIVATE_KEY` (earlier I had only tested it with `cast wallet address` and wrongly generalised the result to `cast send`).
- **Root cause 2:** `step()` calls the step function as `if ! "${fn}" ...`. In the context of an `if` condition bash **turns `set -e` off**, so a command failing in the middle of the function does not abort it and only the status of the last command decides; the last command of `s32` is an `echo`, so it "succeeded".
- **Fix:** (1) a new `scripts/send-tx.js` sends transactions with ethers, and the private key only comes in through the environment variable `KEY`, never on the command line; (2) `step()` becomes `set +e; ( set -e; fn ) ...; rc=$?; set -e`, so errexit really works inside a step; (3) `s32` and `s33` **read the result back from the chain** inside the step before they count as successful.
- **Lesson:** exit codes alone cannot be trusted. When a hardhat task goes wrong it often prints one line and then `return`s with exit code 0. So a new `scripts/verify-l1.sh` ignores the step exit codes completely and compares the on-chain state with the expectation.
- **Result:** after the fix the continued run succeeded for `s32`, `s33` and `s40`; `verify-l1.sh` has **53 passed, 0 failed** (owners and mutual references of Rollup/Messenger/MessageQueue/Submitter/L1Sequencer, the L2 chain id and genesis batch of the Rollup, the submitter's registration and stake, implementation and admin of all 21 proxies, the first sequencer).
- **Cleanup:** the wrong `s32` marker is kept as `run/l1/state/s32_first_sequencer.done.WRONG-nothing-was-sent`.

### I-023 the deployer balance rose by about 32 ETH again

- During the deployment the deployer balance went from 68.93 ETH to 100.87 ETH (the "spent" in the summary of `deploy-l1.sh` shows a negative number because it uses the balance recorded before the first attempt). It was not sent by me; presumably you sent more coins. Recorded only.

### I-024 port 6060 is taken by the Coder workspace agent - the morph-geth metrics move to 6160/6161

- **Symptom:** while checking the ports Morph needs, 6060 was held by the workspace's own agent, which must not be touched. So the geth metrics ports start at 6160.
- **Handling:** in `morph-native.sh` the metrics ports of morph-geth changed from 6060/6061 to 6160/6161; the port table in section 6 of the PLAN was changed to match.
- **Reminder:** 6060 is also geth's default metrics port, so every geth-like process started on this machine has to avoid 6060.

### I-025 the oracle key is not allowed to update the GasPriceOracle - in the upstream devnet owner and oracle are the same account, we split them

- **Symptom (found before starting the oracle):** in the L2 genesis `gasPriceOracleOwner` is the user's deployer, while the oracle process uses the separately generated `L2_GAS_ORACLE_PRIVATE_KEY`. On the chain `GasPriceOracle.owner()` is the deployer, the oracle key has `isAllowed=false` and an L2 balance of 0. All update functions (`setL1BaseFee...`) are `onlyAllowed` (owner or allow list).
- **Cause:** in the upstream devnet `gasPriceOracleOwner` and `L2_GAS_ORACLE_PRIVATE_KEY` are the same Anvil #0 account, so nobody noticed this coupling.
- **Handling:** `scripts/l2-bootstrap.sh`: with the development account that the L2 genesis pre-funds (the public Anvil #0 account, used only on this local private L2 that listens on 127.0.0.1) it sends 100 ETH to the deployer and 10 ETH to the oracle, and then the deployer calls `setAllowList([oracle],[true])` and reads back `isAllowed=true`.
- **Result:** the oracle's first update then succeeded (L2 transaction `0x7fa3…`).

### I-026 node-1 scans L1 at only 1 to 2 blocks every 15 seconds

- **Symptom:** in the log of node-1 (layer1 verify mode), 1 to 2 L1 blocks are fetched every 15 seconds (`derivation start pull rollupData form l1 startBlock=… end=…`). Hoodi has a block every 12 seconds, about 1.25 blocks per 15 seconds, and it handles 1 to 2 blocks per round, so the margin to catch up is small.
- **Effect:** the batch was at L1 block 4043361 and node-1 at 4043352; it took about 2 minutes to catch up and rebuild the blocks. Correctness is not affected, but **the rebuild delay depends on the L1 block time and on this polling rhythm**; it is not real time.
- **Not done:** the polling interval or range parameters were not tuned (the corresponding flag is not confirmed). If a lower rebuild delay is needed, this is the place to tune.

### I-027 the first L1 to L2 deposit fails: the L1 message was included but failed to execute on the L2 (status 0)

- **Symptom:** first run of `scripts/deposit-test.sh`: the L1 deposit transaction succeeded in Hoodi block 4043381 (status 1, gas 241464), the message was queued (`L1MessageQueue.nextCrossDomainMessageIndex = 1`). But the balance of the fresh receiving address `0x50d3…831b` on the L2 stayed 0 for 10 minutes and the script timed out.
- **Investigation:**
  1. the node-0 log only has 2 lines `failed to fetch L1 messages … block range extends beyond current head block` (see the item that hardened the proxy after I-026), which looked like a read problem;
  2. but the node-0 metrics `morphnode_syncer_message_count = 1` and `morphnode_executor_next_l1_message_queue_index = 1` show that the message **was read and included in a block**;
  3. scanning all L2 blocks found the only transaction of type `0x7e` (L1 message), in **L2 block 342**: `to` is the L2CrossDomainMessenger (`0x5300…0007`), `gas` 110000, **receipt status 0**, `gasUsed` 108798, 0 logs, calling `relayMessage`.
- **Conclusion (an inference, to be verified by the second deposit):** I reused `_gasLimit = 110000` from the repository's example task `deposit-l1-eth`; on this set of contracts the whole call chain of `relayMessage` fails after using 98.9% of the gas, so it is mostly **not enough gas**. **It is not that the L1 message was not delivered, and not that the L2 did not include it.**
- **The 0.01 ETH of the first deposit:** it is locked in the L1 gateway and did not arrive on the L2. It is testnet coin. The L1 Messenger of Morph has `replayMessage` (replay with more gas); no replay was done this time.
- **Another lesson (mine):** I had piped the deposit script into `| cut`, so the output was buffered until the script ended and I could see no progress during the 10 minutes of waiting; it now writes to a file directly.
- **Effect on the plan:** the default gas limit of `deposit-test.sh` is now 400000 and can be overridden with `GAS_LIMIT`. The result of the second deposit is in the next item.

#### I-027 conclusion (second deposit, gas limit 400000) - confirmed

- 0.01 ETH was deposited to the new address `0xA2ac…6357` in Hoodi block 4043433 (L1 gas 224386). **It arrived on node-0 after about 25 seconds**; **on node-1 after 391 seconds** (it has to wait until the batch 4 containing that L2 block is committed to L1 and then rebuild it from the blob).
- So the first failure really was an **insufficient `_gasLimit = 110000`**, not a problem of the path or the configuration. The 110000 of the repository's example task cannot be used on this deployment; give deposits at least a few hundred thousand.
- Afterwards all blocks that node-1 had (0 to 796) were compared with node-0 hash by hash: **0 differences**. The range contains both block 342 (with the failed L1 message transaction) and the block of the successful deposit, which shows that on both paths what node-1 rebuilds agrees with node-0.
- **Not done:** the `replayMessage` replay of the 0.01 ETH of the first failed deposit (testnet coin, small amount).

### I-028 after a restart the block producer node-0 never produces blocks again - a topology with a single Tendermint node cannot be restarted (restart test T5 fails)

- **Symptom:** T5 of `scripts/restart-test.sh` (stop node-0 for 15 seconds, start it again): the process is running, the RPC answers, the log has no error, but the L2 height is frozen (7675) and **the chain has stopped**. The block hashes from before the restart are unchanged (T5b passes, no fork).
- **Log signature (the same as the "silent stall" described in Morph's `ops/README.md`):** `ABCI Handshake height=7675` -> `Reactor waitSync=true` -> `Already upgraded to sequencer mode, consensus reactor will not start height=3 upgradeHeight=2` -> the last line is `derivation skipped: sequencer mode`, **and then no output at all**; the block production routine was not started.
- **Root cause (confirmed in the code, not guessed):**
  1. the block production routine is only started with `StartSequencerRoutines()` in `blocksync/reactor.go` after `if bcR.pool.IsCaughtUp()` (no configuration can get around it);
  2. the first line of `IsCaughtUp()` in `blocksync/pool.go` is `if len(pool.peers) == 0 { return false }` ("Need at least 1 peer to be considered caught up");
  3. in our topology node-0 is the **only** node running Tendermint (node-1 is in layer1 verify mode and does not start Tendermint), `persistent_peers` is empty, and the pool has no peer.
  4. The first start can produce blocks because it starts from height 0 and the single validator first runs the PBFT phase and upgrades into block production mode, which does not take this path; **after a restart the height is already beyond the upgrade height, the block pool has to be used, and so it hangs.**
- **This is an inherent limit of this topology, not introduced by running natively:** item 3 of the prerequisites in Morph's `ops/README.md` says "at least two nodes running Tendermint are needed, a node in layer1 verify mode does not count", and the single-sequencer topology of the upstream docker setup (node-0 + layer1 node-1) should have the same limit. **I have not verified this on the docker version; this sentence is inferred from the code.**
- **Handling:** a new `scripts/add-node2.py` adds a standard full node **node-2 (with morph-el-2, without a block production key)** to the existing run directory; it runs Tendermint and is the peer that always exists in the block pool of node-0; the `persistent_peers` of node-0 gets node-2. **node-1 stays unchanged**, because I do not want to lose its verification of "rebuilding independently from the L1 blob". Ports: Tendermint of node-2 26666/26667/26670, morph-el-2 8745/8746/8751/30305/6162.
- **A previous conclusion needs correcting:** when I reported "main line verification done" before, restart recovery was not included, which was exactly the item then listed under "not verified"; it is now proven that it really has a problem.

#### I-028 conclusion (full restart test rerun after adding node-2)

- `scripts/restart-test.sh` (T1 to T6, T8): **19 checks all pass, 0 fail**:
  - T1 `kill -9` node-1: it is started again by the supervisor shell within 5 seconds, continues rebuilding, the tip hash agrees;
  - T2 / T3 restart morph-el-1 / node-1: it continues rebuilding, the hashes agree;
  - T4 stop the L1 proxy for 20 seconds: L1 sync recovers, node-0 did not stop, no process exited;
  - **T5 restart the block producer node-0: block production resumes within 24 seconds (it used to stall forever), the block hashes from before the restart are unchanged, no fork;**
  - T6 restart morph-el-0: node-0 resumes block production;
  - T8 down and up everything: the height continues from 8196 (not from 0), the history block hashes are unchanged, every process is running, the tip hash of node-1 agrees.
- The 7563 block hashes that the three nodes already had were compared one by one during the recovery, 0 differences: that stall caused no fork.
- A text in the test script ("all 7 processes") became outdated after node-2 was added; the check itself uses the complete process list, and the text was changed.
- T7 (restart tx-submitter and wait for the next batch) was run separately, see the next item.

### Verification record: L2 to L1 withdrawal (P7-5) passes

- `scripts/withdraw-test.sh`: a 0.005 ETH withdrawal was initiated in L2 block 8341 (leaf index 0, `from` is the ETH gateway on the L2, `to` is the ETH gateway on L1); 343 seconds later the L1 Rollup lists the withdrawal root containing it; a sparse Merkle tree of depth 32 was rebuilt locally from all `AppendMessage` events of the L2, and **the rebuilt root agrees with the one on the chain**; L1 `proveAndRelayMessage` (block 4044651, status 1, gas 167527) emitted `RelayedMessage`; the balance of the new L1 receiving address went from 0.0 to 0.005 ETH.
- Offline self-test of the proof algorithm (`scripts/withdraw-proof.selftest.js`): it copies the contract's `_appendMessageHash` / `getTreeRoot` / `verifyMerkleProof` line by line, and all 210 cases (1 to 20 leaves x every index) agree.
- Only **one** withdrawal was verified (the tree holds a single leaf). With several withdrawals the siblings of a proof contain real leaves; the algorithm is covered by the offline self-test, but several withdrawals were not tried on the chain yet.

---

## 2026-11-27 (added with the challenger and the address changes of the pull request)

### I-029 node-2 is built from the genesis of `run/l1` whatever `L1_RUN` says - the whole L2 stops producing blocks

- **Symptom:** with a second deployment in another directory (`run/l1-v2` next to the old `run/l1`), the new L2 stopped after about 220 blocks and the committed batch index stayed at 1. All processes were `running`; the node-0 log showed `Error reconnecting to peer ... connection refused` (dialling node-2), the node-2 log `NewL2Block failed ... wrong parent hash`, and the height of el-2 stayed at 0.
- **Cause:** `add-node2.py` read the L2 genesis from `<run dir>/../l1/genesis/genesis-l2.json`. node-0 and node-1 were initialised from `L1_RUN` (correct), node-2 from `run/l1` (the old deployment). The block 0 hashes differ (`0x6d00d673…` on el-0, `0x4e07ce7e…` on el-2), so node-2 rejects every block; node-0 then has no Tendermint peer, which is I-028.
- **Fix:** `add-node2.py` takes an optional `--genesis`; `morph-native.sh setup` passes `"${L1_RUN}/genesis/genesis-l2.json"`. Without the flag the old default is kept.
- **How to recognise it:** `cast block 0 --field hash` on 8545 and 8745 must be equal; the node-2 log must not contain `wrong parent hash`.
- **Handling of the live environment:** `down`, move the wrong `nodes/node2` and `el2` to `run/archive/node2-wrong-genesis-<time>/`, run `add-node2.py` with `--genesis`, `up`. The L2 resumed producing blocks, and the batches continued.
- **Only a second deployment triggers it;** a single default deployment is not affected.

## 2026-11-30

### I-030 owner, admin and fee-recipient addresses were fixed in the configuration files

- **Symptom:** `hoodidev.ts` and `hoodidev-deploy-config.json` carried one account's address (contract admin, Submitter owner, challenger, L1/L2 fee recipients, token and oracle owners). Anyone else deploying got an L2 genesis owned by that account. (A dry run with a throwaway deployer and the old configuration still passed every step, so no failure was seen on the L1 side; the visible effect is the ownership of the L2 genesis and of the contracts that take their owner from the configuration.)
- **Fix:** `deploy-l1.sh` derives the addresses from `env/secrets.env`; `hoodidev.ts` reads `MORPH_DEPLOYER_ADDRESS`, `MORPH_CHALLENGER_ADDRESS` and `MORPH_BATCH_SUBMITTER_ADDRESS`; the genesis config has a `REPLACE_WITH_DEPLOYER_ADDRESS` placeholder filled into the generated copy in `s00_preflight`, which stops if any placeholder is left. `s31_register` reads `Submitter.isActive` back, because the hardhat task exits 0 even when it prints a failure (see I-022).
- **Also removed:** `l2StakingPks` (upstream devnet test private keys, read by nothing in this repository) from the genesis config, and every private key literal from the scripts: the public Anvil account is now recognised by its address, and the L2 dev account of `l2-bootstrap.sh` is derived at run time from the public Hardhat mnemonic.
- **Also changed:** private keys no longer appear in the arguments of any process (`ps`): `morph-native.sh` passes the process environment through the environment instead of the supervisor's argument list, and addresses are derived by `scripts/addr-of.js` from a key held in the environment.
