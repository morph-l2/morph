#!/usr/bin/env bash
#
# multi-region-test.sh — end-to-end verification of the multi-node cross-region latency cluster (D-01 .. D-06).
#
# Requires a running 4-region P2P Tendermint + Geth stack (node-0 in us-east-1, node-2 in ap-northeast-1,
# node-3 in eu-central-1, node-4 in ap-southeast-1; node-1 in us-west-2 is the L1-blob derivation verifier and
# advances only when batches are committed to L1) connected through p2p-latency-proxy.js (127.0.0.1:18547).
#
# Tests:
#   D-01  Baseline 4-region WAN latency matrix: block production, 4-region hash agreement, and verified proxy delay
#   D-02  High latency & jitter spike (350ms ± 80ms on trans-oceanic links via POST /matrix): verified spike delay & convergence
#   D-03  Single-region isolation (POST /isolate ap-southeast-1) and recovery (POST /heal): 3 regions advance, isolated catches up
#   D-04  Cross-ocean P2P propagation split ({us-east-1, eu-central-1} vs {ap-northeast-1, ap-southeast-1}) and catch-up on heal
#   D-05  Cross-region transaction propagation: submit L2 tx in Singapore (:8945), mine on US-East (:8545), sync state across 4 regions
#   D-06  Sequencer (node-0) crash & restart recovery across simulated WAN latency (I-028 peer catch-up gate)
#
set -euo pipefail

ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
L2_RUN="$(realpath -m -- "${L2_RUN:-${ROOT}/run/l2}")"
CTL="${ROOT}/scripts/morph-native.sh"
PROXY_URL="http://127.0.0.1:${LATENCY_PROXY_PORT:-18547}"
PORTS=(8545 8745 8845 8945) # P2P-connected regions: el-0 (us-east-1), el-2 (ap-northeast-1), el-3 (eu-central-1), el-4 (ap-southeast-1)

say() { printf '[%s] %s\n' "$(date +%H:%M:%S)" "$*"; }
die() { echo "FAIL: $*" >&2; exit 1; }

for cmd in cast curl jq; do
  command -v "${cmd}" >/dev/null 2>&1 || die "missing required tool: ${cmd}"
done

height() { cast block-number --rpc-url "http://127.0.0.1:$1" 2>/dev/null || echo 0; }
bhash() { cast block "$2" --field hash --rpc-url "http://127.0.0.1:$1"; }
post_json() { curl -sf -X POST -H "Content-Type: application/json" "$1" -d "$2"; }

# Ensure proxy is restored on exit even if interrupted
trap 'post_json "${PROXY_URL}/heal" "{}" >/dev/null 2>&1 || true' EXIT

post_json "${PROXY_URL}/heal" "{}" >/dev/null || die "p2p-latency-proxy not reachable at ${PROXY_URL}"

wait_advance() { # wait_advance PORT TARGET_HEIGHT [SECONDS=45]
  local port="$1" target="$2" end=$(( $(date +%s) + ${3:-45} ))
  while [[ "$(height "${port}")" -lt "${target}" ]]; do
    [[ "$(date +%s)" -lt "${end}" ]] || die "port ${port} did not reach height ${target} (currently $(height "${port}"))"
    sleep 1
  done
}

assert_all_converged_at() { # assert_all_converged_at TARGET_HEIGHT
  local target="$1" p h0
  for p in "${PORTS[@]}"; do
    wait_advance "${p}" "${target}" 45
  done
  h0="$(bhash 8545 "${target}")"
  for p in 8745 8845 8945; do
    local hp; hp="$(bhash "${p}" "${target}")"
    [[ "${hp}" == "${h0}" ]] || die "block ${target} hash mismatch on port ${p}: ${hp} != ${h0}"
  done
  say "PASS convergence at block ${target}: all 4 P2P regions share hash ${h0}"
}

