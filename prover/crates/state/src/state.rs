// Adapted from paradigmxyz/stateless@b7c14668 `crates/tries/src/zeth.rs`
// (Copyright 2025 RISC Zero, Inc., Apache-2.0).

use core::{cell::RefCell, marker::PhantomData};

use alloy_primitives::{
    Address, B256, Bytes, U256, keccak256,
    map::{B256IndexMap, indexmap::map::Entry},
};
use alloy_trie::{EMPTY_ROOT_HASH, TrieAccount};
use stateless_mpt::CachedTrie;

use crate::MptError;

/// State and storage tries are keyed by Keccak-256 hashes, so every path has 64 nibbles.
const KEY_LEN: usize = 2 * B256::len_bytes();

/// Thin typed wrapper around a [`CachedTrie`] whose values are RLP encoded `T`.
///
/// Only the fallible `try_*` accessors of the trie are used, see `clippy.toml`.
#[derive(Debug, Clone, Default)]
#[repr(transparent)]
struct RlpTrie<T> {
    inner: CachedTrie,
    phantom: PhantomData<T>,
}

impl<T: alloy_rlp::Decodable + alloy_rlp::Encodable> RlpTrie<T> {
    /// Builds the trie for the trusted `root` from untrusted, pre-hashed nodes.
    fn from_prehashed(
        root: B256,
        rlp_by_digest: &B256IndexMap<impl AsRef<[u8]>>,
    ) -> alloy_rlp::Result<Self> {
        let inner = CachedTrie::from_prehashed_nodes_with_key_len(root, rlp_by_digest, KEY_LEN)?;
        Ok(Self { inner, phantom: PhantomData })
    }

    fn get(&self, key: impl AsRef<[u8]>) -> alloy_rlp::Result<Option<T>> {
        self.inner.try_get(key)?.map(alloy_rlp::decode_exact).transpose()
    }

    fn insert(&mut self, key: impl AsRef<[u8]>, value: T) -> alloy_rlp::Result<()> {
        self.inner.try_insert(key, alloy_rlp::encode(value))
    }

    fn remove(&mut self, key: impl AsRef<[u8]>) -> alloy_rlp::Result<bool> {
        self.inner.try_remove(key)
    }

    fn hash(&mut self) -> B256 {
        self.inner.hash()
    }
}

/// The account fields that are not derived from the trie.
#[derive(Debug, Clone, Copy, PartialEq, Eq)]
pub struct AccountInfo {
    /// Account nonce.
    pub nonce: u64,
    /// Account balance.
    pub balance: U256,
    /// Hash of the account code.
    pub code_hash: B256,
}

/// The changes of a single account caused by executing a block.
#[derive(Debug, Clone, PartialEq, Eq)]
pub struct AccountUpdate {
    /// The address of the account.
    pub address: Address,
    /// The account after the block, `None` if the account was deleted.
    pub info: Option<AccountInfo>,
    /// Whether the account was destroyed (`SELFDESTRUCT`) in the block, wiping its storage.
    pub destroyed: bool,
    /// Changed storage slots (not hashed) with their new value, `0` meaning deletion.
    pub storage: Vec<(U256, U256)>,
}

/// Sparse Ethereum world state.
///
/// Built from a trusted state root and an untrusted pool of raw RLP trie nodes containing both
/// state and storage trie nodes. Storage tries are opened lazily from the `storage_root` of their
/// account. Every read or update that reaches a node missing from the pool fails.
///
/// The state is `Send` but not `Sync`.
#[derive(Clone)]
pub struct SparseState {
    /// The state trie.
    state: RlpTrie<TrieAccount>,
    /// Opened storage tries by hashed address of their account. An opened trie is always the
    /// current storage of its account, also after the storage has been cleared.
    storages: RefCell<B256IndexMap<RlpTrie<U256>>>,
    /// All witness nodes by their Keccak-256 hash, computed here.
    rlp_by_digest: B256IndexMap<Bytes>,
}

