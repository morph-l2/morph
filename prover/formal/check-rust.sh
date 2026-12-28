#!/usr/bin/env bash
# Rebuild traces instead of trusting checked-in Rust results.
set -euo pipefail
cd "$(dirname "$0")"
work=$(mktemp -d)
trap 'rm -rf -- "$work"' EXIT

run_example() {
  cargo run --locked --quiet --manifest-path ../Cargo.toml -p prover-executor-host --example "$1"
}

run_example formal_extract > "$work/Extracted.lean"
diff -u Bridge/Extracted.lean "$work/Extracted.lean"
sha256sum --check --quiet Bridge/sources.sha256
./check.sh
run_example formal_vectors > "$work/trace.jsonl"
lake env lean --run Bridge/Check.lean "$work/trace.jsonl" > "$work/mainnet.pi"
diff -u Bridge/mainnet.pi "$work/mainnet.pi"