# Total delayed chunks and cumulative delay (ms) across trans-oceanic links (us-east-1 <-> ap-southeast-1 & eu-central-1 <-> ap-northeast-1)
trans_oceanic_totals() {
  curl -sf "${PROXY_URL}/stats" | jq -r '
    [ .activeLinks | to_entries[]
      | select((.value.srcRegion == "us-east-1" and .value.dstRegion == "ap-southeast-1")
            or (.value.srcRegion == "ap-southeast-1" and .value.dstRegion == "us-east-1")
            or (.value.srcRegion == "eu-central-1" and .value.dstRegion == "ap-northeast-1")
            or (.value.srcRegion == "ap-northeast-1" and .value.dstRegion == "eu-central-1"))
      | { c: (.value.tx.chunks + .value.rx.chunks), d: (.value.tx.totalDelayMs + .value.rx.totalDelayMs) }
    ] | "\((map(.c) | add) // 0) \((map(.d) | add) // 0)"'
}

# ---------------------------------------------------------------- D-01: Baseline 4-region WAN latency matrix
say "=== D-01: Baseline 4-region WAN latency matrix ==="
start_h="$(height 8545)"
target_h=$(( start_h + 2 ))
say "waiting for cluster to advance from ${start_h} to ${target_h} across all 4 P2P regions..."
assert_all_converged_at "${target_h}"

stats_json="$(curl -sf "${PROXY_URL}/stats")"
active_sockets="$(jq -r '.activeSockets' <<<"${stats_json}")"
max_avg_delay="$(jq -r '[.activeLinks[].avgTxDelayMs, .activeLinks[].avgRxDelayMs] | max // 0' <<<"${stats_json}")"
[[ "${active_sockets}" -ge 4 ]] || die "expected >= 4 active P2P sockets through proxy, got ${active_sockets}"
[[ "${max_avg_delay}" -ge 25 ]] || die "expected non-zero WAN delay (>= 25ms) in proxy stats, got max avg delay ${max_avg_delay}ms (is --mode proxy active?)"
say "PASS D-01: ${active_sockets} active P2P sockets through proxy, max link avg one-way delay=${max_avg_delay}ms"

# ---------------------------------------------------------------- D-02: High latency & jitter spike
say "=== D-02: High latency & jitter spike (350ms ± 80ms via POST /matrix) ==="
read -r c_before d_before <<<"$(trans_oceanic_totals)"
post_json "${PROXY_URL}/matrix" '{
  "us-east-1:ap-southeast-1": {"delay": 350, "jitter": 80},
  "eu-central-1:ap-northeast-1": {"delay": 350, "jitter": 80}
}' >/dev/null
cur_h="$(height 8545)"
target_h=$(( cur_h + 2 ))
assert_all_converged_at "${target_h}"
read -r c_after d_after <<<"$(trans_oceanic_totals)"
delta_chunks=$(( c_after - c_before ))
delta_delay=$(( d_after - d_before ))
[[ "${delta_chunks}" -gt 0 ]] || die "expected P2P chunks on trans-oceanic links during D-02, got 0"
spike_avg=$(( delta_delay / delta_chunks ))
[[ "${spike_avg}" -ge 200 ]] || die "expected spiked one-way average delay >= 200ms during D-02, got ${spike_avg}ms"
post_json "${PROXY_URL}/heal" "{}" >/dev/null
say "PASS D-02: cluster converged under 700ms RTT + 160ms jitter spike (measured one-way avg=${spike_avg}ms across ${delta_chunks} chunks)"

# ---------------------------------------------------------------- D-03: Single-region isolation & recovery
say "=== D-03: Isolate ap-southeast-1 (node-4 :8945), advance remaining 3 regions, then heal ==="
post_json "${PROXY_URL}/isolate" '{"region": "ap-southeast-1"}' >/dev/null
iso_h="$(height 8945)"
target_h=$(( $(height 8545) + 2 ))
for p in 8545 8745 8845; do
  wait_advance "${p}" "${target_h}" 45
done
after_iso_h="$(height 8945)"
say "while isolated: us-east/ap-ne/eu-central reached ${target_h}; isolated ap-southeast-1 height=${after_iso_h} (was ${iso_h})"
[[ "${after_iso_h}" -lt "${target_h}" ]] || die "isolated node-4 (:8945) should not have reached ${target_h} while isolated"

