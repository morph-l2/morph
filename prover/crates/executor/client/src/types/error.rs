use alloy_primitives::{Address, B256, FixedBytes, U256};
use prover_state::MptError;

#[derive(Debug, thiserror::Error)]
pub enum ClientError {
    #[error("Failed to verify raw blob: {0}")]
    VerifyRawError(#[source] anyhow::Error),
    #[error("Failed to recover senders from signatures")]
    SignatureRecoveryFailed,
    #[error("Block header state root error")]
    InvalidHeaderStateRoot,
    #[error(
        "root_after in trace doesn't match with root_after in revm: block number = {block_num} root_trace = {root_trace}, root_revm = {root_revm}"
    )]
    MismatchedStateRoot {
        block_num: u64,
        /// Root after in trace
        root_trace: B256,
        /// Root after in revm
        root_revm: B256,
    },
    #[error("unknown chain ID: {}", .0)]
    UnknownChainId(u64),
    #[error("Missing bytecode for account {}", .0)]
    MissingBytecode(Address),
    #[error("Invalid block number found in headers \n expected: {} found: {}", .0, .1)]
    InvalidHeaderBlockNumber(u64, u64),
    #[error("Invalid block timestamp for block: {}", .0)]
    InvalidBlockTimestamp(u64),
    #[error("Missing base fee in header: block number = {0}")]
    MissingHeaderBaseFee(u64),
    #[error("Invalid base fee found in header \n maximum: {} found: {}", .0, .1)]
    InvalidHeaderBaseFee(u64, u64),
    #[error(
        "Invalid gas limit in header: block number = {block_num}, gas limit = {gas_limit}, allowed range = [{min}, {max}]"
    )]
    InvalidHeaderGasLimit { block_num: u64, gas_limit: u64, min: u64, max: u64 },
    #[error(
        "Invalid gas limit change: block number = {block_num}, parent gas limit = {parent_gas_limit}, gas limit = {gas_limit}"
    )]
    InvalidHeaderGasLimitChange { block_num: u64, parent_gas_limit: u64, gas_limit: u64 },
    #[error("Invalid parent header found for block \n expected: {}, found: {}", .0, .1)]
    InvalidHeaderParentHash(FixedBytes<32>, FixedBytes<32>),
    #[error("Invalid mix hash in header: block number = {block_num}, mix hash = {mix_hash}")]
    InvalidHeaderMixHash { block_num: u64, mix_hash: B256 },
    #[error("Invalid difficulty in header: block number = {block_num}, difficulty = {difficulty}")]
    InvalidHeaderDifficulty { block_num: u64, difficulty: U256 },
    #[error(
        "L1 message follows an L2 transaction: block number = {block_num}, tx index = {tx_index}"
    )]
    L1MessageAfterL2Tx { block_num: u64, tx_index: usize },
    #[error(
        "L1 message queue index not consecutive: block number = {block_num}, expected = {expected}, actual = {actual}"
    )]
    L1MessageNotConsecutive { block_num: u64, expected: u64, actual: u64 },
    #[error("Malformed L1 message: block number = {block_num}, tx index = {tx_index}")]
    MalformedL1Message { block_num: u64, tx_index: usize },
    #[error("batch has {count} L1 messages, exceeding the data_hash limit of {}", u16::MAX)]
    BatchL1MessageCountOverflow { count: usize },
    #[error("Failed to validate post exectution state {}", 0)]
    PostExecutionError(String),
    #[error("Block Execution Failed: {}", .0)]
    BlockExecutionError(String),
    #[error("Mpt Error: {}", .0)]
    Mpt(#[from] MptError),
    #[error("empty batch: no blocks provided")]
    EmptyBatch,
}
