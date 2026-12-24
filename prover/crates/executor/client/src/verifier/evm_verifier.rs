use alloy_consensus::BlockHeader;
use alloy_primitives::B256;
use morph_primitives::{Block, MorphHeader};
use prover_executor_core::{MorphExecutor, chain_spec_by_chain_id, validate_block_pre_execution};
use prover_state::SparseState;
use prover_storage_witness::{CodeIndex, WitnessDb};

use crate::types::{batch::BatchInfo, error::ClientError, input::EvmInput};

// use Verifier;
pub struct EVMVerifier;

const MAX_L2_BASE_FEE: u64 = 10_000_000_000;

/// Gas limit bounds of the L2 consensus, mirroring go-ethereum `consensus/l2` and
/// `misc.VerifyGaslimit`, and morph-reth `morph-consensus`.
const MIN_GAS_LIMIT: u64 = morph_chainspec::MINIMUM_GAS_LIMIT;
const MAX_GAS_LIMIT: u64 = 0x7fff_ffff_ffff_ffff;
const GAS_LIMIT_BOUND_DIVISOR: u64 = 1024;

impl EVMVerifier {
    pub fn verify(input: EvmInput) -> Result<BatchInfo, ClientError> {
        // Edge case: nothing to execute.
        if input.blocks.is_empty() {
            return Err(ClientError::EmptyBatch);
        }
        // Verify block numbers are consecutive within the batch. State root continuity holds by
        // construction: every block is executed on the state computed by its predecessor.
        for window in input.blocks.windows(2) {
            validate_header_against_parent(&window[1].header, &window[0].header)?;
        }

        for block in &input.blocks {
            validate_header(&block.header)?;
        }

        // The DA commitments bind only the L1-only projection (`data_hash`) and the
        // L2-only projection (blob) of each block's transactions, never their
        // interleaving. Enforce the canonical order before execution so that one
        // committed batch admits exactly one transaction stream.
        // The header's next_l1_msg_index is not committed and does not affect execution.
        validate_batch_l1_message_order(&input.blocks)?;

        execute(input)
    }
}

fn validate_header(header: &MorphHeader) -> Result<(), ClientError> {
    // The blob does not commit mix_hash (PREVRANDAO) or difficulty (pre-Merge DIFFICULTY).
    // Morph L2 fixes both to zero, so the witness cannot choose the value of opcode 0x44.
    let block_num = header.number();
    let mix_hash = header.mix_hash().unwrap_or_default();
    if mix_hash != B256::ZERO {
        return Err(ClientError::InvalidHeaderMixHash { block_num, mix_hash });
    }
    let difficulty = header.difficulty();
    if !difficulty.is_zero() {
        return Err(ClientError::InvalidHeaderDifficulty { block_num, difficulty });
    }
    let base_fee = header.base_fee_per_gas().ok_or(ClientError::MissingHeaderBaseFee(block_num))?;
    if base_fee > MAX_L2_BASE_FEE {
        return Err(ClientError::InvalidHeaderBaseFee(MAX_L2_BASE_FEE, base_fee));
    }
    // The blob commits gas_limit, but nothing else bounds it. It sets both the block gas limit
    // and the transaction gas limit cap of the EVM, and empty blocks are not executed at all.
    let gas_limit = header.gas_limit();
    if !(MIN_GAS_LIMIT..=MAX_GAS_LIMIT).contains(&gas_limit) {
        return Err(ClientError::InvalidHeaderGasLimit {
            block_num,
            gas_limit,
            min: MIN_GAS_LIMIT,
            max: MAX_GAS_LIMIT,
        });
    }
    Ok(())
}