say "healing ap-southeast-1 via POST /heal..."
post_json "${PROXY_URL}/heal" "{}" >/dev/null
assert_all_converged_at "${target_h}"
say "PASS D-03: isolated region froze during outage and caught up cleanly after heal"

# ---------------------------------------------------------------- D-04: Cross-ocean P2P propagation split & heal
say "=== D-04: Cross-ocean P2P propagation split ({us-east-1, eu-central-1} vs {ap-northeast-1, ap-southeast-1}) and catch-up on heal ==="
post_json "${PROXY_URL}/partition" '{
  "groups": [["us-east-1", "eu-central-1"], ["ap-northeast-1", "ap-southeast-1"]]
}' >/dev/null
ap_h="$(height 8745)"
target_h=$(( $(height 8545) + 2 ))
wait_advance 8545 "${target_h}" 45
wait_advance 8845 "${target_h}" 45
after_ap_h="$(height 8745)"
say "during split: us-east(:8545) & eu-central(:8845) reached ${target_h}; ap-ne(:8745) height=${after_ap_h} (was ${ap_h})"
[[ "${after_ap_h}" -lt "${target_h}" ]] || die "split ap-northeast-1 (:8745) should not have reached ${target_h} while severed from US/EU"

say "healing cross-ocean split via POST /heal..."
post_json "${PROXY_URL}/heal" "{}" >/dev/null
assert_all_converged_at "${target_h}"
say "PASS D-04: cross-ocean P2P split healed and all 4 regions caught up"

# ---------------------------------------------------------------- D-05: Cross-region transaction propagation (Singapore -> US-East -> 4 regions)
say "=== D-05: Submit L2 transaction to Singapore RPC (:8945) and verify execution across all 4 regions ==="
dev_pk="$(cast wallet private-key "test test test test test test test test test test test junk")"
recipient="0x000000000000000000000000000000000000beef"
before_bal="$(cast balance "${recipient}" --rpc-url http://127.0.0.1:8545)"
tx_hash="$(cast send "${recipient}" --value 1000000000000000wei --private-key "${dev_pk}" --rpc-url http://127.0.0.1:8945 --async)"
say "submitted tx ${tx_hash} via Singapore (:8945); waiting for block inclusion..."
end=$(( $(date +%s) + 30 ))
until cast receipt "${tx_hash}" --rpc-url http://127.0.0.1:8545 >/dev/null 2>&1; do
  [[ "$(date +%s)" -lt "${end}" ]] || die "tx ${tx_hash} was not included on el-0 (:8545) within 30s"
  sleep 1
done
tx_block="$(cast receipt "${tx_hash}" blockNumber --rpc-url http://127.0.0.1:8545)"
assert_all_converged_at "${tx_block}"
expected_bal=$(( before_bal + 1000000000000000 ))
for p in "${PORTS[@]}"; do
  got_bal="$(cast balance "${recipient}" --rpc-url "http://127.0.0.1:${p}")"
  [[ "${got_bal}" == "${expected_bal}" ]] || die "balance mismatch on port ${p}: ${got_bal} != ${expected_bal}"
done
say "PASS D-05: tx submitted in ap-southeast-1 (:8945) propagated over WAN P2P, mined in block ${tx_block}, and state-synced across all 4 regions"

# ---------------------------------------------------------------- D-06: Sequencer (node-0) crash & restart recovery under WAN latency (I-028)
say "=== D-06: Sequencer (node-0) restart recovery under cross-region WAN latency ==="
[[ -f "${L2_RUN}/pids/node-0.pid" ]] || die "D-06 requires ${L2_RUN}/pids/node-0.pid (set L2_RUN if using a non-default run directory)"
pre_restart_h="$(height 8545)"
L2_RUN="${L2_RUN}" "${CTL}" kill node-0
sleep 2
L2_RUN="${L2_RUN}" "${CTL}" start node-0
target_h=$(( pre_restart_h + 2 ))
assert_all_converged_at "${target_h}"
say "PASS D-06: restarted node-0 caught up with cross-region peers and resumed block production (${pre_restart_h} -> ${target_h})"

say "ALL MULTI-REGION LATENCY & PARTITION TESTS PASSED (D-01 .. D-06)"
