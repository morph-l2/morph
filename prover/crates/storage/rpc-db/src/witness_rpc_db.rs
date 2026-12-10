use std::{
    marker::PhantomData,
    sync::{Arc, RwLock},
};

use alloy_consensus::Header;
use alloy_primitives::{B256, Bytes, map::HashMap};
use alloy_provider::{Network, Provider};
use alloy_rlp::Decodable;
use alloy_rpc_types::BlockId;
use morph_primitives::MorphHeader;
use prover_state::SparseState;
use prover_storage_witness::{CodeIndex, WitnessDb};
use reth_storage_errors::{db::DatabaseError, provider::ProviderError};
use revm::{
    database::DatabaseRef,
    primitives::{Address, U256},
    state::{AccountInfo, Bytecode},
};

use crate::{account_proof::EIP1186AccountProofResponseCompat, error::RpcDbError};

/// A database that fetches data via `debug_executionWitness` RPC method.
///
/// Unlike [`BasicRpcDb`](crate::basic_rpc_db::BasicRpcDb) which fetches data per-account
/// via `eth_getProof`, this struct pre-fetches all required state data in a single call,
/// making it much more efficient for full-block execution.
#[derive(Debug)]
pub struct ExecutionWitnessRpcDb<P, N> {
    /// The provider which fetches data.
    pub provider: P,
    /// Chain ID used by Morph's `BLOCKHASH` opcode behavior.
    pub chain_id: u64,
    /// The block to fetch data from (parent block number).
    pub block_number: u64,
    /// The state root to fetch data from.
    pub state_root: B256,
    /// The raw RLP trie nodes of the execution witness and the force-included proofs.
    pub nodes: Vec<Bytes>,
    /// The state built from `nodes`, rooted at `state_root`.
    pub state: SparseState,
    /// The raw bytecodes of the execution witness.
    pub raw_codes: Vec<Bytes>,
    /// The bytecodes indexed by code hash.
    pub codes: CodeIndex,
    /// The cached ancestor headers indexed by block number.
    pub ancestor_headers: Arc<RwLock<HashMap<u64, Header>>>,

    phantom: PhantomData<N>,
}

impl<P: Provider<N> + Clone, N: Network> ExecutionWitnessRpcDb<P, N> {
    /// Create a new [`ExecutionWitnessRpcDb`].
    ///
    /// This fetches the `debug_executionWitness` data for the block
    /// at `block_number + 1` (i.e., the next block), and builds the
    /// [`SparseState`] from the raw witness nodes.
    ///
    /// The witness only contains the state accessed by the block. State read outside of block
    /// execution (e.g. the withdraw root) must be added separately, see [`force_include_nodes`].
    pub async fn new(
        provider: P,
        chain_id: u64,
        block_number: u64,
        state_root: B256,
    ) -> Result<Self, RpcDbError> {
        // Fetch the execution witness for the block at block_number + 1.
        // The witness contains all state trie nodes, codes, and ancestor headers
        // needed for executing the block.
        // Uses raw_request to call `debug_executionWitness` RPC method directly,
        // avoiding the need for the `debug-api` feature on alloy-provider.
        // The mode is passed explicitly: the legacy witness performs removals before insertions,
        // so it reveals every sibling needed when a removal collapses a branch.
        let execution_witness: alloy_rpc_types_debug::ExecutionWitness = provider
            .raw_request::<(BlockId, &str), alloy_rpc_types_debug::ExecutionWitness>(
                "debug_executionWitness".into(),
                ((block_number + 1).into(), "legacy"),
            )
            .await
            .map_err(RpcDbError::Transport)?;

        let nodes = execution_witness.state.clone();
        let state = SparseState::new(state_root, nodes.iter().cloned())?;
        let raw_codes = execution_witness.codes.clone();
        let codes = CodeIndex::new(raw_codes.iter().cloned());

        // Decode and index ancestor headers by their block number.
        //
        // Morph-reth's `debug_executionWitness` RLP-encodes headers using the node's
        // native `MorphHeader` type, whose encoding differs from a standard Ethereum
        // header (it carries the extra `next_l1_msg_index` field). Decoding those bytes
        // as an `alloy_consensus::Header` fails with `UnexpectedLength`, so we decode the
        // `MorphHeader` wrapper and keep its inner Ethereum header.
        let mut ancestor_headers: HashMap<u64, Header> = HashMap::default();
        for encoded in execution_witness.headers.iter() {
            let header = MorphHeader::decode(&mut encoded.as_ref())
                .map_err(RpcDbError::HeaderDecodeError)?;
            ancestor_headers.insert(header.inner.number, header.inner);
        }

        let db = Self {
            provider,
            chain_id,
            block_number,
            state_root,
            nodes,
            state,
            raw_codes,
            codes,
            ancestor_headers: Arc::new(RwLock::new(ancestor_headers)),
            phantom: PhantomData,
        };

        Ok(db)
    }

    fn db(&self) -> WitnessDb<'_> {
        WitnessDb::new(&self.state, &self.codes, self.chain_id, self.block_number + 1)
    }
}

/// Returns the trie nodes of the paths to the given `(address, slot)` pairs at `block_number`.
///
/// An execution witness only contains the state accessed by its block, so state that is read
/// outside of block execution (e.g. Morph predeploys read to derive batch public inputs) must be
/// added with these nodes. Grouping slots by address keeps this to one `eth_getProof` per account.
pub async fn force_include_nodes<P: Provider<N>, N: Network>(
    provider: &P,
    block_number: u64,
    force_include: &[(Address, U256)],
) -> Result<Vec<Bytes>, RpcDbError> {
    let mut slots_by_address: std::collections::BTreeMap<Address, Vec<B256>> = Default::default();
    for (address, slot) in force_include {
        slots_by_address.entry(*address).or_default().push(B256::from(*slot));
    }
    let mut nodes = Vec::new();
    for (address, slots) in slots_by_address {
        let proof: EIP1186AccountProofResponseCompat = provider
            .raw_request::<(Address, Vec<B256>, BlockId), _>(
                "eth_getProof".into(),
                (address, slots, block_number.into()),
            )
            .await
            .map_err(|e| RpcDbError::GetProofError(address, e.to_string()))?;
        nodes.extend(proof.account_proof);
        nodes.extend(proof.storage_proof.into_iter().flat_map(|p| p.proof));
    }
    Ok(nodes)
}

impl<P: Provider<N> + Clone, N: Network> DatabaseRef for ExecutionWitnessRpcDb<P, N> {
    type Error = ProviderError;

    /// Get basic account information from the witness-backed [`SparseState`].
    fn basic_ref(&self, address: Address) -> Result<Option<AccountInfo>, Self::Error> {
        self.db().basic_ref(address).map_err(db_error)
    }

    /// Get account code by its hash.
    fn code_by_hash_ref(&self, code_hash: B256) -> Result<Bytecode, Self::Error> {
        self.db().code_by_hash_ref(code_hash).map_err(db_error)
    }

    /// Get storage value of address at index. Fails if the witness misses the storage trie.
    fn storage_ref(&self, address: Address, index: U256) -> Result<U256, Self::Error> {
        self.db().storage_ref(address, index).map_err(db_error)
    }

    /// Get block hash by its number, with Morph-specific `keccak(chain_id || block_number)`
    /// semantics.
    fn block_hash_ref(&self, number: u64) -> Result<B256, Self::Error> {
        self.db().block_hash_ref(number).map_err(db_error)
    }
}

fn db_error(e: impl core::fmt::Display) -> ProviderError {
    ProviderError::Database(DatabaseError::Other(e.to_string()))
}