impl core::fmt::Debug for SparseState {
    fn fmt(&self, f: &mut core::fmt::Formatter<'_>) -> core::fmt::Result {
        let mut s = f.debug_struct("SparseState");
        s.field("state_root", &self.state.inner.hash_slow());
        if let Ok(storages) = self.storages.try_borrow() {
            s.field("opened_storages", &storages.len());
        }
        s.field("nodes", &self.rlp_by_digest.len()).finish()
    }
}

impl SparseState {
    /// Creates the state for the trusted `root` from untrusted raw RLP `nodes`.
    ///
    /// Nodes that are not reachable from `root` are ignored. Reachable nodes are validated while
    /// the state trie is resolved, storage trie nodes when their trie is opened.
    pub fn new(root: B256, nodes: impl IntoIterator<Item = Bytes>) -> Result<Self, MptError> {
        let rlp_by_digest: B256IndexMap<Bytes> =
            nodes.into_iter().map(|rlp| (keccak256(&rlp), rlp)).collect();
        let state = RlpTrie::from_prehashed(root, &rlp_by_digest)
            .map_err(|source| MptError::StateTrie { root, source })?;

        Ok(Self { state, storages: RefCell::new(B256IndexMap::default()), rlp_by_digest })
    }

    /// Returns the current state root.
    pub fn state_root(&mut self) -> B256 {
        self.state.hash()
    }

    /// Returns the account of `address`, `None` if it does not exist.
    pub fn account(&self, address: Address) -> Result<Option<TrieAccount>, MptError> {
        self.account_by_hash(keccak256(address))
    }

    fn account_by_hash(&self, hashed_address: B256) -> Result<Option<TrieAccount>, MptError> {
        self.state
            .get(hashed_address)
            .map_err(|source| MptError::Account { hashed_address, source })
    }

    /// Returns the value of `slot` in the storage of `address`, `0` if it is not set.
    pub fn storage(&self, address: Address, slot: U256) -> Result<U256, MptError> {
        let hashed_address = keccak256(address);
        let hashed_slot = keccak256(B256::from(slot));

        let mut storages = self.storages.borrow_mut();
        let storage_trie = match storages.entry(hashed_address) {
            Entry::Occupied(entry) => entry.into_mut(),
            Entry::Vacant(entry) => {
                let root = self
                    .account_by_hash(hashed_address)?
                    .map_or(EMPTY_ROOT_HASH, |account| account.storage_root);
                if root == EMPTY_ROOT_HASH {
                    return Ok(U256::ZERO);
                }
                let trie = RlpTrie::from_prehashed(root, &self.rlp_by_digest)
                    .map_err(|source| MptError::StorageTrie { hashed_address, root, source })?;
                entry.insert(trie)
            }
        };

        storage_trie
            .get(hashed_slot)
            .map(Option::unwrap_or_default)
            .map_err(|source| MptError::Storage { hashed_address, hashed_slot, source })
    }

    /// Replaces the storage of the account by an empty trie, keeping it opened.
    pub fn clear_storage(&mut self, hashed_address: B256) {
        self.storages.get_mut().insert(hashed_address, RlpTrie::default());
    }

    /// Returns the opened storage trie of the account, opening it if necessary.
    fn storage_trie_mut(&mut self, hashed_address: B256) -> Result<&mut RlpTrie<U256>, MptError> {
        let trie = match self.storages.get_mut().entry(hashed_address) {
            Entry::Occupied(entry) => entry.into_mut(),
            Entry::Vacant(entry) => {
                let root = self
                    .state
                    .get(hashed_address)
                    .map_err(|source| MptError::Account { hashed_address, source })?
                    .map_or(EMPTY_ROOT_HASH, |account| account.storage_root);
                let trie = RlpTrie::from_prehashed(root, &self.rlp_by_digest)
                    .map_err(|source| MptError::StorageTrie { hashed_address, root, source })?;
                entry.insert(trie)
            }
        };
        Ok(trie)
    }

