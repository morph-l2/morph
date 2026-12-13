# Configuration audit (P3-4 ~ P3-7)

Conclusion first: **nobody needs to send coins to any staking address or to BLOCK_SIGNER on Hoodi; the deployer, however, must keep extra funds for the submitter's stake.**

## 1. Keys and addresses in the configuration

| Config item | Nature | Where it is used | What to do on Hoodi |
|---|---|---|---|
| `BLOCK_SIGNER_PRIVATE_KEY` | **public Anvil key** | only in `ops/devnet-morph/devnet/__init__.py:190`, to send 10 ETH to `l2StakingAddresses` on the devnet's L1; the Go genesis tool **does not read it at all** | remove |
| `BLOCK_SIGNER_ADDRESS` | address | nothing in the code reads it | keep the field, put the sequencer address in it; no real effect |
| `l2StakingAddresses / TmKeys / BlsKeys` | addresses and **public keys** | only go into the **L2 genesis** (`immutables.go`, the sequencer set of the L2Staking contract); never used to send a transaction on L1 | keep as is; **no need to fund them on Hoodi** |
| `l2StakingPks` | upstream devnet test private keys | nothing in this repository reads it (the devnet driver used it for the funding above) | **removed from `hoodidev-deploy-config.json`**, so that no private key is stored in this configuration |
| `finalSystemOwner / proxyAdminOwner / gasPriceOracleOwner / recordOracleAddress / morphTokenOwner` | owners of L2 contracts | L2 genesis | the deployer address, filled in by `deploy-l1.sh` (placeholder `REPLACE_WITH_DEPLOYER_ADDRESS` in the tracked file) |
| `l1FeeVaultRecipient / sequencerFeeVaultRecipient / l2BridgeFeeVaultRecipient` | fee recipient addresses | L2 genesis | the deployer address, filled in the same way |

## 2. `l1StartingBlockTag` (P3-5)

- Format: geth's `rpc.BlockNumberOrHash`. It can be a label such as `"earliest"` / `"latest"`, a hexadecimal block number string (for example `"0x3da3eb"`), or `{"blockHash": ...}`.
- The genesis tool (`cmd/genesis/cmd.go`) fetches this L1 block with `BlockByNumber` / `BlockByHash` and writes its **hash, height and timestamp** into `rollup.json` (`L2Time = l1StartBlock.Time()`).
- The default `earliest` is block 0 of Hoodi, which would make the L1 starting point of rollup.json the genesis block of March 2025.
- **How to set it:** before sending the first deployment transaction, take the latest Hoodi block number at that moment (hexadecimal), write it into the configuration, then run the genesis tool.
- The tracked file holds a placeholder that **cannot be parsed on purpose**, `REPLACE_WITH_HOODI_START_BLOCK_HEX`, so forgetting to replace it fails at once instead of silently using a wrong value.
- The node's `MORPH_NODE_SYNC_START_HEIGHT` uses the same block number.

## 3. Fields that main.py injects at run time (our driver has to handle them itself)

| Field written by main.py | Does it take effect | What we do |
|---|---|---|
| `l1GenesisBlockTimestamp` | **No.** The `DeployConfig` struct has no such field, so it is ignored | do not write it |
| `l1StartingBlockTag = earliest` | Yes, but it does not suit Hoodi | replace it with the starting block number at deployment time |
| `l1StakingProxy = 0x...dEaD` | **Required.** When it is 0, `config.go` first looks for a deployed L1Staking and fails if it finds none; L1Staking is retired | written straight into `hoodidev-deploy-config.json` (done) |

## 4. `register` and staking (P3-6)

- `hardhat register` (`contracts/deploy/021-SubmitterRegister.ts`): the owner first calls `addSubmitter(submitter)`, then `stake(submitter, {value: minimumStake - currentStake})`.
- **The owner (deployer) pays the stake**, not the submitter.
- `submitterMinimumStake` and `submitterChallengeDeposit` default to **1 ETH** each in the configuration. The contract only requires them to be greater than 0.
- We set both to **0.01 ETH** (in `hoodidev.ts`), so the deployer needs only about 0.01 ETH extra for the stake.
- Whether such a small value is converted correctly by `parseEther` and the like was checked in the anvil fork dry run.

## 5. `hardhat fund` (P3-7)

- It sends **100 ETH** to every account in `batchSubmitterPks` (when the balance is below about 10 ETH). That is not feasible on Hoodi.
- **The driver does not call it.** When needed, send the submitter a small amount by hand (the amount is determined by the dry run of P2-5).
