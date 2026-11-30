#!/usr/bin/env bash
#
# reset-env.sh — put this machine's environment back into a clean state, and be able to restore it exactly. Nothing is ever deleted, only moved (mv).
#
# Usage:
#   reset-env.sh plan    [--with-build] [--new-keys]         only print what would be done (default command, changes nothing)
#   reset-env.sh run     [--with-build] [--new-keys] --yes   really do it
#   reset-env.sh restore <timestamp> --yes                  move what one earlier reset moved away back where it was
#   reset-env.sh list                                       list the existing archives
#
# What run does (in order):
#   1. Check the submitter's balance on L1; above SWEEP_THRESHOLD_ETH (default 0.02) it refuses, so recover the funds first (--ignore-balance skips this)
#   2. morph-native.sh down (stops every process)
#   3. Move the run data under run/ (l1, l2, failed attempts, test output, logs) to run/archive/<timestamp>/
#   4. --with-build: also move the binaries and build products (bin/, go-ethereum/build/bin, node/build/bin, the tx-submitter binary,
#      gas-oracle/app/target, and contracts' node_modules/artifacts/dist/typechain-types). All of these are ignored by git
#   5. --new-keys: move the old env/secrets.env to env/archive/secrets-<timestamp>.env and create a new one: the deployer key and the RPC settings are kept,
#      the sequencer / batch submitter / gas oracle keys (and the challenger key, if the file has one) are generated again (private keys are never printed)
#   6. Write run/archive/<timestamp>/MANIFEST.tsv (original path <TAB> new path); restore relies on it
#
# Not touched: files tracked by git, the deployer key, notes/ and docs, deployments/ (deployment records).
# Contracts already deployed on public Hoodi are not affected (nothing on a chain can be "emptied").
set -euo pipefail

ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
MORPH="${MORPH:-$(cd "${ROOT}/../.." && pwd)}"
CTL="${ROOT}/scripts/morph-native.sh"
SECRETS="${SECRETS:-${ROOT}/env/secrets.env}"
ARCH="${ROOT}/run/archive"
THRESH="${SWEEP_THRESHOLD_ETH:-0.02}"
# shellcheck disable=SC1090
source "${ROOT}/scripts/lib/env.sh"

die() { echo "error: $*" >&2; exit 1; }
say() { printf '%s %s\n' "$(date +%H:%M:%S)" "$*"; }

CMD="${1:-plan}"; [[ $# -gt 0 ]] && shift
WITH_BUILD=0; NEW_KEYS=0; YES=0; IGNORE_BAL=0; TS_ARG=""
for a in "$@"; do
  case "$a" in
    --with-build) WITH_BUILD=1 ;; --new-keys) NEW_KEYS=1 ;; --yes) YES=1 ;; --ignore-balance) IGNORE_BAL=1 ;;
    -*) die "unknown option $a" ;; *) TS_ARG="$a" ;;
  esac
done

