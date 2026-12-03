# stateless-mpt (in-tree fork)

| | |
|---|---|
| Upstream | https://github.com/paradigmxyz/stateless |
| Upstream path | `crates/zeth-mpt` |
| Local path | `crates/stateless-mpt` |
| Commit | `b7c14668085547113a2715979fc20300d26cdb3f` (reth guest `reth-guest-v0.1.0-rc.9`) |
| Copied | 2026-11-30 |
| License | Apache-2.0 (Copyright 2025 RISC Zero, Inc.) |

Relevant upstream hardening already included: #54 `7be49263` (reject over-long paths),
#61 `e5837d7c` (reject malformed nodes). The storage reset semantics of #64 `14d0444` are
implemented in `prover-state` (`SparseState::apply_bundle`), not here.

## Local changes

`src/` is otherwise verbatim, including the upstream `serde`/`rkyv`/`orphan`/`rlp_serialize` cfgs and
their modules, which are not compiled because the features are not provided.

1. `Cargo.toml`: concrete `version`/`rust-version`/`license`, kept `edition = "2021"`, workspace
   `alloy-rlp`/`alloy-primitives`/`arrayvec`, `alloy-trie` pinned with
   `default-features = false, features = ["ethereum"]`, removed `[lints] workspace = true`, removed
   the `bincode`/`rkyv`/`serde`/`itertools`/`thiserror` dependencies and their features, allowed the
   then-unknown upstream cfgs (`unexpected_cfgs`).
2. `CachedTrie::try_insert` / `Node::try_insert`: fallible insertion returning
   `Err("MPT: unresolved node access")` when the insertion reaches an unresolved `Digest`,
   `Err("MPT: value in branch")` when the key ends inside a branch and `Err("MPT: empty value")` for
   empty values, instead of panicking. `Node::insert` now delegates to it with `unwrap()`, so the
   behavior of the panicking API is unchanged. Test: `try_insert_unresolved`.

Not changed (see `docs/mpt-upgrade-plan.md` section 7): errors do not carry the unresolved digest;
`decode_path` does not check the padding nibble of even paths (nodes are bound to trusted hashes).

## Syncing

Diff `src/` against upstream periodically and port security fixes as separate commits, updating this
file.
