# Runbook: Morph L2 (native processes) with public Hoodi as L1

This runbook is about **how to use** this setup. For **why it is built this way and the problems met on the way**, see `notes/issues.md`.

## 1. What it is

A private Morph L2 (chain id 53077) runs on this machine as native processes (no Docker). Its L1 is the **public Ethereum Hoodi testnet** (chain id 560048). The contracts are deployed on Hoodi, and batches are submitted to Hoodi as EIP-4844 blob transactions.

```
 public Hoodi: execution RPC (main ethpandaops, fallbacks 0xrpc.io / publicnode) + beacon RPC (ethpandaops / publicnode)
        ▲
   l1-proxy (local 127.0.0.1:18546, rpc-consistency-proxy.js) - every process reaches L1 through it
        ▲
 ┌──────┴─────────────────────────────────────────────────────────────────────────────┐
 │ morph-el-0 ◀▶ node-0   block producer (Tendermint, single validator, sequencer key)  │
 │ morph-el-1 ◀▶ node-1   layer1 verify mode: no Tendermint, re-derives from L1 blobs  │
 │ morph-el-2 ◀▶ node-2   full node with Tendermint, no sequencer key. **Only so node-0 can restart** │
 │ tx-submitter           submits the L2 batches to the Rollup on Hoodi and finalizes them │
 │ gas-price-oracle       writes the L1 fees into the L2 GasPriceOracle                  │
 │ challenger (optional)  compares batch roots, sends Rollup.challengeState on a mismatch │
 └──────────────────────────────────────────────────────────────────────────────────────┘
```

## 2. Prerequisites

- The build environment is in section 2 of the README. Every script checks the toolchain through `scripts/lib/env.sh`; when a tool is not on PATH, point the environment variable `MORPH_ENV_FILE` at a file that sets PATH. When you call `cast` by hand, make sure it is on PATH yourself.
- `go-ethereum` is a git submodule and is empty after a plain clone: run `git -C ../.. submodule update --init go-ethereum` (from `ops/native-hoodi/`; the submodule lives at the repository root) once before `scripts/build-all.sh`.
- The binaries are in `bin/`: `morph-geth/geth`, `morphnode/morphnode`, `morphnode/tendermint`, `tx-submitter/tx-submitter`, `gas-oracle/app`, `challenger/challenger` (`build-all.sh` builds them all; versions in `notes/versions.md`).
- The keys are in `env/secrets.env` (mode 600, **never commit it or paste it anywhere**); the template is `env/hoodi.env.example`. Five roles: deployer, sequencer, batch submitter, gas oracle, challenger (optional). You supply the deployer key; `scripts/init-secrets.sh` generates the other four, new ones every run.

## 3. Daily operation

Everything goes through `scripts/morph-native.sh`:

| Command | What it does |
|---|---|
| `status` | the 9 processes (plus the optional challenger), the heights of the three L2 nodes, the Hoodi height, proxy statistics, the batches committed on the Rollup |
| `up [NAME...]` | start all or the named processes (in dependency order). `challenger` is not in the default list: start it with `up challenger`, or set `CHALLENGER_ENABLE=1` in `env/secrets.env` |
| `down` | stop all processes (including the challenger), **chain data is kept** |
| `kill NAME` / `start NAME` | stop / start one process (after `kill` it is not restarted automatically) |
| `logs NAME` | follow the log of a process (files are in `run/l2/logs/`) |
| `setup` | create the run directories (including node-2) from the genesis that `deploy-l1.sh` produced |
| `clean logs` / `clean l2` | **nothing is deleted**, the data is only moved to `run/archive/`. `clean l2` has an important consequence, see section 7 |

Process names: `l1-proxy morph-el-0 node-0 morph-el-1 node-1 morph-el-2 node-2 tx-submitter gas-price-oracle`, and the optional `challenger`. Every process runs inside a self-restarting supervisor shell, so a crashed process is started again within 2 seconds.

## 4. Ports (all on 127.0.0.1)