    /// Applies the changes of one block and returns the new state root.
    ///
    /// The result does not depend on the order of `updates`:
    /// 1. the storage of every destroyed account is cleared;
    /// 2. every account that still exists is written, after its storage changes have been applied
    ///    (insertions before removals, so that removals can collapse onto inserted nodes);
    /// 3. deleted accounts are removed last.
    ///
    /// On error the state must be discarded, it may be partially updated.
    pub fn apply_updates(
        &mut self,
        updates: impl IntoIterator<Item = AccountUpdate>,
    ) -> Result<B256, MptError> {
        let mut updates: Vec<(B256, AccountUpdate)> =
            updates.into_iter().map(|update| (keccak256(update.address), update)).collect();
        updates.sort_unstable_by_key(|(hashed_address, _)| *hashed_address);

        for (hashed_address, update) in &updates {
            if update.destroyed {
                self.clear_storage(*hashed_address);
            }
        }

        let mut removed_accounts = Vec::new();
        for (hashed_address, update) in updates {
            let Some(info) = update.info else {
                removed_accounts.push(hashed_address);
                continue;
            };

            let storage_root = if !update.storage.is_empty() {
                let storage_trie = self.storage_trie_mut(hashed_address)?;
                let mut storage: Vec<(B256, U256)> = update
                    .storage
                    .iter()
                    .map(|(slot, value)| (keccak256(B256::from(*slot)), *value))
                    .collect();
                storage.sort_unstable();
                for (hashed_slot, value) in &storage {
                    if !value.is_zero() {
                        storage_trie.insert(hashed_slot, *value).map_err(|source| {
                            MptError::Storage { hashed_address, hashed_slot: *hashed_slot, source }
                        })?;
                    }
                }
                // removals must happen last, otherwise unresolved orphans might still exist
                for (hashed_slot, value) in &storage {
                    if value.is_zero() {
                        storage_trie.remove(hashed_slot).map_err(|source| MptError::Storage {
                            hashed_address,
                            hashed_slot: *hashed_slot,
                            source,
                        })?;
                    }
                }
                storage_trie.hash()
            } else if let Some(storage_trie) = self.storages.get_mut().get_mut(&hashed_address) {
                // an opened storage trie is the current one, also after a reset
                storage_trie.hash()
            } else {
                self.account_by_hash(hashed_address)?
                    .map_or(EMPTY_ROOT_HASH, |account| account.storage_root)
            };

            let account = TrieAccount {
                nonce: info.nonce,
                balance: info.balance,
                storage_root,
                code_hash: info.code_hash,
            };
            self.state
                .insert(hashed_address, account)
                .map_err(|source| MptError::Account { hashed_address, source })?;
        }

        for hashed_address in removed_accounts {
            self.state
                .remove(hashed_address)
                .map_err(|source| MptError::Account { hashed_address, source })?;
            self.storages.get_mut().swap_remove(&hashed_address);
        }

        Ok(self.state.hash())
    }

    /// Applies the [`revm::database::BundleState`] of one block and returns the new state root.
    ///
    /// Storage resets are taken from [`revm::database::BundleAccount::was_destroyed`] rather than
    /// from a hashed post state, as in paradigmxyz/stateless#64 (`14d0444`). This relies on the
    /// semantics of revm's `BundleAccount`; re-check it whenever revm is upgraded.
    #[cfg(feature = "revm")]
    pub fn apply_bundle(&mut self, bundle: &revm::database::BundleState) -> Result<B256, MptError> {
        self.apply_updates(bundle.state.iter().map(|(address, account)| AccountUpdate {
            address: *address,
            info: account.info.as_ref().map(|info| AccountInfo {
                nonce: info.nonce,
                balance: info.balance,
                code_hash: info.code_hash,
            }),
            destroyed: account.was_destroyed(),
            storage:
                account.storage.iter().map(|(slot, value)| (*slot, value.present_value)).collect(),
        }))
    }
}