data_paths() { # run data: everything under run/ except the archive itself
  local p
  for p in "${ROOT}"/run/*; do [[ "$p" == "${ARCH}" ]] && continue; [[ -e "$p" ]] && echo "$p"; done
}
build_paths() {
  local p
  for p in "${ROOT}/bin" "${MORPH}/go-ethereum/build/bin" "${MORPH}/node/build/bin" "${MORPH}/tx-submitter/tx-submitter" \
           "${MORPH}/gas-oracle/app/target" "${MORPH}/contracts/node_modules" "${MORPH}/contracts/artifacts" \
           "${MORPH}/contracts/dist" "${MORPH}/contracts/typechain-types"; do
    [[ -e "$p" ]] && echo "$p"
  done
}

# Every run directory under run/ that has a live process in its pids/ (a stack started with another L2_RUN, for example
# run/l2-v2, keeps its pid files there). Reset moves all of run/, so all of them have to be seen and stopped first.
live_l2_dirs() {
  local d f
  for d in "${ROOT}"/run/*/; do
    d="${d%/}"; [[ "$d" == "${ARCH}" ]] && continue
    for f in "$d"/pids/*.pid; do
      [[ -f "$f" ]] && kill -0 "$(cat "$f" 2>/dev/null)" 2>/dev/null && { echo "$d"; break; }
    done
  done
}
alive_any() { [[ -n "$(live_l2_dirs)" ]]; }

# value of a variable in secrets.env without printing anything else
secret() { ( set -a; source "${SECRETS}"; set +a; printf '%s' "${!1:-}" ); }

submitter_balance_eth() {
  local key rpc addr
  key="$(secret BATCH_SUBMITTER_PRIVATE_KEY)"; rpc="${HOODI_RPC:-https://rpc.hoodi.ethpandaops.io}"
  [[ -n "${key}" ]] || { echo "?"; return; }
  addr="$(BATCH_SUBMITTER_PRIVATE_KEY="${key}" addr_of BATCH_SUBMITTER_PRIVATE_KEY 2>/dev/null)" || { echo "?"; return; }
  cast balance "${addr}" --ether --rpc-url "${rpc}" 2>/dev/null || echo "?"
}

gen_secrets() { # $1 = new file; copies the old one, replacing the three generated roles
  python3 -I - "${SECRETS}" "$1" <<'PY'
import json, re, subprocess, sys
src, dst = sys.argv[1:3]
roles = ["SEQUENCER_PRIVATE_KEY", "BATCH_SUBMITTER_PRIVATE_KEY", "L2_GAS_ORACLE_PRIVATE_KEY"]
def new_key():
    out = json.loads(subprocess.check_output(["cast", "wallet", "new", "--json"]))
    if isinstance(out, dict) and "data" in out: out = out["data"]
    if isinstance(out, list): out = out[0]
    return out["private_key"]
text = open(src).read()
optional = ["CHALLENGER_PRIVATE_KEY"]   # absent in secrets files made before the challenger was added
for r in roles + optional:
    pat = re.compile(r'^(\s*(?:export\s+)?' + r + r'\s*=\s*).*$', re.M)
    if not pat.search(text):
        if r in optional: continue
        sys.exit("role not found in secrets: " + r)
    k = new_key()
    text = pat.sub(lambda m: m.group(1) + k, text, count=1)
open(dst, "w").write(text)
PY
  chmod 600 "$1"
}

do_plan_or_run() {
  local ts items=() p
  ts="$(date +%Y%m%d-%H%M%S)"
  mapfile -t items < <(data_paths)
  [[ "${WITH_BUILD}" -eq 1 ]] && mapfile -t -O "${#items[@]}" items < <(build_paths)

  echo "== reset-env ${CMD} (timestamp ${ts})"
  echo "-- submitter balance on L1: $(submitter_balance_eth) ETH (threshold ${THRESH})"
  if alive_any; then
    echo "-- processes: RUNNING in: $(live_l2_dirs | sed "s#^${ROOT}/##" | tr '\n' ' ')-> will be stopped with morph-native.sh down"
  else
    echo "-- processes: none running"
  fi
  echo "-- will move to ${ARCH}/${ts}/ :"
  for p in "${items[@]}"; do printf '     %s  (%s)\n' "${p#"${ROOT}"/}" "$(du -sh "$p" 2>/dev/null | cut -f1)"; done
  [[ "${WITH_BUILD}" -eq 1 ]] || echo "     (build artifacts NOT included: add --with-build)"
  if [[ "${NEW_KEYS}" -eq 1 ]]; then
    echo "-- keys: env/secrets.env -> env/archive/secrets-${ts}.env ; new secrets.env keeps deployer + RPC settings, regenerates the sequencer / submitter / gas-oracle keys (and the challenger key, if the file has one)"
  else
    echo "-- keys: unchanged (add --new-keys to regenerate sequencer / submitter / oracle / challenger keys)"
  fi
  [[ "${CMD}" == plan ]] && { echo "== plan only; nothing was changed. Re-run as: reset-env.sh run ... --yes"; return 0; }

  [[ "${YES}" -eq 1 ]] || die "refusing to run without --yes"
  if [[ "${IGNORE_BAL}" -ne 1 ]]; then
    local bal; bal="$(submitter_balance_eth)"
    [[ "${bal}" != "?" ]] || die "could not read the submitter balance; fix the RPC or pass --ignore-balance"
    awk -v b="${bal}" -v t="${THRESH}" 'BEGIN{exit !(b+0 > t+0)}' && die "submitter still holds ${bal} ETH (> ${THRESH}): sweep it to the deployer first, or pass --ignore-balance"
  fi

  local d
  while IFS= read -r d; do [[ -n "$d" ]] && L2_RUN="$d" "${CTL}" down; done < <(live_l2_dirs)
  alive_any && die "processes still alive after down: $(live_l2_dirs | tr '\n' ' ')"
  local dest="${ARCH}/${ts}" man
  mkdir -p "${dest}"; man="${dest}/MANIFEST.tsv"; : >"${man}"
  local n=0
  for p in "${items[@]}"; do
    n=$((n + 1)); mkdir -p "${dest}/${n}"
    mv "$p" "${dest}/${n}/" && printf '%s\t%s\n' "$p" "${dest}/${n}/$(basename "$p")" >>"${man}"
    say "moved ${p#"${ROOT}"/}"
  done
  if [[ "${NEW_KEYS}" -eq 1 ]]; then
    mkdir -p "${ROOT}/env/archive"
    local old="${ROOT}/env/archive/secrets-${ts}.env"
    cp -p "${SECRETS}" "${old}.tmp" && gen_secrets "${SECRETS}.new" && mv "${old}.tmp" "${old}" && mv "${SECRETS}.new" "${SECRETS}"
    printf '%s\t%s\n' "${SECRETS}" "${old}" >>"${man}.keys"
    say "secrets regenerated (old file kept at env/archive/secrets-${ts}.env)"
  fi
  mkdir -p "${ROOT}/run"
  echo "== done. Restore with: reset-env.sh restore ${ts} --yes"
}

do_restore() {
  [[ -n "${TS_ARG}" ]] || die "usage: restore <timestamp> --yes"
  local man="${ARCH}/${TS_ARG}/MANIFEST.tsv" orig cur
  [[ -f "${man}" ]] || die "no manifest ${man}"
  echo "== restore ${TS_ARG}"
  while IFS=$'\t' read -r orig cur; do
    if [[ -e "${orig}" ]]; then echo "  CONFLICT (exists now): ${orig}"; CONFLICT=1; else echo "  ${cur#"${ROOT}"/} -> ${orig#"${ROOT}"/}"; fi
  done <"${man}"
  [[ "${CONFLICT:-0}" -eq 0 ]] || die "some targets exist; reset again or move them away first"
  [[ "${YES}" -eq 1 ]] || { echo "== preview only; add --yes"; return 0; }
  alive_any && die "stop the stack first (morph-native.sh down)"
  while IFS=$'\t' read -r orig cur; do mkdir -p "$(dirname "${orig}")"; mv "${cur}" "${orig}"; done <"${man}"
  if [[ -f "${man}.keys" ]]; then
    while IFS=$'\t' read -r orig cur; do
      echo "  note: the keys of that time are in ${cur#"${ROOT}"/}; current secrets.env was NOT overwritten (copy it yourself if wanted)"
    done <"${man}.keys"
  fi
  echo "== restored"
}

case "${CMD}" in
  plan|run) do_plan_or_run ;;
  restore)  do_restore ;;
  list)     ls -1 "${ARCH}" 2>/dev/null || echo "(no archives)" ;;
  *)        sed -n '2,25p' "${BASH_SOURCE[0]}" | sed 's/^# \{0,1\}//'; exit 1 ;;
esac
