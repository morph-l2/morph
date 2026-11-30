#!/usr/bin/env bash
# export-deployment.sh — save a record of a deployment under deployments/<NAME>/ (no private keys).
# Usage: export-deployment.sh NAME [L1_RUN_DIR=run/l1]
#
# Everything is taken from the selected run directory. The public addresses of the roles are the ones deploy-l1.sh saved with
# that run (state/accounts.tsv), not the keys in env/secrets.env: those may have been rotated since, and an export of run A must
# not describe run B's accounts. A run made before that file existed is exported with its role addresses marked as unknown.
# The record is built in a temporary directory and moved into place only when it is complete, so a failed export leaves the
# name free for a retry.
set -euo pipefail
ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
NAME="${1:?usage: export-deployment.sh NAME [L1_RUN_DIR]}"
L1="$(realpath -m -- "${2:-${ROOT}/run/l1}")"
D="${ROOT}/deployments/${NAME}"
source "${ROOT}/scripts/lib/env.sh"
[[ -f "${L1}/deployment/hoodidev.json" ]] || { echo "no deployment in ${L1}" >&2; exit 1; }
[[ ! -e "${D}" ]] || { echo "${D} exists; refusing to overwrite" >&2; exit 1; }
# a run that stopped after the contracts were deployed has no L2 genesis: it is not a complete record
for f in "${L1}/genesis/genesis-l2.json" "${L1}/genesis/rollup.json"; do
  [[ -s "${f}" ]] || { echo "missing ${f}: the run in ${L1} did not get as far as the L2 genesis; nothing was exported" >&2; exit 1; }
done

mkdir -p "${ROOT}/deployments"
TMP="${D}.partial.$$"
trap 'rm -rf "${TMP}"' EXIT        # removes only the directory this invocation created, and only if it was not moved into place
mkdir -p "${TMP}/genesis" "${TMP}/verification"
cp "${L1}/deployment/hoodidev.json" "${TMP}/contracts.json"
cp "${L1}"/genesis/*.json "${TMP}/genesis/"
[[ -f "${L1}/state/start-block.dec" ]] && cp "${L1}/state/start-block.dec" "${TMP}/l1-start-block.txt"
cp "${ROOT}/notes/versions.md" "${TMP}/versions.md"
# reports that belong to this run: the ones kept in its own directory
shopt -s nullglob
for f in "${L1}"/*.out "${L1}"/verification/*; do [[ -f "$f" ]] && cp "$f" "${TMP}/verification/"; done
shopt -u nullglob

ACC="${L1}/state/accounts.tsv"
{
  echo "# Deployment ${NAME}"; echo
  echo "- exported: $(date -Is)"
  echo "- L1: Ethereum Hoodi (chain 560048); L2 chain id 53077"
  echo "- L1 start block: $(cat "${TMP}/l1-start-block.txt" 2>/dev/null || echo '?')"
  echo "- L2 genesis hash: $(node -e 'try{const j=require(process.argv[1]);console.log(j.genesisHash||j.hash||"see genesis/")}catch(e){console.log("see genesis/")}' "${TMP}/genesis/rollup.json" 2>/dev/null || echo 'see genesis/')"
  echo; echo "## Accounts (addresses only)"; echo
  echo "| role | address |"; echo "|---|---|"
  if [[ -s "${ACC}" ]]; then
    while IFS=$'\t' read -r role addr; do [[ -n "${role}" ]] && echo "| ${role} | ${addr} |"; done <"${ACC}"
  else
    echo "| (not recorded) | this run predates state/accounts.tsv: the role addresses are unknown |"
  fi
  echo; echo "## Contracts (L1)"; echo; echo "| name | address |"; echo "|---|---|"
  node -e 'for (const x of JSON.parse(require("fs").readFileSync(process.argv[1],"utf8"))) console.log("| "+x.name+" | "+x.address+" |")' "${TMP}/contracts.json"
  echo; echo "Files: contracts.json, genesis/, versions.md, verification/ (the reports stored in the run directory)."
} >"${TMP}/README.md"
mv "${TMP}" "${D}"
trap - EXIT
echo "exported to ${D}"
