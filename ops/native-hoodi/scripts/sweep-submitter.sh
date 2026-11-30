#!/usr/bin/env bash
# sweep-submitter.sh — send the batch submitter's L1 balance (minus a reserve) to the deployer. Stop the stack first.
# Usage: sweep-submitter.sh [RESERVE_ETH=0.01]
set -euo pipefail
ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
source "${ROOT}/scripts/lib/env.sh"
set -a; source "${ROOT}/env/secrets.env"; set +a
RPC="${HOODI_RPC:-https://rpc.hoodi.ethpandaops.io}"
RESERVE="${1:-0.01}"
export MORPH_CONTRACTS="$(cd "${ROOT}/../../contracts" && pwd)"
SUB="$(addr_of BATCH_SUBMITTER_PRIVATE_KEY)"
DEP="$(addr_of DEPLOYER_PRIVATE_KEY)"
# Everything in integer wei. The submitter pays the transfer fee out of what it keeps, so the fee is taken off the amount too:
# otherwise the balance left would be below the requested reserve. The fee of a plain transfer (21000 gas) is bounded by the
# maximum fee per gas that ethers v5 sets: 2 x base fee + a 1.5 gwei priority fee, i.e. at most 2 x the current gas price + 1.5 gwei
# (the priority term dominates on a low-fee network).
BAL_WEI="$(cast balance "${SUB}" --rpc-url "${RPC}")"; [[ "${BAL_WEI}" =~ ^[0-9]+$ ]] || { echo "could not read the submitter balance" >&2; exit 1; }
GAS_PRICE="$(cast gas-price --rpc-url "${RPC}")";       [[ "${GAS_PRICE}" =~ ^[0-9]+$ ]] || { echo "could not read the gas price" >&2; exit 1; }
AMT_WEI="$(node -e 'const b=BigInt(process.argv[1]), r=BigInt(process.argv[2]), fee=21000n*(2n*BigInt(process.argv[3])+1500000000n); console.log((b - r - fee).toString())' "${BAL_WEI}" "$(cast to-wei "${RESERVE}" ether)" "${GAS_PRICE}")"
if [[ "${AMT_WEI}" == -* || "${AMT_WEI}" == "0" ]]; then
  echo "submitter ${SUB} holds $(cast from-wei "${BAL_WEI}") ETH: nothing is left above the reserve ${RESERVE} ETH and the transfer fee; not sending"; exit 0
fi
AMT="$(cast from-wei "${AMT_WEI}")"
echo "submitter ${SUB}: $(cast from-wei "${BAL_WEI}") ETH -> sending ${AMT} to deployer ${DEP} (keeps the ${RESERVE} ETH reserve after the fee)"
echo "deployer before: $(cast balance "${DEP}" --ether --rpc-url "${RPC}")"
KEY="${BATCH_SUBMITTER_PRIVATE_KEY}" node "${ROOT}/scripts/send-tx.js" "${RPC}" "${DEP}" --value-ether "${AMT}"
sleep 20
echo "deployer after : $(cast balance "${DEP}" --ether --rpc-url "${RPC}")"
echo "submitter after: $(cast balance "${SUB}" --ether --rpc-url "${RPC}")"
