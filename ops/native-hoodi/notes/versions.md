# Versions (P1-9)

Recorded on 2026-11-18

## Source

| Item | Version |
|---|---|
| Morph repository | `ae987b15` (2026-11-11, "add reproduceable code for CICD (#1088)"), working branch `native-hoodi` |
| go-ethereum submodule | `1c528b351` (2026-11-09), tag `morph-v2.2.8` |

## Build environment

| Tool | Version |
|---|---|
| Go | 1.25.7 (Morph's `go.work` needs >= 1.24.0, which is met) |
| Rust | 1.95.0 (the Docker build uses 1.88) |
| Node | v24.19.0 |
| yarn | 1.22.22 |
| Foundry (cast / forge) | 1.9.0 |
| gcc | 13 |
| solc (downloaded by hardhat) | 0.8.24, evm target cancun |

## Binaries (`ops/native-hoodi/bin/`)

| Path | Version output | Size | Build time |
|---|---|---|---|
| `morph-geth/geth` | `Version: 2.2.8-mainnet` | 53 MB | 23 s |
| `morphnode/morphnode` | `--help` works (`--version` is not supported) | 52 MB | 35 s (together with tendermint) |
| `morphnode/tendermint` | `0.37.0-alpha.1` | 41 MB | |
| `tx-submitter/tx-submitter` | `v1.0.0-2.2.8-mainnet-ae987b15-1794400668` | 35 MB | 19 s |
| `gas-oracle/app` | needs environment variables to run (see I-004) | 25 MB | 2 min 20 s |

About 197 MB in total.

## Contracts toolchain

| Step | Result |
|---|---|
| `yarn install --frozen-lockfile` (in `contracts/`) | 1039 packages installed, 49 s |
| `yarn hardhat compile` | 223 Solidity files pass, 31 s, works with Node 24 |
| `yarn build` (the full one, the one `main.py` runs before deploying) | passes, 37 s; includes `autogen:artifacts`, `build:ts`, `typechain` and the `go build` diff-test tool |
| `git status` after compiling | clean (all products are ignored by `.gitignore`) |

## Logs

All build logs are in `run/build-logs/`: `p1-2-morph-geth.log`, `p1-3-node.log`, `p1-4-tx-submitter.log`, `p1-5-gas-oracle.log`, `p1-6-yarn-install.log`, `p1-6-hardhat-compile.log`, `p1-6-yarn-build.log`.
