use alloy_primitives::Bytes;
use alloy_provider::DynProvider;
use anyhow::Context;
use prover_executor_client::{EVMVerifier, types::input::ExecutorInput};
use prover_executor_host::{
    EvmInput, blob::get_blob_infos_from_blocks, execute::HostExecutor, utils::HostExecutorOutput,
    witness::assemble_evm_input,
};

/// Data-source strategy for building the [`EvmInput`].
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

/// Executes a single block on the host with the given source.
pub async fn execute_block(
    block_number: u64,
    provider: &DynProvider,
    source: InputSource,
) -> Result<HostExecutorOutput, anyhow::Error> {
    match source {
        InputSource::Basic => {
            HostExecutor::execute_block_with_basic_rpc(block_number, provider).await
        }
        InputSource::ExecutionWitness => {
            HostExecutor::execute_block_with_witness(block_number, provider).await
        }
    }
}

/// Executes the blocks `start_block..=end_block` and assembles the EVM input of the batch, which
/// is verified natively.
pub async fn execute_range(
    start_block: u64,
    end_block: u64,
    provider: &DynProvider,
    source: InputSource,
) -> Result<EvmInput, anyhow::Error> {
    let prev_block = start_block.checked_sub(1).context("start_block must be > 0")?;
    let force_included = HostExecutor::force_include_nodes(prev_block, provider).await?;
    execute_range_with(start_block, end_block, provider, source, force_included).await
}

/// Like [`execute_range`], with the force-included pre-state nodes already fetched at
/// `start_block - 1` (see [`HostExecutor::force_include_nodes`]).
pub async fn execute_range_with(
    start_block: u64,
    end_block: u64,
    provider: &DynProvider,
    source: InputSource,
    force_included: Vec<Bytes>,
) -> Result<EvmInput, anyhow::Error> {
    anyhow::ensure!(
        end_block >= start_block,
        "end_block ({end_block}) must be >= start_block ({start_block})"
    );
    let mut outputs = Vec::new();
    for block_number in start_block..=end_block {
        outputs.push(execute_block(block_number, provider, source).await?);
    }
    let input = assemble_evm_input(force_included, outputs)?;
    EVMVerifier::verify(input.clone())?;
    Ok(input)
}

/// Execute a single block using per-account `eth_getProof` (original RPC-DB path).
pub async fn execute_with_basic_rpc(
    block_number: u64,
    provider: &DynProvider,
) -> Result<EvmInput, anyhow::Error> {
    execute_range(block_number, block_number, provider, InputSource::Basic).await
}

/// Execute a single block using a single `debug_executionWitness` RPC call.
pub async fn execute_with_witness(
    block_number: u64,
    provider: &DynProvider,
) -> Result<EvmInput, anyhow::Error> {
    execute_range(block_number, block_number, provider, InputSource::ExecutionWitness).await
}

/// Execute a batch of blocks (inclusive).
pub async fn execute_batch(
    batch_index: u64,
    start_block: u64,
    end_block: u64,
    provider: &DynProvider,
    source: InputSource,
) -> Result<ExecutorInput, anyhow::Error> {
    log::info!(
        "Executing batch {}, blocks {} to {}, source = {:?}",
        batch_index,
        start_block,
        end_block,
        source,
    );
    let evm = execute_range(start_block, end_block, provider, source).await?;
    with_blob_infos(evm)
}

/// Adds the blobs committing to the blocks of `evm`.
pub fn with_blob_infos(evm: EvmInput) -> Result<ExecutorInput, anyhow::Error> {
    let blob_infos = get_blob_infos_from_blocks(&evm.blocks)?;
    Ok(ExecutorInput { evm, blob_infos })
}

/// Execute blocks continuously starting from `start_block`, one block at a time.
///
/// Note: In tests we bound the execution by `max_blocks` to avoid infinite loops.
pub async fn execute_continuous(start_block: u64, max_blocks: u64, provider: &DynProvider) {
    for offset in 0..max_blocks {
        let block_number = match start_block.checked_add(offset) {
            Some(n) => n,
            None => break,
        };
        execute_with_witness(block_number, provider).await.unwrap();
    }
}

