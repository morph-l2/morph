use alloy_consensus::{BlockHeader, Sealable};
use alloy_primitives::{Address, B256, Bytes, U256};
use alloy_provider::{DynProvider, Provider};
use anyhow::{Context, bail, ensure};
use futures::{StreamExt, TryStreamExt, stream};
use morph_primitives::{MorphHeader, MorphTxEnvelope};
use prover_executor_core::{MorphExecutor, chain_spec_by_chain_id, validate_block_pre_execution};
use prover_primitives::predeployed::l2_to_l1_message::{WITHDRAW_ROOT_ADDRESS, WITHDRAW_ROOT_SLOT};
use prover_state::SparseState;
use prover_storage_rpc::{
    basic_rpc_db::{BasicRpcDb, RpcDb},
    witness_rpc_db::{ExecutionWitnessRpcDb, force_include_nodes},
};
use revm::database::BundleState;

use crate::utils::{
    HostExecutorOutput, MorphRpcBlock, beneficiary_by_chain_id, query_morph_rpc_block,
    query_morph_rpc_header,
};

/// The consensus block type both execution paths operate on.
type MorphConsensusBlock = alloy_consensus::Block<MorphTxEnvelope, MorphHeader>;

/// Predeployed contract (address, slot) pairs that are read outside of block execution to derive
/// the batch public inputs, so they must be present in the batch witness regardless of whether
/// any block touches them.
pub const PREDEPLOYED_FORCE_INCLUDE: [(Address, U256); 1] =
    [(WITHDRAW_ROOT_ADDRESS, WITHDRAW_ROOT_SLOT)];

/// Batch-level context for executing one block, supplied by the caller so that it is fetched
/// once per batch rather than once per block.
#[derive(Debug, Clone, Copy)]
pub struct ExecuteBlockArgs<'a> {
    /// Layer-2 chain id.
    pub chain_id: u64,
    /// Header of the block's parent; the block is validated against it and executed on its
    /// state root.
    pub parent: &'a MorphHeader,
}

/// Data-source strategy for building the [`EvmInput`](crate::EvmInput).
#[derive(Debug, Clone, Copy, PartialEq, Eq, Default)]
pub enum InputSource {
    /// Fetch state via per-account `eth_getProof` calls.
    ///
    /// Incomplete: blocks whose removals collapse a branch onto a sibling branch fail.
    #[default]
    Basic,
    /// Fetch state via a single `debug_executionWitness` call (reth).
    ExecutionWitness,
}

/// Maximum number of blocks fetched and executed concurrently by [`HostExecutor::execute_range`].
///
/// Overridable through the `HOST_EXECUTE_CONCURRENCY` environment variable.
const DEFAULT_EXECUTE_CONCURRENCY: usize = 1;

fn execute_concurrency() -> usize {
    std::env::var("HOST_EXECUTE_CONCURRENCY")
        .ok()
        .and_then(|value| value.parse::<usize>().ok())
        .filter(|&value| value > 0)
        .unwrap_or(DEFAULT_EXECUTE_CONCURRENCY)
}

/// Aborts the spawned task when dropped, so that a failing block cancels the in-flight ones.
struct AbortOnDrop<T>(tokio::task::JoinHandle<T>);

impl<T> Drop for AbortOnDrop<T> {
    fn drop(&mut self) {
        self.0.abort();
    }
}

impl<T> std::future::Future for AbortOnDrop<T> {
    type Output = Result<T, tokio::task::JoinError>;

    fn poll(
        mut self: std::pin::Pin<&mut Self>,
        cx: &mut std::task::Context<'_>,
    ) -> std::task::Poll<Self::Output> {
        std::pin::Pin::new(&mut self.0).poll(cx)
    }
}

/// An executor that fetches data from a [Provider] to execute blocks in the [ClientExecutor].
#[derive(Debug, Clone)]
pub struct HostExecutor;

