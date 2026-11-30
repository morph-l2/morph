#!/usr/bin/env bash
#
# dryrun-fork.sh — P2-5: rehearse the whole deploy-l1.sh on an anvil fork of Hoodi and measure the real gas / ETH need.
#
# anvil forks a local chain (chain id 560048) from public Hoodi and sets the deployer / submitter balances out of thin air;
# the deployment happens inside the local fork only: **no transaction is sent to public Hoodi and no testnet coin is spent**.
#
# Usage: dryrun-fork.sh [RUN_DIR]     (default run/dryrun-<timestamp>)
# Environment: FORK_URL defaults to https://rpc.hoodi.ethpandaops.io; PORT defaults to 18545
#
# On exit it stops the anvil that this invocation started (and only that one).
# The run directory must not hold an earlier run: its step markers belong to another fork and would make deploy-l1.sh skip steps.
# SECRETS selects the secrets file for both seeding the fork balances and the deployment (default env/secrets.env).

set -euo pipefail
ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
FORK_URL="${FORK_URL:-https://rpc.hoodi.ethpandaops.io}"
PORT="${PORT:-18545}"
RUN_DIR="${1:-${ROOT}/run/dryrun-$(date +%Y%m%d-%H%M%S)}"
if compgen -G "${RUN_DIR}/state/*.done" >/dev/null; then
  echo "error: ${RUN_DIR} already holds a run (step markers in state/): a fresh fork needs a fresh run directory" >&2; exit 1
fi
mkdir -p "${RUN_DIR}/logs"
SECRETS="$(realpath -m -- "${SECRETS:-${ROOT}/env/secrets.env}")"
# shellcheck disable=SC1090
source "${ROOT}/scripts/lib/env.sh"
command -v anvil >/dev/null 2>&1 || { echo "error: anvil (Foundry) is not on PATH" >&2; exit 1; }

PIDFILE="${RUN_DIR}/anvil.pid"
ANVIL_PID=""   # only the process started below is ever stopped: a stale pid file may name a process that is not ours any more
cleanup() { if [[ -n "${ANVIL_PID}" ]]; then kill "${ANVIL_PID}" 2>/dev/null || true; fi; }
trap cleanup EXIT

if (exec 3<>"/dev/tcp/127.0.0.1/${PORT}") 2>/dev/null; then echo "port ${PORT} is already in use" >&2; exit 1; fi

echo "starting anvil fork of ${FORK_URL} on 127.0.0.1:${PORT} (chain-id 560048)"
# --block-time: without it anvil only mines on a transaction, and the deploy waits for later blocks (confirmations) forever
anvil --fork-url "${FORK_URL}" --chain-id 560048 --port "${PORT}" --host 127.0.0.1 --block-time "${ANVIL_BLOCK_TIME:-1}" >"${RUN_DIR}/logs/anvil.log" 2>&1 &
ANVIL_PID=$!
echo "${ANVIL_PID}" >"${PIDFILE}"
for _ in $(seq 1 60); do
  cast chain-id --rpc-url "http://127.0.0.1:${PORT}" >/dev/null 2>&1 && break
  sleep 1
done
RPC="http://127.0.0.1:${PORT}"
[[ "$(cast chain-id --rpc-url "${RPC}")" == "560048" ]] || { echo "anvil fork did not come up; see ${RUN_DIR}/logs/anvil.log" >&2; exit 1; }
echo "fork head: $(cast block-number --rpc-url "${RPC}")"

# give the two paying accounts a generous balance on the FORK ONLY (nothing touches public Hoodi)
MORPH="$(cd "${ROOT}/../.." && pwd)"
[[ -f "${SECRETS}" ]] || { echo "missing ${SECRETS}" >&2; exit 1; }
set -a; source "${SECRETS}"; set +a
for v in DEPLOYER_PRIVATE_KEY BATCH_SUBMITTER_PRIVATE_KEY; do
  a="$( cd "${MORPH}/contracts" && KEY="${!v}" node -e 'console.log(new (require("ethers").Wallet)(process.env.KEY).address)' )"
  cast rpc anvil_setBalance "${a}" "$(cast to-hex 100000000000000000000)" --rpc-url "${RPC}" >/dev/null   # 100 ETH, fork only
done

# RPC_FALLBACK_URLS is emptied on purpose: if the consistency proxy is switched on, it must not be able to fail over to public
# Hoodi, which would send a signed rehearsal transaction there. SECRETS is the file that was used for seeding above.
RPC_URL="${RPC}" RUN_DIR="${RUN_DIR}" WAIT_FINALIZED=0 SUBMITTER_FUND_ETH="${SUBMITTER_FUND_ETH:-0}" \
  RPC_FALLBACK_URLS="" SECRETS="${SECRETS}" "${ROOT}/scripts/deploy-l1.sh"