| Process | HTTP | WS | Engine | p2p | metrics |
|---|---|---|---|---|---|
| morph-el-0 | 8545 | 8546 | 8551 | 30303 | 6160 |
| morph-el-1 | 8645 | 8646 | 8651 | 30304 | 6161 |
| morph-el-2 | 8745 | 8746 | 8751 | 30305 | 6162 |
| node-0 (Tendermint) | | | | 26656 | 26660; Tendermint rpc 26657 |
| node-1 | | | | no Tendermint | 27660 |
| node-2 (Tendermint) | | | | 26666 | 26670; Tendermint rpc 26667 |
| tx-submitter | | | | | 8060 |
| gas-price-oracle | | | | | 6070 |
| l1-proxy | 18546 (`/stats` shows statistics) | | | | |
| challenger (optional) | 8090 | | | | 6065 |

The geth metrics ports start at 6160 because 6060 is already taken in some environments; the challenger likewise avoids its defaults 8080 / 6060 (change them with `CHALLENGER_HTTP_PORT` / `CHALLENGER_METRICS_PORT`). **These ports (8545, 8551, 30303 and so on) are the same ones other local Ethereum devnets commonly use**, so two of them cannot run at the same time: `down` one first, or change the ports.

## 5. From zero

1. `git -C ../.. submodule update --init go-ethereum`, then `scripts/build-all.sh`: build every binary and install the contracts' dependencies.
2. `DEPLOYER_PRIVATE_KEY=0x... scripts/init-secrets.sh`: write `env/secrets.env` with your deployer key and four generated keys, and print the addresses. Get Hoodi test coins for the **deployer** address (it pays for the deployment and sends funds on to the batch submitter and the challenger).
3. Deploy the L1 contracts and generate the L2 genesis:
   ```bash
   source env/secrets.env
   RPC_URL=https://rpc.hoodi.ethpandaops.io RUN_DIR=$PWD/run/l1 WAIT_FINALIZED=1 SUBMITTER_FUND_ETH=1 scripts/deploy-l1.sh
   RPC_URL=https://rpc.hoodi.ethpandaops.io scripts/verify-l1.sh      # checks the on-chain state, does not trust exit codes
   ```
   About 20 to 45 minutes (about 13 of them waiting for Hoodi to finalize). **It spends testnet coins on a public chain and cannot be undone.**
   At the end `deploy-l1.sh` also runs s34: it adds the challenger to `Rollup.isChallenger` and tops it up to 0.2 ETH (`CHALLENGER_FUND_ETH`). The step is skipped when `env/secrets.env` has no `CHALLENGER_PRIVATE_KEY`; for an existing deployment run `scripts/register-challenger.sh`.
4. `scripts/morph-native.sh setup`, then `up`.
5. `scripts/l2-bootstrap.sh`: give the deployer and the oracle a balance on the L2 and put the oracle key on the GasPriceOracle allow list (without it gas-price-oracle has no permission to update).
6. Verify with the scripts of section 6.
7. (Optional) `scripts/morph-native.sh up challenger`, and verify as in "The challenger" of section 6.

## 6. Verification scripts

| Script | What it verifies | Time |
|---|---|---|
| `scripts/verify-l1.sh` | reads the contract state on Hoodi: owners, cross references, the genesis batch, the submitter's stake, implementation and admin of every proxy, the first sequencer (53 checks) | 1 minute |
| `scripts/deposit-test.sh` | L1 to L2 deposit to a fresh address, waits until both nodes have it | about 7 minutes |
| `scripts/withdraw-test.sh` | L2 to L1 withdrawal: builds the Merkle proof locally and claims on L1 | about 10 minutes |
| `scripts/restart-test.sh` | crash and restart recovery (T1 to T8, T7 has to be named separately) | about 35 minutes |
| `scripts/rpc-consistency-proxy.selftest.js` | 6 behaviours of the proxy (no network) | 10 seconds |
| `scripts/withdraw-proof.selftest.js` | the Merkle proof algorithm matches the contract line by line (210 cases) | 5 seconds |
| `scripts/probe-hoodi.sh` | rate-limit probe of the public RPCs | 1 minute |
| `scripts/register-challenger.sh` | adds the challenger to `Rollup.isChallenger` and funds it (idempotent, reads each result back from the chain; it is what s34 of `deploy-l1.sh` runs) | 1 minute |

