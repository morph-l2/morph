use alloy_primitives::B256;

/// Errors of the sparse state.
///
/// Wraps the [`alloy_rlp::Error`] reported by the trie together with the location of the failure.
/// Accessing a node that the witness omitted is reported as `"MPT: unresolved node access"`.
#[derive(Debug, Clone, PartialEq, Eq)]
pub enum MptError {
    /// The state trie could not be built from the witness for the given trusted root.
    StateTrie {
        /// The trusted state root.
        root: B256,
        /// The underlying error.
        source: alloy_rlp::Error,
    },
    /// The storage trie of an account could not be built from the witness.
    StorageTrie {
        /// The hashed address of the account.
        hashed_address: B256,
        /// The storage root taken from the account.
        root: B256,
        /// The underlying error.
        source: alloy_rlp::Error,
    },
    /// Reading or updating an account in the state trie failed.
    Account {
        /// The hashed address of the account.
        hashed_address: B256,
        /// The underlying error.
        source: alloy_rlp::Error,
    },
    /// Reading or updating a storage slot failed.
    Storage {
        /// The hashed address of the account.
        hashed_address: B256,
        /// The hashed storage slot.
        hashed_slot: B256,
        /// The underlying error.
        source: alloy_rlp::Error,
    },
}

impl core::fmt::Display for MptError {
    fn fmt(&self, f: &mut core::fmt::Formatter<'_>) -> core::fmt::Result {
        match self {
            Self::StateTrie { root, source } => {
                write!(f, "failed to build state trie with root {root}: {source}")
            }
            Self::StorageTrie { hashed_address, root, source } => write!(
                f,
                "failed to build storage trie of hashed address {hashed_address} with root {root}: \
                 {source}"
            ),
            Self::Account { hashed_address, source } => {
                write!(f, "failed to access account at hashed address {hashed_address}: {source}")
            }
            Self::Storage { hashed_address, hashed_slot, source } => write!(
                f,
                "failed to access storage slot {hashed_slot} of hashed address {hashed_address}: \
                 {source}"
            ),
        }
    }
}

impl core::error::Error for MptError {}
