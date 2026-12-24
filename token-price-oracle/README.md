# Token Price Oracle

Token Price Oracle service monitors token prices and updates the price ratio between tokens and ETH to L2 on-chain contracts, enabling Alt Fee Token functionality.

## Features

- **Real-time Price Monitoring**: Fetches token USD prices from Chainlink, Pyth Hermes, the resolved price API, Bitget, Binance, and OKX
- **Price Ratio Calculation**: Computes price ratio between tokens and ETH
- **Threshold-based Updates**: Only updates on-chain when price change exceeds threshold, saving Gas
- **Batch Updates**: Updates multiple token prices in a single `batchUpdatePrices` transaction
- **Fallback Mechanism**: Supports automatic switching between multiple data sources
- **Transaction Management**: Prevents nonce conflicts, supports local and external signing
- **Prometheus Monitoring**: Provides operational metrics

## Quick Start

### Environment Variables (Local Signing Mode)

```bash
# Required
export TOKEN_PRICE_ORACLE_L2_ETH_RPC="https://rpc.morphl2.io"
export TOKEN_PRICE_ORACLE_PRIVATE_KEY="0x..."  # Required for local signing only
export TOKEN_PRICE_ORACLE_BITGET_API_BASE_URL="https://api.bitget.com"
export TOKEN_PRICE_ORACLE_TOKEN_MAPPING_BITGET="1:BTCUSDT,2:ETHUSDT"

# Optional: prefer oracle feeds first, fallback to CEX sources
export TOKEN_PRICE_ORACLE_PRICE_FEED_PRIORITY="chainlink,pyth,bitget,binance,okx"
export TOKEN_PRICE_ORACLE_CHAINLINK_RPC="https://ethereum-rpc.publicnode.com"
export TOKEN_PRICE_ORACLE_CHAINLINK_ETH_USD_FEED="0x..."
export TOKEN_PRICE_ORACLE_CHAINLINK_MAX_STALENESS="1h"
export TOKEN_PRICE_ORACLE_TOKEN_MAPPING_CHAINLINK="1:0x...,2:0x..."
export TOKEN_PRICE_ORACLE_PYTH_HERMES_BASE_URL="https://hermes.pyth.network"
export TOKEN_PRICE_ORACLE_PYTH_API_KEY="..."
export TOKEN_PRICE_ORACLE_PYTH_ETH_USD_PRICE_ID="0xff61491a931112ddf1bd8147cd1b641375f79f5825126d665480874634fd0ace"
export TOKEN_PRICE_ORACLE_PYTH_MAX_STALENESS="1h"
export TOKEN_PRICE_ORACLE_TOKEN_MAPPING_PYTH="1:0x...,2:0x..."
export TOKEN_PRICE_ORACLE_TOKEN_MAPPING_BINANCE="1:BTCUSDT,2:ETHUSDT"
export TOKEN_PRICE_ORACLE_TOKEN_MAPPING_OKX="1:BTC-USDT,2:ETH-USDT"

# Optional
export TOKEN_PRICE_ORACLE_PRICE_UPDATE_INTERVAL="1m"
export TOKEN_PRICE_ORACLE_PRICE_THRESHOLD="100"  # 1% (100 bps)
export TOKEN_PRICE_ORACLE_METRICS_SERVER_ENABLE="true"
export TOKEN_PRICE_ORACLE_METRICS_PORT="6060"
export TOKEN_PRICE_ORACLE_LOG_LEVEL="info"
```

