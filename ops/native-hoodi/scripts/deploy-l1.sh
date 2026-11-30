#!/usr/bin/env bash
#
# deploy-l1.sh — deploy the Morph contracts on L1 (public Hoodi, or an anvil fork of it) and generate the L2 genesis.
#
# Counterpart of devnet_deploy() in upstream ops/devnet-morph/devnet/__init__.py, but:
#   - no docker compose, and it does not rewrite the git-tracked .env / l1.ts (the batchHeader goes through MORPH_BATCH_HEADER)
#   - no `hardhat fund` (it would send 100 ETH); the submitter's funds are set by SUBMITTER_FUND_ETH, default none
#   - every step is idempotent: on success it leaves a marker file in $RUN_DIR/state/, and a re-run skips finished steps
#   - private keys travel through the environment only, never on a command line or in the output
#
# Required environment:
#   RPC_URL   L1 execution RPC (Hoodi or an anvil fork); the chain id must be 560048
#   RUN_DIR   output directory of this run (deployment, genesis files, logs, state)
# Optional:
#   SECRETS            secrets file, default env/secrets.env
#   WAIT_FINALIZED     1 (default) = after deploying wait until L1 finalized has passed the current block; use 0 on a fork
#   FINALIZED_TIMEOUT_SEC  timeout of that wait, default 1800 (Hoodi needs about 13 minutes)
#   SUBMITTER_FUND_ETH how much ETH to send to the batch submitter (default 0 = none)
#   STOP_AFTER         stop after the given step, for example s21_batchheader (to verify in stages)
#   USE_CONSISTENCY_PROXY  auto (default: on when the RPC is https) / 1 / 0. When on, rpc-consistency-proxy.js is started locally
#                      and every read goes through it, which fixes the public RPC's "not readable right after it was mined" (notes/issues.md I-018, I-019)
#   PROXY_PORT         proxy port, default 18546
#   RPC_FALLBACK_URLS  fallback upstreams of the proxy (comma separated), used when the primary is rate-limited or unreachable.
#                      Default: 0xrpc.io and publicnode; an empty string disables the fallbacks
#
# Exit code: 0 success; 1 a step failed (the log path is printed).

set -euo pipefail

ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
MORPH="${MORPH:-$(cd "${ROOT}/../.." && pwd)}"
: "${RPC_URL:?set RPC_URL (Hoodi EL RPC or an anvil fork of it)}"
: "${RUN_DIR:?set RUN_DIR}"
SECRETS="${SECRETS:-${ROOT}/env/secrets.env}"
WAIT_FINALIZED="${WAIT_FINALIZED:-1}"
FINALIZED_TIMEOUT_SEC="${FINALIZED_TIMEOUT_SEC:-1800}"
SUBMITTER_FUND_ETH="${SUBMITTER_FUND_ETH:-0}"
CHALLENGER_FUND_ETH="${CHALLENGER_FUND_ETH:-0.2}"; export CHALLENGER_FUND_ETH   # register-challenger.sh (s34) reads the same value
STOP_AFTER="${STOP_AFTER:-}"
EXPECT_L1_CHAIN_ID=560048

# Artifact paths are used from other working directories (s20_genesis runs in ops/l2-genesis, hardhat in contracts/), so
# RUN_DIR has to be absolute before any of them is derived from it.
mkdir -p "${RUN_DIR}"
RUN_DIR="$(cd "${RUN_DIR}" && pwd)"
STATE="${RUN_DIR}/state"
LOGS="${RUN_DIR}/logs"
DEPLOY_DIR="${RUN_DIR}/deployment"
GENESIS_DIR="${RUN_DIR}/genesis"
DEPLOY_JSON="${DEPLOY_DIR}/hoodidev.json"
GEN_CONFIG="${RUN_DIR}/hoodidev-deploy-config.generated.json"
mkdir -p "${STATE}" "${LOGS}" "${DEPLOY_DIR}" "${GENESIS_DIR}"

