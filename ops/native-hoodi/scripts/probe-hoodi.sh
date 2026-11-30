#!/usr/bin/env bash
# probe-hoodi.sh — a gentle probe of the rate limits and capabilities of the public Hoodi EL / beacon endpoints (read-only, sends no transactions).
#
# Usage: probe-hoodi.sh [concurrency, default 20] [rounds, default 3]
# Output: per endpoint the distribution of HTTP statuses and the mean latency, plus a few calls that Morph really uses.
# Note: only small-scale concurrency is used against public services; this is not a load test.

set -uo pipefail
CONC="${1:-20}"
ROUNDS="${2:-3}"

EL_ENDPOINTS=("https://0xrpc.io/hoodi" "https://rpc.hoodi.ethpandaops.io")
BEACON_ENDPOINTS=("https://beacon.hoodi.ethpandaops.io" "https://ethereum-hoodi-beacon-api.publicnode.com")

tmp="$(mktemp -d)"
trap 'rm -rf "${tmp}"' EXIT

one_el() { # one_el URL METHOD PARAMS -> "HTTP_CODE TIME"
  curl -s -o /dev/null -w '%{http_code} %{time_total}\n' -m 20 -X POST "$1" \
    -H 'content-type: application/json' \
    --data "{\"jsonrpc\":\"2.0\",\"id\":1,\"method\":\"$2\",\"params\":$3}"
}
export -f one_el

summarize() { # summarize FILE -> "codes: 200x20 429x0 ...; avg=..s max=..s"
  awk '{c[$1]++; t+=$2; if($2>m)m=$2; n++} END{
    s=""; for(k in c) s=s k "x" c[k] " "; printf "%s avg=%.2fs max=%.2fs n=%d\n", s, (n?t/n:0), m, n}' "$1"
}

echo "== concurrency ${CONC} x ${ROUNDS} rounds"
for u in "${EL_ENDPOINTS[@]}"; do
  : >"${tmp}/el.txt"
  for _ in $(seq 1 "${ROUNDS}"); do
    seq 1 "${CONC}" | xargs -P "${CONC}" -I{} bash -c "one_el '${u}' eth_blockNumber '[]'" >>"${tmp}/el.txt"
    sleep 1
  done
  printf 'EL      %-44s ' "${u}"; summarize "${tmp}/el.txt"
done

for u in "${BEACON_ENDPOINTS[@]}"; do
  : >"${tmp}/bn.txt"
  for _ in $(seq 1 "${ROUNDS}"); do
    seq 1 "${CONC}" | xargs -P "${CONC}" -I{} curl -s -o /dev/null -w '%{http_code} %{time_total}\n' -m 20 "${u}/eth/v1/beacon/headers/head" >>"${tmp}/bn.txt"
    sleep 1
  done
  printf 'BEACON  %-44s ' "${u}"; summarize "${tmp}/bn.txt"
done

echo
echo "== eth_getLogs: range limit (Morph's L1 sync uses it)"
for u in "${EL_ENDPOINTS[@]}"; do
  head_hex="$(curl -s -m 15 -X POST "${u}" -H 'content-type: application/json' --data '{"jsonrpc":"2.0","id":1,"method":"eth_blockNumber","params":[]}' | sed -E 's/.*"result":"(0x[0-9a-f]+)".*/\1/')"
  head=$((head_hex))
  for span in 1000 5000 10000 50000; do
    from=$(printf '0x%x' $((head - span)))
    out="$(curl -s -m 30 -X POST "${u}" -H 'content-type: application/json' \
      --data "{\"jsonrpc\":\"2.0\",\"id\":1,\"method\":\"eth_getLogs\",\"params\":[{\"fromBlock\":\"${from}\",\"toBlock\":\"latest\",\"address\":\"0x00000000219ab540356cBB839Cbe05303d7705Fa\"}]}")"
    if [[ "${out}" == *'"error"'* ]]; then msg="$(printf '%s' "${out}" | sed -E 's/.*"message":"([^"]{0,80}).*/\1/')"; else msg="ok"; fi
    printf '  %-40s span=%-6s %s\n' "${u}" "${span}" "${msg}"
  done
done

echo
echo "== beacon: blob_sidecars of 5 consecutive recent slots"
for u in "${BEACON_ENDPOINTS[@]}"; do
  head_slot="$(curl -s -m 15 "${u}/eth/v1/beacon/headers/head" | sed -E 's/.*"slot":"([0-9]+)".*/\1/')"
  ok=0; fail=0
  for i in 1 2 3 4 5; do
    code="$(curl -s -o /dev/null -w '%{http_code}' -m 20 "${u}/eth/v1/beacon/blob_sidecars/$((head_slot - 8 * i))")"
    [[ "${code}" == 200 ]] && ok=$((ok + 1)) || fail=$((fail + 1))
  done
  printf '  %-52s head_slot=%s ok=%d fail=%d\n' "${u}" "${head_slot}" "${ok}" "${fail}"
done
