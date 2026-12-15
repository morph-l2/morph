# Hoodi public endpoint probe results (P2-1, P2-2)

Probed on 2026-11-18. Script: `scripts/probe-hoodi.sh` (concurrency 20 x 3 rounds, read-only, only small-scale concurrency against public services). Raw output: `notes/hoodi-probe-raw.txt`.

## Rate limits

| Endpoint | Type | Result of 60 requests | Mean latency |
|---|---|---|---|
| `https://0xrpc.io/hoodi` | EL | all 200 | 0.92 s |
| `https://rpc.hoodi.ethpandaops.io` | EL | all 200 | 0.39 s |
| `https://beacon.hoodi.ethpandaops.io` | beacon | all 200 | 0.46 s |
| `https://ethereum-hoodi-beacon-api.publicnode.com` | beacon | all 200 | 0.06 s |

**There was no rate limiting at this concurrency.** The limits under higher or sustained concurrency were not measured.

## eth_getLogs range limit

| Endpoint | 1000 | 5000 | 10000 | 50000 |
|---|---|---|---|---|
| 0xrpc.io | ok | ok | `invalid block params` | `invalid block params` |
| ethpandaops | ok | ok | ok | `exceeded max allowed range` |

**Morph's L1 sync fetches only 100 blocks at a time** (`DefaultFetchBlockRange = 100` in `node/sync/config.go`), far below the limit of both, so it is not affected.

## Beacon blob_sidecars

Both beacon endpoints return sidecars for recent slots. When 5 consecutive slots were fetched the first time, one of them failed on each endpoint; a second check of the 5 slots succeeded in full. The likely explanation is a slot without a block or without blobs, so it is occasional. Effect on Morph: when fetching a blob fails, it falls back to the next endpoint in order, see `node/derivation/beacon.go`.

## Conclusion

- Use **ethpandaops** as the main EL endpoint (low latency, higher getLogs limit) and 0xrpc.io as the fallback. **This is the opposite of the first plan ("0xrpc.io as the main one")**; `env/hoodi.env.example` and `env/secrets.env` were adjusted to match.
- morphnode gets two beacon endpoints (ethpandaops first, publicnode second); gas-oracle can take only one.