fn validate_header_against_parent(
    header: &MorphHeader,
    parent: &MorphHeader,
) -> Result<(), ClientError> {
    let current = header.number();
    let previous = parent.number();
    let expected =
        previous.checked_add(1).ok_or(ClientError::InvalidHeaderBlockNumber(previous, current))?;
    if current != expected {
        return Err(ClientError::InvalidHeaderBlockNumber(expected, current));
    }
    if header.timestamp() < parent.timestamp() {
        return Err(ClientError::InvalidBlockTimestamp(current));
    }
    // The gas limit may change by less than 1/1024 of the parent gas limit. The parent of the
    // first block belongs to the previous batch and is not available here.
    let gas_limit = header.gas_limit();
    let parent_gas_limit = parent.gas_limit();
    if gas_limit.abs_diff(parent_gas_limit) >= parent_gas_limit / GAS_LIMIT_BOUND_DIVISOR {
        return Err(ClientError::InvalidHeaderGasLimitChange {
            block_num: current,
            parent_gas_limit,
            gas_limit,
        });
    }
    Ok(())
}

/// Validates the L1 message ordering of a batch, mirroring the node's
/// `validateL1Messages` (node/core/l1_message.go):
///
/// - within a block, every L1 message precedes every L2 transaction (constraint 5);
/// - L1 message queue indices are strictly consecutive (constraint 3), here checked across the
///   whole batch, which `Rollup._commitBatch` already requires through `data_hash`.
///
/// Together with the per-block `num_l1_txs` in the blob's block context, this makes the
/// transaction stream of every block a function of the committed batch data.
fn validate_batch_l1_message_order<'a>(
    blocks: impl IntoIterator<Item = &'a Block>,
) -> Result<(), ClientError> {
    let mut expected_queue_index: Option<u64> = None;
    for block in blocks {
        let block_num = block.header.number();
        let mut l1_section_over = false;
        for (tx_index, tx) in block.body.transactions.iter().enumerate() {
            if !tx.is_l1_msg() {
                l1_section_over = true;
                continue;
            }
            if l1_section_over {
                return Err(ClientError::L1MessageAfterL2Tx { block_num, tx_index });
            }
            let queue_index =
                tx.queue_index().ok_or(ClientError::MalformedL1Message { block_num, tx_index })?;
            if let Some(expected) = expected_queue_index
                && queue_index != expected
            {
                return Err(ClientError::L1MessageNotConsecutive {
                    block_num,
                    expected,
                    actual: queue_index,
                });
            }
            expected_queue_index = Some(
                queue_index
                    .checked_add(1)
                    .ok_or(ClientError::MalformedL1Message { block_num, tx_index })?,
            );
        }
    }
    Ok(())
}

fn execute(input: EvmInput) -> Result<BatchInfo, ClientError> {
    let EvmInput { chain_id, prev_state_root, blocks, witness } = input;
    // The trie is rooted at the trusted public input, the witness only provides the nodes.
    let mut state = SparseState::new(prev_state_root, witness.state_nodes)?;
    let mut codes = CodeIndex::new(witness.codes);
    let chain_spec = chain_spec_by_chain_id(chain_id);

    for block in &blocks {
        execute_block(block, chain_id, &chain_spec, &mut state, &mut codes)?;
    }

    BatchInfo::from_blocks(chain_id, prev_state_root, &blocks, &state)
}

fn execute_block(
    block: &Block,
    chain_id: u64,
    chain_spec: &std::sync::Arc<morph_chainspec::MorphChainSpec>,
    state: &mut SparseState,
    codes: &mut CodeIndex,
) -> Result<(), ClientError> {
    validate_block_pre_execution(block, chain_spec)
        .map_err(|e| ClientError::BlockExecutionError(format!("{e:#}")))?;
    let block_num = block.header.number();

    // For empty blocks, EVM execution is skipped, but the post root is constrained to equal the
    // previous root.
    let computed_state_root = if block.body.transactions.is_empty() {
        state.state_root()
    } else {
        let db = WitnessDb::new(state, codes, chain_id, block_num);
        let bundle_state = MorphExecutor::new_ref(db, chain_spec.clone())
            .execute_block(block.clone())
            .map_err(|e| ClientError::BlockExecutionError(format!("{e:#}")))?;
        // Contracts deployed by this block were computed here and can be trusted.
        codes.extend(&bundle_state.contracts);
        state.apply_bundle(&bundle_state)?
    };
    if computed_state_root != block.state_root() {
        return Err(ClientError::MismatchedStateRoot {
            block_num,
            root_trace: block.state_root(),
            root_revm: computed_state_root,
        });
    }
    #[cfg(not(target_os = "zkvm"))]
    log::debug!(
        "success execute block_{block_num} in client, txns.len: {}",
        block.body.transactions.len()
    );

    Ok(())
}

