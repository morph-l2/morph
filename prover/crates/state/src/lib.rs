//! Sparse Ethereum world state backed by [`stateless_mpt`].
//!
//! The state is built from a trusted state root and an untrusted pool of raw RLP trie nodes.
//! Every node is hashed here and only reachable through a hash reference that starts at a trusted
//! root, so node types are bound to the hashed bytes and never chosen by the prover. Any access to
//! a node that the witness omitted is an error, never an implicit "not present".
//!
//! This crate is chain-agnostic: it does not depend on `morph-*`, `reth-*` or `sp1-*`.
#![cfg_attr(not(test), deny(clippy::unwrap_used, clippy::expect_used, clippy::indexing_slicing))]
#![cfg_attr(not(test), warn(unused_crate_dependencies))]

mod error;
mod state;
mod witness;

pub use alloy_trie::{EMPTY_ROOT_HASH, TrieAccount};
pub use error::MptError;
pub use state::{AccountInfo, AccountUpdate, SparseState};
pub use witness::{StateWitness, reachable_nodes};