To check that node-1 agrees with node-0, compare block by block with `cast block N --field hash --rpc-url http://127.0.0.1:8545 / 8645 / 8745` (blocks 0 to 7562, 7563 in total, were compared across the three nodes with 0 differences).

**The challenger (optional).** The challenger is an HTTP service that **does not poll**; it only acts when it is asked:

- `GET /batch/{index}`: reads the commit transaction of that batch on L1 and the same block on el-0, and compares the state root and the withdraw root. While the chain is honest it returns `"verdict":"match"`, otherwise `mismatch` / `inconclusive`. It sends no transaction.
- `POST /challenge` with body `{"batchIndex":N,"batchHash":"0x..."}`: it sends `Rollup.challengeState` **only** when that hash is exactly the one currently committed on L1 and the roots differ; every other case returns 4xx and sends nothing.
- It listens on `127.0.0.1:8090` (no authentication, so it only binds to localhost) with metrics on `127.0.0.1:6065`; it reaches L1 through the l1-proxy and reads the L2 from el-0 (an archive node, `--gcmode=archive`, which reading the withdraw root needs). Its account is `CHALLENGER_PRIVATE_KEY` from `env/secrets.env` (not the deployer).

```bash
scripts/morph-native.sh up challenger
curl -s http://127.0.0.1:8090/health                                   # {"status":"ok"}
FIN=$(cast call $ROLLUP 'lastFinalizedBatchIndex()(uint256)' --rpc-url "$L1_ETH_RPC")
curl -s http://127.0.0.1:8090/batch/$FIN            # 409 "batch already finalized"
curl -s http://127.0.0.1:8090/batch/$((FIN + 1))    # a committed, not yet finalized batch: "verdict":"match" (404 when there is none yet)
```

A successful challenge is a real transaction: it locks the deposit (`challengeDeposit`) and stops finalization until the Rollup owner calls `revertBatch`; once `proofWindow` has passed, the submitter that committed the batch is slashed. Do not send one casually. All options are in `challenger/env.example`.

## 7. Limits and pitfalls you must know

1. **node-2 cannot be removed.** After a restart the block producer node-0 only resumes block production when it has at least one Tendermint peer; without one it stalls silently (the process is up, the RPC is up, the log shows no error, the height is frozen). node-1 runs in layer1 verify mode and does not count as a Tendermint peer. See `notes/issues.md` I-028. node-2 must be built from the genesis of the deployment it belongs to (`L1_RUN`); a different genesis makes it reject every block with `wrong parent hash`.
2. **The L2 and the Rollup on L1 are bound one to one.** The batches already committed on L1 are bound to this L2 chain. If you empty the L2 and produce blocks from genesis again, the new blocks do not match the old batches and tx-submitter cannot continue. **Resetting the L2 means deploying the L1 contracts again** (with a new `RUN_DIR`), which is why `clean l2` only moves the data away.
3. **Give deposits enough gas.** The `110000` in the repository's examples makes the execution fail on the L2 in this deployment (the money stays locked in the L1 gateway). `deposit-test.sh` defaults to 400000.
4. **Public RPCs are unreliable.** Several nodes sit behind them: a block that was just mined may not be readable, and there is occasional rate limiting. `l1-proxy` solves both; every process should go through it, do not connect to Hoodi directly.
5. **node-1 is not real time.** It advances per batch, only after the batch is committed to L1, so it always lags by a few hundred blocks (about one batch).
6. **Do not treat the exit code of a `hardhat` task as success.** On errors they often print one line and still exit with 0. After deploying, read the on-chain state with `verify-l1.sh`.
7. **Owner, admin and fee recipient are the deployer; no such address is fixed in the repository.** `deploy-l1.sh` derives the addresses from the keys in `env/secrets.env`, passes them to `hoodidev.ts` through the environment and fills them into the generated genesis config (`run/l1/hoodidev-deploy-config.generated.json`). Whoever deploys is the owner. The sequencer set and the Tendermint and BLS public keys are fixed.
8. **The changes outside this directory are in git.** Only 4 files of the upstream repository are changed: `contracts/hardhat.config.ts` (adds the network `hoodidev`), `contracts/src/deploy-config/hoodidev.ts`, `ops/l2-genesis/deploy-config/hoodidev-deploy-config.json`, `contracts/src/deploy-utils.ts` (optional read retries).
9. **The challenger does not challenge by itself.** It does not poll L1; someone has to `POST /challenge`. After a successful challenge finalization stops and the owner has to close it with `revertBatch`; after `proofWindow`, `proveState` rules for the challenger, slashes the submitter that committed the batch, and puts the contract into `pending revert request`.

