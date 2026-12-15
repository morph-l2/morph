#!/usr/bin/env bash
# check-no-secrets.sh — run before committing: fails if a tracked-or-untracked, non-ignored file in this directory
# contains something that looks like a private key (0x + 64 hex digits) or a secrets file.
set -uo pipefail
cd "$(dirname "${BASH_SOURCE[0]}")/.."
bad=0
# well-known PUBLIC values: the EIP-1967 implementation / admin storage slots (no private key is allowed, not even a public one).
# Only a value that is EXACTLY one of these is skipped; any other 64-hex value on the same line is still reported.
ALLOWED=(360894a13ba1a3210667c828492db98dca3e2076cc3735a920a3ca505d382bbc
         b53127684a568b3173ae13b9f8a6016e243e63b6e8ee1178d6a717850b5d6103)
# prints "line:value" for every 64-hex-digit value (optional 0x) that is not exactly an allowed constant
hits() {
  local ln v
  while IFS=: read -r ln v; do
    v="${v#0x}"; v="${v#0X}"; v="$(tr 'A-F' 'a-f' <<<"${v}")"
    printf '%s\n' "${ALLOWED[@]}" | grep -qx -- "${v}" || echo "${ln}:${v}"
  done < <(grep -noP '(?<![0-9a-fA-F])(0[xX])?[0-9a-fA-F]{64}(?![0-9a-fA-F])' "$1")
}
while IFS= read -r f; do
  [[ -f "$f" ]] || continue
  if [[ -n "$(hits "$f")" ]]; then
    echo "possible 32-byte hex value in: $f"
    hits "$f" | cut -d: -f1 | sed 's/^/    line /'
    bad=1
  fi
done < <(git ls-files -co --exclude-standard -- .)
case "$(git ls-files -co --exclude-standard -- env | tr '\n' ' ')" in *secrets*) echo "a secrets file is not ignored"; bad=1;; esac
[[ $bad -eq 0 ]] && echo "ok: nothing that looks like a private key"
exit $bad