#[cfg(test)]
mod tests {
    use alloy_provider::{Provider, ProviderBuilder};
    use prover_executor_host::EvmInput;
    use prover_utils::witness::{load_input, resolve_block_input_files};

    use crate::{
        execute::{InputSource, execute_continuous, execute_range, execute_with_basic_rpc},
        utils::command_args,
    };

    // cargo test -p morph-prove --lib -- execute::tests::test_execute --exact --nocapture -- --block-number 19997 --rpc http://127.0.0.1:9545
    #[test]
    fn test_execute() {
        env_logger::Builder::new().filter_level(log::LevelFilter::Info).format_target(false).init();

        let rt = tokio::runtime::Runtime::new().unwrap();
        let (block_number, rpc) = command_args::read_execute_args_from_argv();
        let provider = ProviderBuilder::new().connect_http(rpc.parse().unwrap()).erased();

        rt.block_on(execute_with_basic_rpc(block_number, &provider)).unwrap();
    }

    // cargo test -p morph-prove --lib -- execute::tests::test_execute_range --exact --nocapture -- --start-block 0x35 --end-block 0x36 --rpc http://127.0.0.1:9545
    #[test]
    fn test_execute_range() {
        env_logger::Builder::new().filter_level(log::LevelFilter::Info).format_target(false).init();

        let rt = tokio::runtime::Runtime::new().unwrap();
        let (start_block, end_block, rpc) = command_args::read_execute_range_args_from_argv();
        let provider = ProviderBuilder::new().connect_http(rpc.parse().unwrap()).erased();
        rt.block_on(execute_range(start_block, end_block, &provider, InputSource::Basic)).unwrap();
    }

    // Executes the range as one batch with both sources, optionally saving the witness input.
    // cargo test -p morph-prove --lib -- execute::tests::test_execute_batch_sources --exact --nocapture -- --start-block 0x35 --end-block 0x36 --rpc http://127.0.0.1:9545
    #[test]
    fn test_execute_batch_sources() {
        env_logger::Builder::new().filter_level(log::LevelFilter::Info).format_target(false).init();

        let rt = tokio::runtime::Runtime::new().unwrap();
        let (start_block, end_block, rpc) = command_args::read_execute_range_args_from_argv();
        let provider = ProviderBuilder::new().connect_http(rpc.parse().unwrap()).erased();
        run_batch_sources(&rt, &provider, start_block, end_block, None);
    }

    // Executes the next `--max-blocks` blocks after the current tip as one batch. Works with nodes
    // whose `eth_getProof` window only covers the tip: the force-included pre-state is fetched at
    // the tip before the batch blocks are produced.
    // cargo test -p morph-prove --lib -- execute::tests::test_execute_next_blocks --exact --nocapture -- --max-blocks 8 --rpc http://127.0.0.1:9545
    #[test]
    fn test_execute_next_blocks() {
        use prover_executor_host::execute::HostExecutor;

        env_logger::Builder::new().filter_level(log::LevelFilter::Info).format_target(false).init();

        let rt = tokio::runtime::Runtime::new().unwrap();
        let (_, max_blocks, rpc) = command_args::read_execute_continuous_args_from_argv();
        let provider = ProviderBuilder::new().connect_http(rpc.parse().unwrap()).erased();

        let (tip, force_included) = rt.block_on(async {
            for _ in 0..10 {
                let tip = provider.get_block_number().await.unwrap();
                match HostExecutor::force_include_nodes(tip, &provider).await {
                    Ok(nodes) => return (tip, nodes),
                    Err(e) => println!("tip {tip} moved: {e:#}"),
                }
            }
            panic!("failed to fetch the force-included state at the tip");
        });
        let (start_block, end_block) = (tip + 1, tip + max_blocks);
        rt.block_on(async {
            while provider.get_block_number().await.unwrap() < end_block {
                tokio::time::sleep(std::time::Duration::from_millis(500)).await;
            }
        });
        run_batch_sources(&rt, &provider, start_block, end_block, Some(force_included));
    }