## 8. Cost (measured)

| Item | Value |
|---|---|
| L1 contract deployment | 77 transactions, 51.3 million gas; about 0.06 ETH at 1 gwei (including the 0.01 ETH submitter stake) |
| tx-submitter running | about 0.0004 ETH per batch; one batch about every 7 minutes, about 0.09 ETH per day |
| Challenger funding | 0.2 ETH sent at deployment (`CHALLENGER_FUND_ETH`); one challenge locks a 0.01 ETH deposit plus about 0.0002 ETH of gas |
| Losses while deploying | orphan contracts left by the first failed attempts, less than 0.2 ETH in total |

## 9. Troubleshooting

| Symptom | Likely cause and what to do |
|---|---|
| L2 height does not move, all processes are up | First check whether the node-0 log stops at `derivation skipped: sequencer mode`: node-2 is not running or not connected. Look at node-2 in `status`; its log should contain `Added peer`. If node-2 logs `wrong parent hash`, its genesis differs from node-0's: compare `cast block 0 --field hash` on 8545 and 8745 |
| node-1 height does not grow | Normal: it waits for the next batch to be committed. As long as `lastCommittedBatchIndex` in `status` grows, it is fine |
| `failed to fetch L1 messages ... beyond current head` | A lagging L1 backend; the proxy retries. Occasional, no action needed |
| gas-price-oracle reports `ErrCallerNotAllowed` | `l2-bootstrap.sh` was not run, so the oracle is not on the allow list |
| After a deposit the L2 shows nothing, but the L1 message is queued | Find the transaction of type `0x7e` on the L2 and look at its receipt: status 0 usually means `_gasLimit` was too small |
| Cannot start, port in use | First `scripts/morph-native.sh down`; another devnet or node on this machine using the same ports also conflicts (check with `ss -ltn`) |
| `up challenger` complains about a missing `CHALLENGER_PRIVATE_KEY` / `bin/challenger/challenger` | An old `env/secrets.env` has no such key (add one made with `cast wallet new`, then run `register-challenger.sh`); the binary needs `build-all.sh` first |
| `POST /challenge` returns `only challenger allowed` | The challenger account is not on `Rollup.isChallenger`: run `scripts/register-challenger.sh` |
| The challenger process keeps restarting | Look at `logs challenger`: it refuses to start when the chain behind the L2 RPC does not match the Rollup; make sure el-0 is running and `L1_RUN` points at the current deployment |

## 10. Reset and deployment records (added 2026-11-19, the whole flow has been redone once)

- `scripts/reset-env.sh plan|run|restore|list`: archives the run data (and optionally the build products with `--with-build`, and the keys with `--new-keys`) with `mv` into `run/archive/<timestamp>/`; `restore` moves the archived run data (and build products) back as it was, but it does not overwrite the current `env/secrets.env`: after a reset with `--new-keys`, copy the matching `env/archive/secrets-<timestamp>.env` back yourself before starting the old deployment (restore prints where it is). Nothing is deleted. It refuses to run when the submitter holds more than 0.02 ETH on L1; first move the money back to the deployer with `scripts/sweep-submitter.sh` (run `down` first).
- `scripts/export-deployment.sh NAME`: stores the contract addresses, the genesis files, the account addresses (no private keys), the versions and the test output of a deployment in `deployments/NAME/`. Export before resetting.
- Existing records: `deployments/devnet-1/` (old), `deployments/devnet-2/` (current).
- Order of a redo: sweep, export the old deployment, `reset-env run --with-build --new-keys`, `build-all`, `deploy-l1` (about 43 minutes, of which `s30_initialize` takes about 20), `verify-l1`, `setup`, `up`, `l2-bootstrap`, then the deposit / withdrawal / restart tests.
