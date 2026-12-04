# Funds budget (result of P2-5)

Basis: the whole of `scripts/deploy-l1.sh` was rehearsed on an anvil fork of Hoodi (`run/dryrun-1/`), and **every step succeeded**. Transactions in the fork do not spend any coin of public Hoodi.

## Measured

| Item | Value |
|---|---|
| Transactions sent by the deployer | **77** |
| Total gas | **51,304,680** (the largest one 4,780,806, far below the 60 million block gas limit) |
| Submitter stake (paid by the deployer) | 0.01 ETH (lowered in the configuration; the default is 1 ETH) |
| What the deployer actually spent in the dry run | 0.0179 ETH (about 0.0079 ETH gas + 0.01 ETH stake), at a gas price of about 0.15 gwei in the fork |
| Duration | about 2 minutes to deploy, about 2 minutes to initialise, about 4 minutes in total (no confirmations to wait for in the fork) |

## The deployer's need at different gas prices

(51,304,680 gas x price + 0.01 ETH stake)

| Hoodi gas price | The deployer needs |
|---|---|
| 0.15 gwei | about 0.018 ETH |
| 0.5 gwei | about 0.036 ETH |
| 1 gwei (I measured 1.08 gwei at 09:19) | about 0.061 ETH |
| 2 gwei | about 0.113 ETH |
| 5 gwei | about 0.267 ETH |

**Keep 0.2 ETH on the deployer** (it covers gas rising to about 3 gwei and leaves a margin). Check the gas price again right before the real deployment.

This covers the contract deployment only. A full run of `deploy-l1.sh` also sends `SUBMITTER_FUND_ETH` (1 ETH in the README flow) to the batch submitter and, when a challenger key is configured, tops the challenger up to `CHALLENGER_FUND_ETH` (0.2 ETH; nothing is sent for an account that already holds it). The preflight of `deploy-l1.sh` adds all of that to the 0.1 ETH deployment allowance and refuses to start when the deployer's balance is lower. So with a challenger key and an empty challenger account the deployer needs at least 0.3 ETH even with `SUBMITTER_FUND_ETH=0`, not 0.2.

## Submitter

- It was **not measured** this time: the submitter sent no transaction in the dry run (batches are only submitted once the L2 is running).
- It sends one blob transaction per batch. The blob fee itself is very low (the Hoodi blob base fee was about 0.05 gwei at the time); the main cost is execution gas.
- The batch interval is set by the configuration (`govBatchBlockInterval=200` blocks / `govBatchTimeout=600` seconds), roughly one batch every 10 minutes (faster when the L2 has transactions).
- **Estimate (not measured):** start with **0.1 ETH** and adjust to the real consumption once P6 is running; `TX_SUBMITTER_TX_FEE_LIMIT` has to be lowered.

## Conclusion

**The testnet coins needed are far fewer than I first feared: about 0.3 ETH in total is enough** (the deployment plus the submitter's running funds, without the optional challenger; with the challenger enabled add its 0.2 ETH top-up, see above). A faucet can usually give an amount of that order in one claim, so the risk R2 (not getting enough testnet coins) goes down, but claiming from a faucet has not been verified yet.