impl HostExecutor {
    /// Executes the blocks `start_block..=end_block` and returns their outputs in order.
    ///
    /// Batch-level data is fetched once: the chain id, and the header of the parent of
    /// `start_block`. Every block is validated against, and executed on the state root of, its
    /// predecessor, so headers are chained instead of re-fetched. Blocks are fetched and executed
    /// up to `HOST_EXECUTE_CONCURRENCY` at a time: once chained, each block only depends on the
    /// header of its predecessor, not on its execution.
    pub async fn execute_range(
        start_block: u64,
        end_block: u64,
        provider: &DynProvider,
        source: InputSource,
    ) -> Result<Vec<HostExecutorOutput>, anyhow::Error> {
        ensure!(
            end_block >= start_block,
            "end_block ({end_block}) must be >= start_block ({start_block})"
        );
        let parent_number = start_block.checked_sub(1).context("start_block must be > 0")?;
        let concurrency = execute_concurrency();

        let (chain_id, batch_parent) = futures::try_join!(
            async {
                provider.get_chain_id().await.context("failed to fetch chain_id from provider")
            },
            query_morph_rpc_header(parent_number, provider),
        )?;
        let blocks: Vec<MorphRpcBlock> = stream::iter(start_block..=end_block)
            .map(|number| fetch_block(number, provider))
            .buffered(concurrency)
            .try_collect()
            .await?;

        // The parent of each block is its predecessor in the range, with the header as reported
        // by the node: the executed header replaces the coinbase with the configured beneficiary,
        // which changes its hash.
        let parents: Vec<MorphHeader> = std::iter::once(batch_parent.inner)
            .chain(blocks.iter().map(|block| block.header.inner.clone()))
            .collect();
        let contexts = blocks
            .into_iter()
            .zip(&parents)
            .map(|(block, parent)| {
                ExecutionContext::new(block, ExecuteBlockArgs { chain_id, parent })
            })
            .collect::<Result<Vec<_>, _>>()?;

        stream::iter(contexts)
            .map(|ctx| {
                let provider = provider.clone();
                AbortOnDrop(tokio::spawn(async move { ctx.execute(source, &provider).await }))
            })
            .buffered(concurrency)
            .map(|joined| joined.context("block execution task failed")?)
            .try_collect()
            .await
    }

    /// Executes `block_number` with the batch-level context `args` supplied by the caller.
    pub async fn execute_block(
        block_number: u64,
        args: ExecuteBlockArgs<'_>,
        provider: &DynProvider,
        source: InputSource,
    ) -> Result<HostExecutorOutput, anyhow::Error> {
        let block = fetch_block(block_number, provider).await?;
        ExecutionContext::new(block, args)?.execute(source, provider).await
    }

    /// Returns the trie nodes of [`PREDEPLOYED_FORCE_INCLUDE`] in the state after
    /// `block_number`, i.e. the pre-state of a batch starting at `block_number + 1`.
    ///
    /// Every unresolved node the stateless execution encounters belongs to the pre-state of the
    /// batch, so these nodes reveal the slots also after the last block of the batch.
    pub async fn force_include_nodes(
        block_number: u64,
        provider: &DynProvider,
    ) -> Result<Vec<Bytes>, anyhow::Error> {
        force_include_nodes(provider, block_number, &PREDEPLOYED_FORCE_INCLUDE)
            .await
            .with_context(|| format!("failed to fetch force-included state at {block_number}"))
    }

