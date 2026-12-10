//! Assembles the [`EvmInput`] of a batch from the per-block host executions.
use std::collections::{BTreeMap, BTreeSet};

use alloy_primitives::{B256, Bytes, keccak256};
use anyhow::{Context, bail, ensure};
use prover_executor_client::types::input::EvmInput;
use prover_state::{StateWitness, reachable_nodes};

use crate::utils::HostExecutorOutput;

/// Merges the witnesses of consecutive blocks into a single batch witness.
#[derive(Debug, Default)]
pub struct BatchWitnessBuilder {
    chain_id: Option<u64>,
    prev_state_root: Option<B256>,
    last_state_root: Option<B256>,
    blocks: Vec<morph_primitives::Block>,
    /// Deduplicated trie nodes by hash.
    nodes: BTreeMap<B256, Bytes>,
    /// Deduplicated codes by hash.
    codes: BTreeMap<B256, Bytes>,
    /// Contracts created by the blocks added so far.
    created: BTreeSet<B256>,
}

impl BatchWitnessBuilder {
    /// Creates an empty builder.
    pub fn new() -> Self {
        Self::default()
    }

    /// Adds nodes of the pre-state of the batch, e.g. the paths to slots read outside of block
    /// execution.
    pub fn add_pre_state_nodes(&mut self, nodes: impl IntoIterator<Item = Bytes>) {
        for node in nodes {
            self.nodes.entry(keccak256(&node)).or_insert(node);
        }
    }

    /// Adds the next block of the batch.
    pub fn push(&mut self, output: HostExecutorOutput) -> anyhow::Result<()> {
        match self.chain_id {
            None => self.chain_id = Some(output.chain_id),
            Some(chain_id) => ensure!(chain_id == output.chain_id, "chain id mismatch"),
        }
        if let Some(last) = self.last_state_root {
            ensure!(
                last == output.prev_state_root,
                "block {} does not continue the state of its predecessor",
                output.block.header.inner.number
            );
        }
        self.prev_state_root.get_or_insert(output.prev_state_root);
        self.last_state_root = Some(output.post_state_root);

        for node in output.nodes {
            self.nodes.entry(keccak256(&node)).or_insert(node);
        }
        for code in output.codes {
            let hash = keccak256(&code);
            // contracts created by an earlier block of the batch are computed by the guest
            if !self.created.contains(&hash) {
                self.codes.entry(hash).or_insert(code);
            }
        }
        self.created.extend(output.created_codes);
        self.blocks.push(output.block);
        Ok(())
    }

    /// Returns the batch input, keeping only the nodes reachable from the pre-state root.
    ///
    /// Nodes created by earlier blocks of the batch are part of the witnesses of later blocks but
    /// cannot be reached from the pre-state root; the guest recomputes them.
    pub fn build(self) -> anyhow::Result<EvmInput> {
        let (Some(chain_id), Some(prev_state_root)) = (self.chain_id, self.prev_state_root) else {
            bail!("empty batch");
        };
        let total = self.nodes.len();
        let state_nodes = reachable_nodes(prev_state_root, self.nodes.into_values());
        log::info!(
            "batch witness: {} of {total} state nodes reachable, {} codes",
            state_nodes.len(),
            self.codes.len()
        );
        Ok(EvmInput {
            chain_id,
            prev_state_root,
            blocks: self.blocks,
            witness: StateWitness { state_nodes, codes: self.codes.into_values().collect() },
        })
    }
}

/// Builds the [`EvmInput`] of the consecutive blocks executed by the host.
///
/// `pre_state_nodes` are additional nodes of the pre-state of the batch, see
/// [`BatchWitnessBuilder::add_pre_state_nodes`].
pub fn assemble_evm_input(
    pre_state_nodes: impl IntoIterator<Item = Bytes>,
    outputs: impl IntoIterator<Item = HostExecutorOutput>,
) -> anyhow::Result<EvmInput> {
    let mut builder = BatchWitnessBuilder::new();
    builder.add_pre_state_nodes(pre_state_nodes);
    for output in outputs {
        builder.push(output).context("failed to add block to batch witness")?;
    }
    builder.build()
}