#[cfg(test)]
mod tests {
    use alloy_consensus::{BlockBody, Sealed, Signed, TxLegacy};
    use alloy_primitives::{Signature, U256};
    use morph_primitives::{MorphTxEnvelope, TxL1Msg, TxMorph};
    use prover_executor_core::MAINNET_CHAIN_ID;
    use prover_state::{EMPTY_ROOT_HASH, StateWitness};

    use super::*;

    fn l1(queue_index: u64) -> MorphTxEnvelope {
        MorphTxEnvelope::L1Msg(Sealed::new(TxL1Msg { queue_index, ..Default::default() }))
    }

    /// A placeholder L2 transaction; the ordering checks only distinguish L1 messages from L2 txs.
    fn l2() -> MorphTxEnvelope {
        MorphTxEnvelope::Legacy(Signed::new_unchecked(
            TxLegacy::default(),
            Signature::test_signature(),
            B256::ZERO,
        ))
    }

    fn evm_input(chain_id: u64, prev_state_root: B256, blocks: Vec<Block>) -> EvmInput {
        EvmInput { chain_id, prev_state_root, blocks, witness: StateWitness::default() }
    }

    fn block(number: u64, transactions: Vec<MorphTxEnvelope>) -> Block {
        let mut header = MorphHeader::default();
        header.inner.number = number;
        header.inner.gas_limit = 30_000_000;
        Block { header, body: BlockBody { transactions, ..Default::default() } }
    }

    #[test]
    fn accepts_canonical_order() {
        let blocks = [
            block(1, vec![l1(0), l1(1), l2(), l2()]),
            block(2, vec![l2()]),
            block(3, vec![]),
            block(4, vec![l1(2)]),
            block(5, vec![l1(3), l2()]),
        ];
        validate_batch_l1_message_order(&blocks).unwrap();
    }

    #[test]
    fn rejects_l1_message_after_l2_tx() {
        for txs in [vec![l2(), l2(), l1(0), l1(1)], vec![l1(0), l2(), l1(1)], vec![l2(), l1(0)]] {
            let err = validate_batch_l1_message_order(&[block(7, txs)]).unwrap_err();
            assert!(matches!(err, ClientError::L1MessageAfterL2Tx { block_num: 7, .. }), "{err}");
        }
    }

    #[test]
    fn rejects_non_consecutive_queue_index() {
        let err = validate_batch_l1_message_order(&[block(1, vec![l1(0), l1(2)])]).unwrap_err();
        assert!(matches!(
            err,
            ClientError::L1MessageNotConsecutive { block_num: 1, expected: 1, actual: 2 }
        ));

        let err = validate_batch_l1_message_order(&[block(1, vec![l1(5)]), block(2, vec![l1(5)])])
            .unwrap_err();
        assert!(matches!(
            err,
            ClientError::L1MessageNotConsecutive { block_num: 2, expected: 6, actual: 5 }
        ));
    }

    #[test]
    fn validates_base_fee_range() {
        let mut b = block(9, vec![]);
        b.header.inner.base_fee_per_gas = Some(0);
        validate_header(&b.header).unwrap();

        b.header.inner.base_fee_per_gas = Some(MAX_L2_BASE_FEE);
        validate_header(&b.header).unwrap();

        b.header.inner.base_fee_per_gas = None;
        assert!(matches!(validate_header(&b.header), Err(ClientError::MissingHeaderBaseFee(9))));
    }

    #[test]
    fn rejects_excessive_base_fee_for_an_empty_block() {
        let mut b = block(9, vec![]);
        b.header.inner.state_root = EMPTY_ROOT_HASH;
        b.header.inner.base_fee_per_gas = Some(MAX_L2_BASE_FEE + 1);
        let input = evm_input(0, EMPTY_ROOT_HASH, vec![b]);

        let err = EVMVerifier::verify(input).unwrap_err();
        assert!(matches!(
            err,
            ClientError::InvalidHeaderBaseFee(MAX_L2_BASE_FEE, actual)
                if actual == MAX_L2_BASE_FEE + 1
        ));
    }