> **Note**: `PRIVATE_KEY` is only required when using local signing mode. For production, use [External Signing](#external-signing-recommended-for-production) instead.

### Build and Run

```bash
# Build
make build

# Run
./build/bin/token-price-oracle

# Or use Docker
make docker-build
docker run -d \
  -e TOKEN_PRICE_ORACLE_L2_ETH_RPC="..." \
  -e TOKEN_PRICE_ORACLE_PRIVATE_KEY="..." \
  -e TOKEN_PRICE_ORACLE_BITGET_API_BASE_URL="..." \
  -e TOKEN_PRICE_ORACLE_TOKEN_MAPPING_BITGET="..." \
  morph/token-price-oracle:latest
```

## Configuration

### Required (All Modes)

| Environment Variable | Description |
|---------------------|-------------|
| `TOKEN_PRICE_ORACLE_L2_ETH_RPC` | L2 node RPC endpoint |

The optional price-feed priority defaults to `bitget`. Each enabled feed
requires its own mapping and configuration from the feed sections below.

### Required (Local Signing Mode Only)

| Environment Variable | Description |
|---------------------|-------------|
| `TOKEN_PRICE_ORACLE_PRIVATE_KEY` | Signing private key (not needed if using external signing) |

### Optional

| Environment Variable | Default | Description |
|---------------------|---------|-------------|
| `TOKEN_PRICE_ORACLE_PRICE_UPDATE_INTERVAL` | `1m` | Price update interval |
| `TOKEN_PRICE_ORACLE_PRICE_THRESHOLD` | `100` | Update threshold (basis points, 100=1%) |
| `TOKEN_PRICE_ORACLE_PRICE_FEED_PRIORITY` | `bitget` | Price feed priority (`chainlink`, `pyth`, `resolved`, `bitget`, `binance`, `okx`) |
| `TOKEN_PRICE_ORACLE_METRICS_SERVER_ENABLE` | `false` | Enable metrics server |
| `TOKEN_PRICE_ORACLE_METRICS_HOSTNAME` | `0.0.0.0` | Metrics server hostname |
| `TOKEN_PRICE_ORACLE_METRICS_PORT` | `6060` | Metrics server port |
| `TOKEN_PRICE_ORACLE_LOG_LEVEL` | `info` | Log level |
| `TOKEN_PRICE_ORACLE_LOG_FILENAME` | - | Log file path |

### Chainlink Feed

| Environment Variable | Default | Description |
|---------------------|---------|-------------|
| `TOKEN_PRICE_ORACLE_CHAINLINK_RPC` | - | RPC endpoint used to read Chainlink AggregatorV3 feeds |
| `TOKEN_PRICE_ORACLE_CHAINLINK_ETH_USD_FEED` | - | Chainlink ETH/USD AggregatorV3 feed address |
| `TOKEN_PRICE_ORACLE_CHAINLINK_MAX_STALENESS` | `1h` | Maximum accepted age of Chainlink rounds |
| `TOKEN_PRICE_ORACLE_TOKEN_MAPPING_CHAINLINK` | - | TokenID to token/USD AggregatorV3 feed mapping |

### Pyth Hermes Feed

Pyth is consumed as an off-chain Hermes data source. The service reads parsed prices from Hermes and still writes the existing `priceRatio` to `L2TokenRegistry`; it does not submit Pyth updates on-chain.

Hermes requires authentication from 2026-08-18 on both the current and the upgraded endpoint, so `PYTH_API_KEY` is mandatory whenever the pyth feed is enabled. Register for a key at [Pyth Terminal](https://terminal.pyth.network) and see the [upgrade guide](https://docs.pyth.network/price-feeds/core/upgrade/preparing) for the endpoint migration.

| Environment Variable | Default | Description |
|---------------------|---------|-------------|
| `TOKEN_PRICE_ORACLE_PYTH_HERMES_BASE_URL` | `https://hermes.pyth.network` | Pyth Hermes API base URL. Set `https://pyth.dourolabs.app/hermes` to move to the upgraded endpoint ahead of the cutover |
| `TOKEN_PRICE_ORACLE_PYTH_API_KEY` | - | Pyth Hermes API key, required whenever `pyth` is in the priority list |
| `TOKEN_PRICE_ORACLE_PYTH_ETH_USD_PRICE_ID` | - | Pyth ETH/USD price ID |
| `TOKEN_PRICE_ORACLE_PYTH_MAX_STALENESS` | `1h` | Maximum accepted age of Pyth publish time |
| `TOKEN_PRICE_ORACLE_PYTH_MAX_CONFIDENCE_BPS` | `0` | Maximum confidence interval relative to price in BPS; `0` disables the check |
| `TOKEN_PRICE_ORACLE_TOKEN_MAPPING_PYTH` | - | TokenID to token/USD Pyth price ID mapping |

### Resolved Price API Feed

The `resolved` feed reads prices from a resolved price service through
`POST <base-url>/api/v1/price/resolved/batch`. Tokens are identified by chain name
and contract address; the service decides per token whether the price comes from
on-chain data or from an exchange, and reports the choice as `priceFrom`, which the
feed logs.

The ETH leg and all mapped tokens are read in one request per cycle. A token the
service flags as suspicious, or returns with a non-positive price (which is how it
reports a token it cannot price), is left unresolved so the next feed in the
priority list can supply it. An unusable ETH price fails the feed for that cycle.
The API returns no price timestamp, so this feed cannot enforce a staleness limit.

| Environment Variable | Default | Description |
|---------------------|---------|-------------|
| `TOKEN_PRICE_ORACLE_RESOLVED_PRICE_API_BASE_URL` | - | Service base URL, without the `/api/v1/price` path. Required when `resolved` is enabled |
| `TOKEN_PRICE_ORACLE_RESOLVED_PRICE_ETH_ASSET` | `eth/` | Asset priced as ETH/USD, as `chain/contract` |
| `TOKEN_PRICE_ORACLE_TOKEN_MAPPING_RESOLVED` | - | TokenID to `chain/contract` mapping, e.g. `1:eth/0xdac17f958d2ee523a2206206994597c13d831ec7,2:bnb/`. An empty contract means the chain's native coin |
| `TOKEN_PRICE_ORACLE_RESOLVED_PRICE_GATEWAY_APP_ID` | - | App ID issued by the gateway in front of the service |
| `TOKEN_PRICE_ORACLE_RESOLVED_PRICE_GATEWAY_ACCESS_KEY` | - | Access key issued by the gateway |
| `TOKEN_PRICE_ORACLE_RESOLVED_PRICE_GATEWAY_SECRET_KEY` | - | Secret key issued by the gateway |

The three gateway variables are needed only when the service is reached through the
internal gateway (for example across VPCs); set all of them or none. When set, every
request carries the `x-upexgw-*` headers, signed as
`Hex(HMAC-SHA256(appid + ak + path + timestamp + nonce, sk))`, where `path` is the
full request path including any prefix in the base URL.

### CEX Feeds

| Environment Variable | Default | Description |
|---------------------|---------|-------------|
| `TOKEN_PRICE_ORACLE_BITGET_API_BASE_URL` | - | Bitget API base URL, required when Bitget is enabled |
| `TOKEN_PRICE_ORACLE_TOKEN_MAPPING_BITGET` | - | TokenID to Bitget trading pair mapping, e.g. `1:BTCUSDT` |
| `TOKEN_PRICE_ORACLE_BINANCE_API_BASE_URL` | `https://api.binance.com` | Binance API base URL |
| `TOKEN_PRICE_ORACLE_TOKEN_MAPPING_BINANCE` | - | TokenID to Binance trading pair mapping, e.g. `1:BTCUSDT` |
| `TOKEN_PRICE_ORACLE_OKX_API_BASE_URL` | `https://www.okx.com` | OKX API base URL |
| `TOKEN_PRICE_ORACLE_TOKEN_MAPPING_OKX` | - | TokenID to OKX instrument mapping, e.g. `1:BTC-USDT` |

Example priority with oracle feeds first and CEX fallback:

```bash
TOKEN_PRICE_ORACLE_PRICE_FEED_PRIORITY=chainlink,pyth,bitget,binance,okx
TOKEN_PRICE_ORACLE_TOKEN_MAPPING_CHAINLINK=1:0x...,2:0x...
TOKEN_PRICE_ORACLE_TOKEN_MAPPING_PYTH=1:0x...,2:0x...
TOKEN_PRICE_ORACLE_TOKEN_MAPPING_BINANCE=1:BTCUSDT,2:ETHUSDT
TOKEN_PRICE_ORACLE_TOKEN_MAPPING_OKX=1:BTC-USDT,2:ETH-USDT
```

### External Signing (Recommended for Production)

| Environment Variable | Description |
|---------------------|-------------|
| `TOKEN_PRICE_ORACLE_EXTERNAL_SIGN` | Enable external signing (`true`/`false`) |
| `TOKEN_PRICE_ORACLE_EXTERNAL_SIGN_ADDRESS` | Signing account address |
| `TOKEN_PRICE_ORACLE_EXTERNAL_SIGN_APPID` | External signing service AppID |
| `TOKEN_PRICE_ORACLE_EXTERNAL_SIGN_CHAIN` | Chain identifier |
| `TOKEN_PRICE_ORACLE_EXTERNAL_SIGN_URL` | External signing service URL |
| `TOKEN_PRICE_ORACLE_EXTERNAL_SIGN_RSA_PRIV` | RSA private key (PEM format) |

## Price Calculation

### Price Ratio Formula

```
priceRatio = tokenScale × tokenPriceUSD × 10^(18 - tokenDecimals) / ethPriceUSD
```

### Threshold

Threshold is specified in basis points (bps):
- 1 bps = 0.01%
- 100 bps = 1%
- 10000 bps = 100%

On-chain prices are only updated when price change exceeds the threshold, avoiding unnecessary Gas costs.

## Monitoring

### Prometheus Metrics

When metrics server is enabled, access `http://<host>:<port>/metrics`:

| Metric | Type | Description |
|--------|------|-------------|
| `last_successful_update_timestamp` | Gauge | Last successful update timestamp |
| `updates_total{type="updated"}` | Counter | Actual update count |
| `updates_total{type="skipped"}` | Counter | Skipped update count |
| `update_errors_total{type="price"}` | Counter | Update error count |
| `account_balance_eth` | Gauge | Oracle account balance |

### Health Check

```bash
curl http://<host>:<port>/health
```

### Suggested Alert Rules

```yaml
# Price not updated for a long time
- alert: TokenPriceOracleStalled
  expr: time() - last_successful_update_timestamp > 300
  for: 1m
  labels:
    severity: critical

# Low account balance
- alert: TokenPriceOracleLowBalance
  expr: account_balance_eth < 0.1
  for: 5m
  labels:
    severity: warning
```

## Project Structure

```
token-price-oracle/
├── cmd/              # Entry point
├── flags/            # CLI flags definition
├── config/           # Configuration loading
├── client/             # Client wrappers
│   ├── l2_client.go    # L2 chain client
│   ├── price_feed.go   # Price feed interface
│   ├── bitget_sdk.go   # Bitget API client
│   ├── cex_feed.go     # Binance and OKX API clients
│   ├── chainlink_feed.go # Chainlink AggregatorV3 client
│   ├── pyth_feed.go    # Pyth Hermes client
│   ├── resolved_feed.go # Resolved price API client
│   └── sign.go         # External signing
├── updater/          # Update logic
│   ├── token_price.go # Price updater
│   ├── tx_manager.go  # Transaction manager
│   └── factory.go     # Factory methods
├── metrics/          # Prometheus metrics
└── README.md         # This document
```

## Development

```bash
# Run tests
make test

# Test Bitget price feed (requires network)
go test ./client -run TestBitgetPriceFeed -v

# Format code
go fmt ./...

# Local run
cp env.example .env
# Edit .env configuration
source .env && make run
```

To run against a local devnet, where genesis pre-registers the test tokens the
oracle prices, see [`DEVNET_SETUP.md`](DEVNET_SETUP.md).

## License

MIT
