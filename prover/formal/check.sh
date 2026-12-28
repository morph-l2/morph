#!/usr/bin/env bash
set -euo pipefail
cd "$(dirname "$0")"

# Reject unfinished proofs and new trust assumptions even outside the theorem imports.
if grep -nwE 'sorry|admit|axiom|native_decide' {Spec,Model,Security,Proofs,Bridge,Tests}/*.lean; then
  echo 'Unexpected proof placeholder, axiom or native decision procedure' >&2
  exit 1
else
  status=$?
  if [[ $status != 1 ]]; then exit "$status"; fi
fi

lake build