    /// Executes the block of `ctx` by:
    /// 1) executing all txs against an RPC-backed DB rooted at the parent state
    /// 2) verifying the computed post-state root
    async fn execute_with_basic_rpc(
        ctx: ExecutionContext,
        provider: &DynProvider,
    ) -> Result<HostExecutorOutput, anyhow::Error> {
        let block_number = ctx.block_num;
        let chain_spec = chain_spec_by_chain_id(ctx.chain_id);
        validate_block_pre_execution(&ctx.morph_block, &chain_spec)
            .with_context(|| format!("failed to validate block {block_number} before execution"))?;

        // Init DB (RPC-backed, rooted at previous block).
        let rpc_db = BasicRpcDb::new(
            provider.clone(),
            ctx.chain_id,
            ctx.prev_block_number,
            ctx.prev_state_root,
        );

        // Execute the whole block via reth's BasicBlockExecutor.
        let core_executor = MorphExecutor::new_ref(&rpc_db, chain_spec);
        let bundle_state = core_executor
            .execute_block(ctx.morph_block.clone())
            .with_context(|| format!("failed to execute block {block_number}"))?;

        // Collect the trie nodes of the touched accounts and slots from the provider.
        let nodes = rpc_db.state(&bundle_state).await.context("failed to populate post-state")?;
        let state = SparseState::new(ctx.prev_state_root, nodes.iter().cloned())
            .context("failed to build pre-state from proofs")?;
        // The RPC DB caches all codes it loaded, so they are all used.
        let codes = rpc_db.bytecodes();

        verify_post_state_root(state, &bundle_state, ctx.post_state_root, block_number, "")?;

        log::debug!("success execute block_{} in host, txns.len: {}", ctx.block_num, ctx.tx_count);

        Ok(HostExecutorOutput {
            chain_id: ctx.chain_id,
            beneficiary: ctx.beneficiary,
            block: ctx.morph_block,
            nodes,
            codes,
            created_codes: created_codes(&bundle_state),
            prev_state_root: ctx.prev_state_root,
            post_state_root: ctx.post_state_root,
        })
    }

    /// Executes the block of `ctx` using a pre-fetched `debug_executionWitness` instead of
    /// per-account `eth_getProof` calls.
    ///
    /// This is significantly more efficient than [`Self::execute_with_basic_rpc`] because it
    /// fetches all required state data in a single RPC call rather than one call per account.
    async fn execute_with_witness(
        ctx: ExecutionContext,
        provider: &DynProvider,
    ) -> Result<HostExecutorOutput, anyhow::Error> {
        let block_number = ctx.block_num;
        let chain_spec = chain_spec_by_chain_id(ctx.chain_id);
        validate_block_pre_execution(&ctx.morph_block, &chain_spec)
            .with_context(|| format!("failed to validate block {block_number} before execution"))?;

        // Build the witness-backed DB.  This issues a single `debug_executionWitness` RPC call
        // and pre-populates the entire pre-state trie in memory.
        let witness_db = ExecutionWitnessRpcDb::new(
            provider.clone(),
            ctx.chain_id,
            ctx.prev_block_number,
            ctx.prev_state_root,
        )
        .await
        .context("failed to build ExecutionWitnessRpcDb")?;

        // Execute the whole block via reth's BasicBlockExecutor.
        let core_executor = MorphExecutor::new_ref(&witness_db, chain_spec);
        let bundle_state = core_executor
            .execute_block(ctx.morph_block.clone())
            .with_context(|| format!("failed to execute block {block_number}"))?;

        // Verify post state root by applying the bundle diff to the pre-state.
        verify_post_state_root(
            witness_db.state.clone(),
            &bundle_state,
            ctx.post_state_root,
            block_number,
            " (witness)",
        )?;

        log::debug!(
            "success execute block_{} in host (witness), txns.len: {}",
            ctx.block_num,
            ctx.tx_count
        );

        // Only keep the codes the execution requested.
        let used: std::collections::HashSet<_> =
            witness_db.codes.used_hashes().into_iter().collect();
        let codes = witness_db
            .raw_codes
            .iter()
            .filter(|code| used.contains(&alloy_primitives::keccak256(code)))
            .cloned()
            .collect();
        Ok(HostExecutorOutput {
            chain_id: ctx.chain_id,
            beneficiary: ctx.beneficiary,
            block: ctx.morph_block,
            nodes: witness_db.nodes,
            codes,
            created_codes: created_codes(&bundle_state),
            prev_state_root: ctx.prev_state_root,
            post_state_root: ctx.post_state_root,
        })
    }
}

