# Running a devnet

All commands run from the repo root. Everything is driven by the `Makefile`; the
compose files live in `ops/docker/`.

## Launch

| Command | L2 execution client |
| --- | --- |
| `make devnet-up` | geth |
| `make devnet-up-reth` | reth |

L1 only: `make devnet-l1`.

Both bring up L1 (`layer1-el` / `layer1-cl` / `layer1-vc`), deploy the L1
contracts, generate the L2 genesis, and start four L2 validators plus
`tx-submitter-0` and `gas-price-oracle`. First run builds images and takes a
while; later runs reuse them.

## Consensus

The L2 runs Alpenglow from its genesis block. `node-0` to `node-3` are four
validators with equal stake, each paired with its own execution client
(`morph-el-0` to `morph-el-3`). There is no single sequencer: the leader changes
every four slots, following a schedule every node derives from the genesis hash.

- With all four up, a block is finalized after one round of votes (80% of the
  stake).
- With one down, blocks are finalized after two rounds (60%), and the slots the
  missing validator should have led are skipped after a timeout.
- With two down nothing is finalized until one comes back.

Four equal validators tolerate one that is down, not one that lies: Alpenglow
is safe below 20% Byzantine stake, and one of four is 25%.

Every node home (`ops/docker/.devnet/node<N>/config/`) holds:

| File | What it is |
| --- | --- |
| `config.toml` | only `[p2p]`, `moniker` and `[instrumentation]` are read |
| `node_key.json` | the node's p2p identity |
| `validator_key.json` | the node's Alpenglow (BLS) key; without it the node only follows the chain |
| `validators.json` | the validator set, identical on all four |

The keys and the validator set are fixed test fixtures in `ops/docker/node<N>/`
and `ops/docker/validators.json`. Never use them outside a devnet. A fresh set
is made with `morphnode alpenglow-keygen`, which prints the `validators.json`
entry for the key it writes.

The nodes poll L1 every second (`MORPH_NODE_SYNC_POLL_INTERVAL=1s`) instead of
the default 15: a validator only votes for a block whose L1 messages it has
synced itself, so a deposit that the leader has seen and the others have not
costs skipped slots until they catch up.

Block time is the node default of 400 ms and every slot produces a block, so an
idle devnet still grows by about 2.5 blocks per second. Set
`MORPH_NODE_ALPENGLOW_BLOCK_TIME` on the four nodes to slow it down.

## Endpoints

| | RPC | WS |
| --- | --- | --- |
| L1 | `9545` | `9546` (beacon `4000`) |
| `morph-el-0` | `8545` | `8546` |
| `morph-el-1` | `8645` | `8646` |
| `morph-el-2` | `8745` | `8746` |
| `morph-el-3` | `8845` | `8846` |

The nodes serve no RPC of their own. Their Prometheus metrics are on `26660`
inside each container.

The execution-layer services are named `el` rather than `geth` because either
client can back them: `docker-compose-devnet.yml` defines them as geth and
`docker-compose-reth.yml` overrides them to reth.

## Execution-layer peering

Discovery is off everywhere (`--nodiscover` / `--disable-discovery`), so peers
are configured explicitly and the topology is fixed: every execution client
knows the three others.

- geth reads `static-nodes.json`, mounted into all four.
- reth ignores that file and takes `--trusted-peers` on the command line.

The mesh is what lets a transaction sent to any one client reach the pool of
whichever validator leads next. A client cut off from the others still executes
blocks, but its validator proposes blocks without the transactions sent
elsewhere.

Both clients derive their identity from the same `nodekey<N>` files, so a
node's enode is the same whichever client is running. reth needs
`--p2p-secret-key` for this; without it, it invents a random identity per
datadir and no peer list can be written in advance. The key files must not have
a trailing newline — reth rejects those with `malformed or out-of-range secret
key`, while geth tolerates them either way.

## Consensus-layer peering

`setup_nodes.py` writes `persistent_peers` for every node home, deriving each
node ID from the `node_key.json` that ends up installed — which is why the key
files are copied before the peer list is built. Overwriting a `node_key.json`
changes the node's identity, so a hardcoded ID silently goes stale.

Every validator lists the three others. Votes are sent directly from each
validator to its peers and are not relayed, so the validators must form a full
mesh; certificates and blocks are relayed.

Each geth serves metrics on `6060` inside its container, with
`--metrics.expensive` on. Without that flag every counter behind
`metrics.EnabledExpensive` stays zero, which blanks `chain/account/*` and
`chain/storage/*` and also makes `chain/execution` wrong: it is computed as
processing time minus trie time, so with the trie terms at zero it reports all
processing as EVM execution.

Two traps if you set the flag yourself:

- It only works as a bare flag. `--metrics.expensive=true` is silently ignored,
  because `metrics.init()` string-compares `os.Args` before flag parsing. For the
  same reason a TOML config file cannot enable it.
- Its "Enabling expensive metrics collection" log line never appears — `init()`
  runs before the log handler is configured. Check a metric value, not the log.

## Restarting, stopping, cleaning

```sh
make devnet-down          # stop containers, keep all data
make devnet-clean-build   # wipe L1 + L2 data and generated config, keep images
make devnet-clean         # the above, and delete the morph images too
make devnet-l1-clean      # wipe L1 only
make devnet-logs          # follow logs
```

To restart while keeping the chain, use `docker compose restart` or
`down` + `up -d` in `ops/docker/` — **not** `make devnet-up`, which re-runs the
whole bootstrap.

A few things worth knowing before you debug a failed clean:

- **A full clean must include L1.** `layer1/genesis/` is generated, and a stale
  copy leaves the beacon chain stuck at `head_slot=0`. `devnet-clean-build`
  already depends on `devnet-l1-clean`; if you clean by hand, do both.
- **Start Docker first.** Cleaning with the daemon down silently does nothing.
- **`make devnet-up` does not rebuild images.** After changing `go-ethereum` or
  `node` sources, rebuild explicitly or you will keep running the old binary.
- **An old `.devnet` is regenerated.** `setup_nodes.py` deletes a
  `ops/docker/.devnet` left by the single-sequencer devnet, L2 chain data
  included. L1 and the generated L2 genesis are left alone, so run
  `make devnet-clean-build` first for a clean start.
- **Stale `geth.ipc`.** If an execution client logs
  `IPC opening failed ... operation not supported` and then serves no RPC, delete
  `ops/docker/.devnet/el<N>/geth.ipc` and restart it. The socket cannot be
  re-bound over on a bind-mounted volume.