# shellcheck disable=SC1090
source "${ROOT}/scripts/lib/env.sh"
[[ -f "${SECRETS}" ]] || { echo "missing ${SECRETS}" >&2; exit 1; }
set -a
# shellcheck disable=SC1090
source "${SECRETS}"
set +a
# Public RPCs sit behind several nodes; a read right after a mined write can hit a node that has not seen the block.
# contracts/src/deploy-utils.ts retries its assertion reads when these are set (default there: off).
export MORPH_CONTRACTS="${MORPH}/contracts"   # send-tx.js loads ethers from here
export MORPH_READ_RETRIES="${MORPH_READ_RETRIES:-15}"
export MORPH_READ_RETRY_DELAY_MS="${MORPH_READ_RETRY_DELAY_MS:-2000}"

# scheme and host only: an RPC URL may carry an API key or credentials, and these logs end up in terminals and CI output
redact_url() { printf '%s' "$1" | sed -E 's#^([a-zA-Z][a-zA-Z0-9+.-]*://)([^/@]*@)?([^/?\#]*).*#\1\3#'; }

# ---- read-after-write consistency proxy for public RPCs ----
USE_CONSISTENCY_PROXY="${USE_CONSISTENCY_PROXY:-auto}"
PROXY_PORT="${PROXY_PORT:-18546}"
UPSTREAM_RPC_URL="${RPC_URL}"
if [[ "${USE_CONSISTENCY_PROXY}" == "1" || ( "${USE_CONSISTENCY_PROXY}" == "auto" && "${RPC_URL}" == https://* ) ]]; then
  if (exec 3<>"/dev/tcp/127.0.0.1/${PROXY_PORT}") 2>/dev/null; then
    echo "port ${PROXY_PORT} is already in use; set PROXY_PORT or stop what is listening" >&2; exit 1
  fi
  # fallbacks are used when the primary is rate-limited or unreachable (public RPCs do rate-limit; see notes/issues.md I-020)
  RPC_FALLBACK_URLS="${RPC_FALLBACK_URLS-https://0xrpc.io/hoodi,https://ethereum-hoodi-rpc.publicnode.com}"
  # the upstream list can contain provider URLs with an API key: it goes through the environment, not the argument list
  PROXY_UPSTREAMS="${UPSTREAM_RPC_URL}${RPC_FALLBACK_URLS:+,${RPC_FALLBACK_URLS}}" node "${ROOT}/scripts/rpc-consistency-proxy.js" "${PROXY_PORT}" >"${LOGS}/rpc-proxy.log" 2>&1 &
  PROXY_PID=$!
  trap 'kill "${PROXY_PID}" 2>/dev/null || true' EXIT
  for _ in $(seq 1 50); do (exec 3<>"/dev/tcp/127.0.0.1/${PROXY_PORT}") 2>/dev/null && break; sleep 0.1; done
  RPC_URL="http://127.0.0.1:${PROXY_PORT}"
  echo "$(date +%H:%M:%S) consistency proxy $(redact_url "${UPSTREAM_RPC_URL}") -> ${RPC_URL} (pid ${PROXY_PID})"
fi

export HOODIDEV_RPC_URL="${RPC_URL}"
export ETH_RPC_URL="${RPC_URL}"
for v in DEPLOYER_PRIVATE_KEY SEQUENCER_PRIVATE_KEY BATCH_SUBMITTER_PRIVATE_KEY; do
  [[ "${!v:-}" =~ ^0x[0-9a-fA-F]{64}$ ]] || { echo "${v} is not set to a 32-byte hex key in ${SECRETS}" >&2; exit 1; }
done
# the challenger key is optional (older secrets files do not have one); if set it must be well-formed
[[ -z "${CHALLENGER_PRIVATE_KEY:-}" || "${CHALLENGER_PRIVATE_KEY}" =~ ^0x[0-9a-fA-F]{64}$ ]] || { echo "CHALLENGER_PRIVATE_KEY in ${SECRETS} is not a 32-byte hex key" >&2; exit 1; }

# addr_of ENVVAR: derive an address from the key held in that variable without putting the key on a command line
# (ethers from the contracts' node_modules reads the key from the environment; `cast wallet address` only takes it as an argument)
addr_of() { ( cd "${MORPH}/contracts" && KEY="${!1}" node -e 'console.log(new (require("ethers").Wallet)(process.env.KEY).address)' ); }
DEPLOYER="$(addr_of DEPLOYER_PRIVATE_KEY)"
SEQUENCER="$(addr_of SEQUENCER_PRIVATE_KEY)"
SUBMITTER="$(addr_of BATCH_SUBMITTER_PRIVATE_KEY)"
# The well-known Anvil / Hardhat account #0 has a public key: it must never own a public-chain deployment
# (hardhat.config.ts refuses it as well).
[[ "${DEPLOYER,,}" != "0xf39fd6e51aad88f6f4ce6ab8827279cfffb92266" ]] || { echo "DEPLOYER_PRIVATE_KEY is the public Anvil key: use a key only you hold" >&2; exit 1; }
# The challenger is its own account when a key is configured; otherwise the deployer doubles as challenger (older secrets files).
if [[ -n "${CHALLENGER_PRIVATE_KEY:-}" ]]; then CHALLENGER="$(addr_of CHALLENGER_PRIVATE_KEY)"; else CHALLENGER="${DEPLOYER}"; fi
# contracts/src/deploy-config/hoodidev.ts reads these; the L2 genesis config gets the deployer address in s00_preflight.
# Nothing about the owner / admin / fee-recipient accounts is fixed in the repo: they follow the key that runs this script.
export MORPH_DEPLOYER_ADDRESS="${DEPLOYER}" MORPH_CHALLENGER_ADDRESS="${CHALLENGER}" MORPH_BATCH_SUBMITTER_ADDRESS="${SUBMITTER}"

say() { printf '%s %s\n' "$(date +%H:%M:%S)" "$*"; }

# step NAME FUNCTION: run once; skip if its marker exists; log to $LOGS/NAME.log.
# The function runs in a subshell with `set -e` ON. (Calling it from an `if` would silently disable errexit and let a failed
# command in the middle of a step go unnoticed -- exactly how a failed `cast send` once showed up as "ok".)
step() {
  local name="$1" fn="$2" rc
  if [[ -f "${STATE}/${name}.done" ]]; then say "[skip] ${name} (already done)"; else
    say "[run ] ${name}"
    set +e
    ( set -e; "${fn}" ) >"${LOGS}/${name}.log" 2>&1
    rc=$?
    set -e
    if [[ "${rc}" -ne 0 ]]; then
      say "[FAIL] ${name} (exit ${rc}) -- last lines of ${LOGS}/${name}.log:"
      tail -n 15 "${LOGS}/${name}.log" | sed 's/^/        /' >&2
      exit 1
    fi
    touch "${STATE}/${name}.done"
    say "[ ok ] ${name}"
  fi
  if [[ "${STOP_AFTER}" == "${name}" ]]; then say "STOP_AFTER=${name}: stopping here"; exit 0; fi
}

hardhat() { ( cd "${MORPH}/contracts" && yarn -s hardhat "$@" ); }
wei_to_eth() { cast from-wei "$1" 2>/dev/null || echo "$1"; }

# ---------------------------------------------------------------- steps
s00_preflight() {
  local id bal start_dec
  id="$(cast chain-id --rpc-url "${RPC_URL}")"
  [[ "${id}" == "${EXPECT_L1_CHAIN_ID}" ]] || { echo "L1 chain id is ${id}, expected ${EXPECT_L1_CHAIN_ID}"; return 1; }
  bal="$(cast balance "${DEPLOYER}" --rpc-url "${RPC_URL}")"
  [[ "${bal}" =~ ^[0-9]+$ ]] || { echo "could not read the balance of the deployer ${DEPLOYER}"; return 1; }
  [[ "${bal}" != "0" ]] || { echo "deployer ${DEPLOYER} has no balance on this L1"; return 1; }
  # deploy gas (~0.07 ETH, 0.1 for margin) + what this run still has to transfer to the submitter and to the challenger.
  # The challenger is only topped up to CHALLENGER_FUND_ETH, so an account that already holds it adds nothing.
  local need_wei sub_wei cha_wei=0 cbal
  sub_wei="$(cast to-wei "${SUBMITTER_FUND_ETH}" ether)"
  if [[ -n "${CHALLENGER_PRIVATE_KEY:-}" ]]; then
    cbal="$(cast balance "${CHALLENGER}" --rpc-url "${RPC_URL}")"
    [[ "${cbal}" =~ ^[0-9]+$ ]] || { echo "could not read the balance of the challenger ${CHALLENGER}"; return 1; }
    cha_wei="$(node -e 'const w=BigInt(process.argv[1]), b=BigInt(process.argv[2]); console.log((w > b ? w - b : 0n).toString())' "$(cast to-wei "${CHALLENGER_FUND_ETH}" ether)" "${cbal}")"
  fi
  need_wei="$(node -e 'console.log((BigInt(process.argv[1]) + BigInt(process.argv[2]) + BigInt(process.argv[3])).toString())' "$(cast to-wei 0.1 ether)" "${sub_wei}" "${cha_wei}")"
  node -e 'process.exit(BigInt(process.argv[1]) >= BigInt(process.argv[2]) ? 0 : 1)' "${bal}" "${need_wei}" ||
    { echo "deployer ${DEPLOYER} has $(wei_to_eth "${bal}") ETH, this run needs about $(wei_to_eth "${need_wei}") ETH"; return 1; }
  echo "owner / admin / fee recipient of this deployment: ${DEPLOYER} (the deployer)"
  echo "challenger: ${CHALLENGER}$([[ "${CHALLENGER}" == "${DEPLOYER}" ]] && echo " (same as the deployer: no CHALLENGER_PRIVATE_KEY in ${SECRETS})")"
  # the public addresses of this deployment's roles are saved with the run (export-deployment.sh reads them from here, so an
  # export is not mixed up with keys that were rotated afterwards)
  {
    printf 'deployer\t%s\nsequencer\t%s\nbatch submitter\t%s\n' "${DEPLOYER}" "${SEQUENCER}" "${SUBMITTER}"
    [[ -z "${L2_GAS_ORACLE_PRIVATE_KEY:-}" ]] || printf 'gas oracle\t%s\n' "$(addr_of L2_GAS_ORACLE_PRIVATE_KEY)"
    [[ -z "${CHALLENGER_PRIVATE_KEY:-}" ]] || printf 'challenger\t%s\n' "${CHALLENGER}"
  } >"${STATE}/accounts.tsv"
  echo "${bal}" >"${STATE}/deployer-balance-before.wei"
  cast balance "${SUBMITTER}" --rpc-url "${RPC_URL}" >"${STATE}/submitter-balance-before.wei"
  cast nonce "${DEPLOYER}" --rpc-url "${RPC_URL}" >"${STATE}/deployer-nonce-before"
  start_dec="$(cast block-number --rpc-url "${RPC_URL}")"
  echo "${start_dec}" >"${STATE}/start-block.dec"
  printf '0x%x\n' "${start_dec}" >"${STATE}/start-block.hex"
  # generated copy of the genesis deploy config: the tracked file keeps placeholders for the L1 starting block and for the
  # deployer address (owners, admin, fee recipients); this fills both in and refuses to continue if any placeholder is left
  node -e '
    const fs = require("fs");
    const [src, dst, tag, deployer] = process.argv.slice(1);
    const c = JSON.parse(fs.readFileSync(src, "utf8").split("REPLACE_WITH_DEPLOYER_ADDRESS").join(deployer));
    c.l1StartingBlockTag = tag;
    const left = JSON.stringify(c).match(/REPLACE_WITH_[A-Z_]+/g);
    if (left) { console.error("unreplaced placeholders in the genesis config: " + [...new Set(left)].join(", ")); process.exit(1); }
    fs.writeFileSync(dst, JSON.stringify(c, null, 2) + "\n");
  ' "${MORPH}/ops/l2-genesis/deploy-config/hoodidev-deploy-config.json" "${GEN_CONFIG}" "$(cat "${STATE}/start-block.hex")" "${DEPLOYER}"
  echo "chain ${id}; deployer ${DEPLOYER} balance $(wei_to_eth "${bal}") ETH; L1 start block ${start_dec}"
}

s10_deploy() {
  # hardhat's --storagepath appends to an existing file; start from nothing by moving any leftover of a failed run aside
  if [[ -e "${DEPLOY_JSON}" ]]; then mv "${DEPLOY_JSON}" "${DEPLOY_JSON}.prev-$(date +%s)"; fi
  hardhat deploy --network hoodidev --storagepath "${DEPLOY_JSON}" --concurrent false
}

s11_verify_deploy() {
  local n=0 bad=0 name addr code entries
  # read the list first: a failure of this command stops the step (a process substitution would hide it)
  entries="$(node -e 'for (const d of JSON.parse(require("fs").readFileSync(process.argv[1], "utf8"))) console.log(d.name + "\t" + d.address)' "${DEPLOY_JSON}")"
  while IFS=$'\t' read -r name addr; do
    [[ -n "${name}" ]] || continue
    n=$((n + 1))
    # a failed read prints nothing on stdout, which must not look like "has code"
    if ! code="$(cast code "${addr}" --rpc-url "${RPC_URL}" 2>&1)"; then echo "CODE READ FAILED: ${name} ${addr}: ${code:0:120}"; bad=$((bad + 1)); continue; fi
    if [[ -z "${code}" || "${code}" == "0x" ]]; then echo "NO CODE: ${name} ${addr}"; bad=$((bad + 1)); fi
  done <<<"${entries}"
  echo "${n} deployed entries, ${bad} without code"
  [[ "${n}" -gt 0 && "${bad}" -eq 0 ]]
}

s20_genesis() {
  ( cd "${MORPH}/ops/l2-genesis" && env CGO_ENABLED=1 CGO_LDFLAGS="-ldl" go run cmd/main.go genesis l2 \
      --l1-rpc "${RPC_URL}" \
      --deploy-config "${GEN_CONFIG}" \
      --deployment-dir "${DEPLOY_JSON}" \
      --outfile.l2 "${GENESIS_DIR}/genesis-l2.json" \
      --outfile.genbatchheader "${GENESIS_DIR}/genesis-batch-header.json" \
      --outfile.rollup "${GENESIS_DIR}/rollup.json" )
  [[ -s "${GENESIS_DIR}/genesis-l2.json" && -s "${GENESIS_DIR}/rollup.json" ]]
}

s21_batchheader() {
  node -e '
    const r = JSON.parse(require("fs").readFileSync(process.argv[1], "utf8"));
    if (!r.genesis_batch_header) { console.error("no genesis_batch_header in rollup.json"); process.exit(1); }
    require("fs").writeFileSync(process.argv[2], r.genesis_batch_header);
    console.log("genesis_batch_header length", r.genesis_batch_header.length, "l2_genesis_state_root", r.l2_genesis_state_root);
  ' "${GENESIS_DIR}/rollup.json" "${STATE}/batch-header.hex"
}

s30_initialize() {
  [[ -s "${STATE}/batch-header.hex" ]] || { echo "batch header missing: run s21_batchheader first"; return 1; }
  MORPH_BATCH_HEADER="$(cat "${STATE}/batch-header.hex")" \
    hardhat initialize --network hoodidev --storagepath "${DEPLOY_JSON}" --concurrent false
}

s31_register() {
  # register: owner adds the submitter and STAKES submitterMinimumStake on its behalf (paid by the deployer).
  # NOT `hardhat fund`, which would send 100 ETH to the submitter.
  batchSubmitterPks="[\"${BATCH_SUBMITTER_PRIVATE_KEY}\"]" \
    hardhat register --network hoodidev --storagepath "${DEPLOY_JSON}"
  # the task exits 0 even when it prints a failure: read the result back
  local sub_proxy active
  sub_proxy="$(node -e 'const d=JSON.parse(require("fs").readFileSync(process.argv[1],"utf8")).find(x=>x.name==="Proxy__Submitter"); if(!d){process.exit(1)} console.log(d.address)' "${DEPLOY_JSON}")"
  for _ in $(seq 1 15); do
    active="$(cast call "${sub_proxy}" 'isActive(address)(bool)' "${SUBMITTER}" --rpc-url "${RPC_URL}" 2>/dev/null || true)"
    [[ "${active}" == "true" ]] && break; sleep 2
  done
  [[ "${active}" == "true" ]] || { echo "Submitter.isActive(${SUBMITTER}) = ${active:-?} after register: it is not registered and staked"; return 1; }
  echo "submitter ${SUBMITTER} is active on ${sub_proxy}"
}

s32_first_sequencer() {
  local seq_proxy owner cur data
  seq_proxy="$(node -e 'const d=JSON.parse(require("fs").readFileSync(process.argv[1],"utf8")).find(x=>x.name==="Proxy__L1Sequencer"); if(!d){process.exit(1)} console.log(d.address)' "${DEPLOY_JSON}")"
  owner="$(cast call "${seq_proxy}" 'owner()(address)' --rpc-url "${RPC_URL}")"
  [[ "${owner,,}" == "${DEPLOYER,,}" ]] || { echo "L1Sequencer owner ${owner} != deployer ${DEPLOYER}"; return 1; }
  cur="$(cast call "${seq_proxy}" 'getSequencer()(address)' --rpc-url "${RPC_URL}" 2>/dev/null || true)"
  if [[ "${cur,,}" == "${SEQUENCER,,}" ]]; then echo "first sequencer already ${SEQUENCER}"; return 0; fi
  data="$(cast calldata 'setFirstSequencer(address)' "${SEQUENCER}")"
  KEY="${DEPLOYER_PRIVATE_KEY}" node "${ROOT}/scripts/send-tx.js" "${RPC_URL}" "${seq_proxy}" --data "${data}"
  # do not trust the exit code alone: read the result back
  cur="$(cast call "${seq_proxy}" 'getSequencer()(address)' --rpc-url "${RPC_URL}")"
  [[ "${cur,,}" == "${SEQUENCER,,}" ]] || { echo "getSequencer() = ${cur}, expected ${SEQUENCER}"; return 1; }
  echo "L1Sequencer ${seq_proxy}: first sequencer is ${SEQUENCER}"
}

s33_fund_submitter() {
  if [[ "${SUBMITTER_FUND_ETH}" == "0" ]]; then echo "SUBMITTER_FUND_ETH=0: not funding the submitter (do it by hand)"; return 0; fi
  local before after want now i
  want="$(cast to-wei "${SUBMITTER_FUND_ETH}" ether)"
  # The balance before the first attempt is saved. If an earlier attempt sent the payment but the step failed afterwards (for
  # instance on a balance read), a retry sees the target already reached and does not pay a second time.
  if [[ ! -s "${STATE}/submitter-fund-baseline.wei" ]]; then
    before="$(cast balance "${SUBMITTER}" --rpc-url "${RPC_URL}")"
    [[ "${before}" =~ ^[0-9]+$ ]] || { echo "could not read the submitter balance"; return 1; }
    echo "${before}" >"${STATE}/submitter-fund-baseline.wei"
  fi
  before="$(cat "${STATE}/submitter-fund-baseline.wei")"
  now="$(cast balance "${SUBMITTER}" --rpc-url "${RPC_URL}")"
  [[ "${now}" =~ ^[0-9]+$ ]] || { echo "could not read the submitter balance"; return 1; }
  reached() { node -e 'process.exit(BigInt(process.argv[2]) - BigInt(process.argv[1]) >= BigInt(process.argv[3]) ? 0 : 1)' "${before}" "$1" "${want}"; }
  if reached "${now}"; then
    echo "the submitter already holds baseline + ${SUBMITTER_FUND_ETH} ETH (an earlier attempt paid): not sending again"
  else
    KEY="${DEPLOYER_PRIVATE_KEY}" node "${ROOT}/scripts/send-tx.js" "${RPC_URL}" "${SUBMITTER}" --value-ether "${SUBMITTER_FUND_ETH}"
  fi
  # a public RPC may need a moment to show the new balance
  for i in $(seq 1 15); do
    after="$(cast balance "${SUBMITTER}" --rpc-url "${RPC_URL}" 2>/dev/null || true)"
    [[ "${after}" =~ ^[0-9]+$ ]] && reached "${after}" && break
    sleep 2
  done
  [[ "${after}" =~ ^[0-9]+$ ]] && reached "${after}" || { echo "submitter balance ${before} -> ${after:-?}, expected at least +${want}"; return 1; }
  echo "submitter funded: $(wei_to_eth "${before}") -> $(wei_to_eth "${after}") ETH"
}

s34_register_challenger() {
  if [[ -z "${CHALLENGER_PRIVATE_KEY:-}" ]]; then echo "no CHALLENGER_PRIVATE_KEY in ${SECRETS}: not registering a challenger"; return 0; fi
  # same RPC as this script (the consistency proxy when it is on); the deployment file is the one this run wrote
  RPC_URL="${RPC_URL}" L1_RUN="${RUN_DIR}" SECRETS="${SECRETS}" MORPH="${MORPH}" "${ROOT}/scripts/register-challenger.sh"
}

s40_wait_finalized() {
  if [[ "${WAIT_FINALIZED}" != "1" ]]; then echo "WAIT_FINALIZED=${WAIT_FINALIZED}: skipped"; return 0; fi
  local target end fin
  target="$(cast block-number --rpc-url "${RPC_URL}")"
  end=$(( $(date +%s) + FINALIZED_TIMEOUT_SEC ))
  while true; do
    fin="$(cast block finalized --field number --rpc-url "${RPC_URL}" 2>/dev/null || echo 0)"
    echo "finalized=${fin} target=${target}"
    [[ "${fin}" -ge "${target}" ]] && return 0
    [[ "$(date +%s)" -lt "${end}" ]] || { echo "timeout after ${FINALIZED_TIMEOUT_SEC}s"; return 1; }
    sleep 20
  done
}

s90_summary() {
  local b0 b1 s0 s1 n0 n1 spent
  b0="$(cat "${STATE}/deployer-balance-before.wei")"; b1="$(cast balance "${DEPLOYER}" --rpc-url "${RPC_URL}")"
  s0="$(cat "${STATE}/submitter-balance-before.wei")"; s1="$(cast balance "${SUBMITTER}" --rpc-url "${RPC_URL}")"
  n0="$(cat "${STATE}/deployer-nonce-before")"; n1="$(cast nonce "${DEPLOYER}" --rpc-url "${RPC_URL}")"
  spent="$(node -e 'console.log((BigInt(process.argv[1]) - BigInt(process.argv[2])).toString())' "${b0}" "${b1}")"
  {
    echo "deployer  ${DEPLOYER}"
    echo "  balance before: $(wei_to_eth "${b0}") ETH"
    echo "  balance after : $(wei_to_eth "${b1}") ETH"
    echo "  spent         : $(wei_to_eth "${spent}") ETH  (${spent} wei)"
    echo "  transactions  : $((n1 - n0))"
    echo "submitter ${SUBMITTER}"
    echo "  balance before: $(wei_to_eth "${s0}") ETH   after: $(wei_to_eth "${s1}") ETH"
    if [[ -n "${CHALLENGER_PRIVATE_KEY:-}" ]]; then
      CHA="$(addr_of CHALLENGER_PRIVATE_KEY)"
      echo "challenger ${CHA}  (Rollup.isChallenger; balance $(wei_to_eth "$(cast balance "${CHA}" --rpc-url "${RPC_URL}")") ETH)"
    fi
    echo "L1 start block  : $(cat "${STATE}/start-block.dec") ($(cat "${STATE}/start-block.hex"))"
  } | tee "${STATE}/summary.txt"
}

say "RPC $(redact_url "${RPC_URL}")   RUN_DIR ${RUN_DIR}"
step s00_preflight s00_preflight
step s10_deploy s10_deploy
step s11_verify_deploy s11_verify_deploy
step s20_genesis s20_genesis
step s21_batchheader s21_batchheader
step s30_initialize s30_initialize
step s31_register s31_register
step s32_first_sequencer s32_first_sequencer
step s33_fund_submitter s33_fund_submitter
step s34_register_challenger s34_register_challenger
step s40_wait_finalized s40_wait_finalized
s90_summary
if [[ -n "${PROXY_PID:-}" ]]; then say "proxy stats: $(curl -s "http://127.0.0.1:${PROXY_PORT}/stats")"; fi