/// Provider-fetched data shared by both execution paths before a block is run.
struct ExecutionContext {
    /// The block, converted to the consensus representation the executor operates on.
    morph_block: MorphConsensusBlock,
    /// Layer-2 chain id.
    chain_id: u64,
    /// Sequencer/beneficiary (coinbase) resolved per chain — see [`beneficiary_by_chain_id`].
    beneficiary: Address,
    /// Number of the parent block, used to root the state-backing DB.
    prev_block_number: u64,
    /// State root of the parent block (the MPT root the DB is initialized against).
    prev_state_root: B256,
    /// State root expected after executing the block (from the block header).
    post_state_root: B256,
    tx_count: usize,
    block_num: u64,
}

impl ExecutionContext {
    /// Validates `block` against the caller-supplied parent header, and converts it into the
    /// consensus representation both execution paths consume.
    fn new(block: MorphRpcBlock, args: ExecuteBlockArgs<'_>) -> Result<Self, anyhow::Error> {
        let block_num = block.header.number();
        let parent = args.parent;
        // Binds the parent to this block by hash and number, so the parent's state root is the
        // MPT root the state-backing DB must be initialized against.
        ensure!(
            parent.number().checked_add(1) == Some(block_num),
            "block {block_num} does not follow its parent {}",
            parent.number()
        );
        ensure!(
            block.header.parent_hash() == parent.hash_slow(),
            "block {block_num} is not a child of the supplied parent {}",
            parent.number()
        );
        let post_state_root = block.header.state_root();

        // beneficiary(coinbase)
        // In Clique consensus, header.Coinbase is always 0x0000...0000.
        // The actual beneficiary is the signer recovered from extraData.
        // We use a per-chain hardcoded address as the sequencer/beneficiary.
        let chain_id = args.chain_id;
        let beneficiary = beneficiary_by_chain_id(chain_id);
        let tx_count = block.transactions.len();

        let mut morph_block = block
            .into_consensus_block()
            .map_header(|header| header.into_consensus())
            .map_transactions(|tx| tx.into_inner());
        // Morph's Clique-style RPC header may expose a zero coinbase. Execution must use the
        // configured sequencer address, matching the pre-reth executor path on main.
        morph_block.header.inner.beneficiary = beneficiary;

        Ok(Self {
            morph_block,
            chain_id,
            beneficiary,
            prev_block_number: parent.number(),
            // Same rationale as `post_state_root`: header state_root is the MPT root.
            prev_state_root: parent.state_root(),
            post_state_root,
            tx_count,
            block_num,
        })
    }

    async fn execute(
        self,
        source: InputSource,
        provider: &DynProvider,
    ) -> Result<HostExecutorOutput, anyhow::Error> {
        match source {
            InputSource::Basic => HostExecutor::execute_with_basic_rpc(self, provider).await,
            InputSource::ExecutionWitness => {
                HostExecutor::execute_with_witness(self, provider).await
            }
        }
    }
}

/// Fetches `block_number` with its transactions.
async fn fetch_block(
    block_number: u64,
    provider: &DynProvider,
) -> Result<MorphRpcBlock, anyhow::Error> {
    let block = query_morph_rpc_block(block_number, provider)
        .await
        .with_context(|| format!("query_block failed for block {block_number}"))?;
    ensure!(
        block.header.number() == block_number,
        "RPC returned the wrong block number for block {block_number}"
    );
    Ok(block)
}

/// Applies the executed `bundle_state` diff to `state` and bails if the resulting root does not
/// match `expected_state_root`. `label` distinguishes execution paths in the error message.
fn verify_post_state_root(
    mut state: SparseState,
    bundle_state: &BundleState,
    expected_state_root: B256,
    block_number: u64,
    label: &str,
) -> Result<(), anyhow::Error> {
    let computed_state_root = state.apply_bundle(bundle_state).with_context(|| {
        format!("failed to apply the state changes of block {block_number}{label}")
    })?;
    if computed_state_root != expected_state_root {
        bail!(
            "Mismatched state root after executing block {block_number}{label}: \
             expected {expected_state_root:?}, got {computed_state_root:?}"
        );
    }
    Ok(())
}

/// The hashes of the contracts created by the block.
fn created_codes(bundle_state: &BundleState) -> Vec<B256> {
    bundle_state.contracts.keys().copied().collect()
}