    fn run_batch_sources(
        rt: &tokio::runtime::Runtime,
        provider: &alloy_provider::DynProvider,
        start_block: u64,
        end_block: u64,
        force_included: Option<Vec<alloy_primitives::Bytes>>,
    ) {
        use crate::execute::{execute_range_with, with_blob_infos};

        let execute = |source| {
            rt.block_on(async {
                match &force_included {
                    Some(nodes) => {
                        execute_range_with(start_block, end_block, provider, source, nodes.clone())
                            .await
                    }
                    None => execute_range(start_block, end_block, provider, source).await,
                }
            })
            .and_then(with_blob_infos)
        };

        println!("batch {start_block}..={end_block}");
        let witness = execute(InputSource::ExecutionWitness).unwrap();
        let witness_hash = prover_executor_client::verify(witness.clone()).unwrap();
        let txs: usize = witness.evm.blocks.iter().map(|b| b.body.transactions.len()).sum();
        println!(
            "witness: {} blocks, {txs} txs, {} state nodes, {} codes, {} bytes bincode, pi_hash = \
             {witness_hash}",
            witness.evm.blocks.len(),
            witness.evm.witness.state_nodes.len(),
            witness.evm.witness.codes.len(),
            {
                let mut stdin = sp1_sdk::SP1Stdin::new();
                stdin.write(&witness);
                stdin.buffer.iter().map(Vec::len).sum::<usize>()
            }
        );
        if let Ok(path) = std::env::var("SAVE_EVM_INPUT") {
            serde_json::to_writer(std::fs::File::create(&path).unwrap(), &witness.evm).unwrap();
            println!("saved evm input to {path}");
        }

        // The basic source is incomplete; it must either agree or fail.
        match execute(InputSource::Basic) {
            Ok(basic) => {
                let basic_hash = prover_executor_client::verify(basic).unwrap();
                println!("basic: pi_hash = {basic_hash}");
                assert_eq!(basic_hash, witness_hash);
            }
            Err(e) => println!("basic: failed: {e:#}"),
        }
    }

    // cargo test -p morph-prove --lib -- execute::tests::test_execute_continuous --exact --nocapture -- --start-block 0x35 --max-blocks 2 --rpc http://127.0.0.1:9545
    #[test]
    fn test_execute_continuous() {
        env_logger::Builder::new().filter_level(log::LevelFilter::Info).format_target(false).init();

        let rt = tokio::runtime::Runtime::new().unwrap();
        let (start_block, max_blocks, rpc) = command_args::read_execute_continuous_args_from_argv();
        let provider = ProviderBuilder::new().connect_http(rpc.parse().unwrap()).erased();
        rt.block_on(execute_continuous(start_block, max_blocks, &provider));
    }

    // Examples:
    //   cargo test -p morph-prove --lib -- execute::tests::test_execute_local_traces --exact --nocapture
    //   cargo test -p morph-prove --lib -- execute::tests::test_execute_local_traces --exact --nocapture -- --trace ../../testdata/block_inputs/mainnet_19720219.json
    //   cargo test -p morph-prove --lib -- execute::tests::test_execute_local_traces --exact --nocapture -- --trace ../../testdata/block_inputs
    #[test]
    fn test_execute_local_traces() {
        use prover_executor_client::EVMVerifier;
        env_logger::Builder::new()
            .filter_level(log::LevelFilter::Debug)
            .format_target(false)
            .init();

        let provided = command_args::read_execute_local_traces_paths_from_argv();
        let files = resolve_block_input_files(&provided);
        assert!(!files.is_empty(), "no trace files found");

        let mut failed = Vec::new();
        for file in files {
            let file_str = file.to_string_lossy();
            let input: EvmInput = load_input(&file_str);

            match EVMVerifier::verify(input) {
                Ok(info) => println!(
                    "execute_local_traces {file_str}: ok, post_state_root = {}, withdraw_root = {}",
                    info.post_state_root(),
                    info.withdraw_root()
                ),
                Err(e) => {
                    println!("execute_local_traces verify error for file {file_str}: {e:?}");
                    failed.push(file_str.into_owned());
                }
            }
        }
        assert!(failed.is_empty(), "failed traces: {failed:?}");
    }
}