    #[test]
    fn rejects_morph_tx_before_emerald_in_pre_execution() {
        let tx = MorphTxEnvelope::Morph(Signed::new_unchecked(
            TxMorph { fee_token_id: 1, ..Default::default() },
            Signature::test_signature(),
            B256::ZERO,
        ));
        let mut current_block = block(1, vec![tx]);
        current_block.header.inner.base_fee_per_gas = Some(0);
        let input = evm_input(MAINNET_CHAIN_ID, EMPTY_ROOT_HASH, vec![current_block]);

        let err = EVMVerifier::verify(input).unwrap_err();
        assert!(
            matches!(
                &err,
                ClientError::BlockExecutionError(reason) if reason.contains("emerald fork not reached")
            ),
            "{err}"
        );
    }

    #[test]
    fn rejects_non_zero_mix_hash_and_difficulty() {
        let mut b = block(9, vec![]);
        b.header.inner.base_fee_per_gas = Some(0);
        validate_header(&b.header).unwrap();

        b.header.inner.mix_hash = B256::with_last_byte(1);
        let err = validate_header(&b.header).unwrap_err();
        assert!(matches!(err, ClientError::InvalidHeaderMixHash { block_num: 9, .. }));

        b.header.inner.mix_hash = B256::ZERO;
        b.header.inner.difficulty = U256::from(1);
        let err = validate_header(&b.header).unwrap_err();
        assert!(matches!(err, ClientError::InvalidHeaderDifficulty { block_num: 9, .. }));
    }

    #[test]
    fn validates_gas_limit_range() {
        let mut b = block(9, vec![]);
        b.header.inner.base_fee_per_gas = Some(0);
        for gas_limit in [MIN_GAS_LIMIT, 30_000_000, MAX_GAS_LIMIT] {
            b.header.inner.gas_limit = gas_limit;
            validate_header(&b.header).unwrap();
        }
        for gas_limit in [0, MIN_GAS_LIMIT - 1, MAX_GAS_LIMIT + 1, u64::MAX] {
            b.header.inner.gas_limit = gas_limit;
            let err = validate_header(&b.header).unwrap_err();
            assert!(
                matches!(err, ClientError::InvalidHeaderGasLimit { block_num: 9, gas_limit: g, .. } if g == gas_limit),
                "{err}"
            );
        }
    }

    #[test]
    fn rejects_zero_gas_limit_for_an_empty_block() {
        let mut b = block(9, vec![]);
        b.header.inner.state_root = EMPTY_ROOT_HASH;
        b.header.inner.base_fee_per_gas = Some(0);
        b.header.inner.gas_limit = 0;
        let err = EVMVerifier::verify(evm_input(0, EMPTY_ROOT_HASH, vec![b])).unwrap_err();
        assert!(matches!(err, ClientError::InvalidHeaderGasLimit { gas_limit: 0, .. }), "{err}");
    }

    #[test]
    fn validates_gas_limit_change_against_parent() {
        let parent_gas_limit = 30_000_000;
        // the change must be strictly less than parent / 1024
        let max_delta = parent_gas_limit / GAS_LIMIT_BOUND_DIVISOR - 1;
        let parent = block(1, vec![]);
        let mut b = block(2, vec![]);
        for gas_limit in
            [parent_gas_limit, parent_gas_limit + max_delta, parent_gas_limit - max_delta]
        {
            b.header.inner.gas_limit = gas_limit;
            validate_header_against_parent(&b.header, &parent.header).unwrap();
        }
        for gas_limit in
            [parent_gas_limit + max_delta + 1, parent_gas_limit - max_delta - 1, 0, u64::MAX]
        {
            b.header.inner.gas_limit = gas_limit;
            let err = validate_header_against_parent(&b.header, &parent.header).unwrap_err();
            assert!(
                matches!(
                    err,
                    ClientError::InvalidHeaderGasLimitChange { block_num: 2, gas_limit: g, .. }
                        if g == gas_limit
                ),
                "{err}"
            );
        }
    }

    #[test]
    fn rejects_gas_limit_jump_within_batch() {
        let mut blocks = vec![block(1, vec![]), block(2, vec![])];
        for b in &mut blocks {
            b.header.inner.state_root = EMPTY_ROOT_HASH;
            b.header.inner.base_fee_per_gas = Some(0);
        }
        blocks[1].header.inner.gas_limit = u64::MAX / 2;
        let err = EVMVerifier::verify(evm_input(0, EMPTY_ROOT_HASH, blocks)).unwrap_err();
        assert!(
            matches!(err, ClientError::InvalidHeaderGasLimitChange { block_num: 2, .. }),
            "{err}"
        );
    }

    fn testdata() -> Vec<(std::path::PathBuf, EvmInput)> {
        let dir = concat!(env!("CARGO_MANIFEST_DIR"), "/../../../testdata/block_inputs");
        let mut paths: Vec<_> = std::fs::read_dir(dir)
            .unwrap()
            .map(|entry| entry.unwrap().path())
            .filter(|path| path.extension().is_some_and(|ext| ext == "json"))
            .collect();
        paths.sort();
        assert!(!paths.is_empty());
        paths
            .into_iter()
            .map(|path| {
                let input = serde_json::from_reader(std::fs::File::open(&path).unwrap()).unwrap();
                (path, input)
            })
            .collect()
    }

    /// Real mainnet/devnet block inputs must still pass full verification.
    #[test]
    fn testdata_block_inputs_verify() {
        let mut num_l1_msgs = 0;
        for (path, input) in testdata() {
            num_l1_msgs += input
                .blocks
                .iter()
                .flat_map(|block| &block.body.transactions)
                .filter(|tx| tx.is_l1_msg())
                .count();
            EVMVerifier::verify(input).unwrap_or_else(|e| panic!("{}: {e}", path.display()));
        }
        assert!(num_l1_msgs > 0, "testdata should cover L1 messages");
    }

    /// Removing any single state node or code never changes the result: verification either fails
    /// or produces exactly the same batch info.
    #[test]
    fn testdata_missing_witness_never_changes_result() {
        let summary =
            |info: &BatchInfo| (info.post_state_root(), info.withdraw_root(), info.data_hash());
        for (path, input) in testdata() {
            let expected = summary(&EVMVerifier::verify(input.clone()).unwrap());
            let mut required = 0;
            // sample large witnesses to keep the test fast
            let step = input.witness.state_nodes.len().div_ceil(150);
            for i in (0..input.witness.state_nodes.len()).step_by(step) {
                let mut input = input.clone();
                input.witness.state_nodes.remove(i);
                match EVMVerifier::verify(input) {
                    Ok(info) => assert_eq!(summary(&info), expected, "{}", path.display()),
                    Err(_) => required += 1,
                }
            }
            assert!(required > 0, "{}", path.display());
            for i in 0..input.witness.codes.len() {
                let mut input = input.clone();
                input.witness.codes.remove(i);
                if let Ok(info) = EVMVerifier::verify(input) {
                    assert_eq!(summary(&info), expected, "{}", path.display());
                }
            }
        }
    }

    /// A tampered header state root is rejected.
    #[test]
    fn testdata_rejects_tampered_state_root() {
        let (_, mut input) = testdata().swap_remove(0);
        input.blocks[0].header.inner.state_root = B256::with_last_byte(1);
        assert!(matches!(EVMVerifier::verify(input), Err(ClientError::MismatchedStateRoot { .. })));
    }

    /// The witness must not be able to choose the pre-state root.
    #[test]
    fn testdata_rejects_wrong_prev_state_root() {
        let (_, mut input) = testdata().swap_remove(0);
        input.prev_state_root = B256::with_last_byte(1);
        assert!(EVMVerifier::verify(input).is_err());
    }
}
