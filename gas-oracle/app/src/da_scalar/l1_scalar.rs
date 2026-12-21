use std::sync::Arc;

use eyre::anyhow;
use tokio::time::{sleep, Duration};

use super::{
    blob_client::BeaconNode,
    calculate::{data_and_hashes_from_txs, extract_tx_payload, extract_txn_count},
    error::ScalarError,
    MAX_BLOB_TX_PAYLOAD_SIZE,
};
use crate::{
    abi::{
        gas_price_oracle_abi::GasPriceOracle,
        rollup_abi::{CommitBatchCall, Rollup},
    },
    metrics::ORACLE_SERVICE_METRICS,
    signer::send_transaction,
};
use ethers::{abi::AbiDecode, prelude::*, utils::hex};
use remote_signer_client::SignerClient;

const PRECISION: u64 = 10u64.pow(9);
const MAX_COMMIT_SCALAR: u64 = 10u64.pow(9 + 6);
const MAX_BLOB_SCALAR: u64 = 10u64.pow(9 + 2);

// Main struct to manage overhead information
pub struct ScalarUpdater {
    l1_provider: Provider<Http>, // L1 provider for HTTP connections
    l2_provider: Provider<Http>,
    l2_oracle: GasPriceOracle<SignerMiddleware<Provider<Http>, LocalWallet>>, // L2 gasPrice Oracle
    ext_signer: Option<SignerClient>,
    l1_rollup: Rollup<Provider<Http>>, // Rollup object for L1
    beacon_node: BeaconNode,           // Beacon node for blockchain
    gas_threshold: u64,
    commit_scalar_buffer: u64,
    blob_scalar_buffer: u64,
    finalize_batch_gas_used: u64,
    txn_per_batch: u64,
}

impl ScalarUpdater {
    // Constructor to initialize an OverHead object
    #[allow(clippy::too_many_arguments)]
    pub fn new(
        l1_provider: Provider<Http>,
        l2_provider: Provider<Http>,
        l2_oracle: GasPriceOracle<SignerMiddleware<Provider<Http>, LocalWallet>>,
        ext_signer: Option<SignerClient>,
        l1_rollup: Rollup<Provider<Http>>,
        l1_beacon_rpc: String,
        gas_threshold: u64,
        commit_scalar_buffer: u64,
        blob_scalar_buffer: u64,
        finalize_batch_gas_used: u64,
        txn_per_batch: u64,
    ) -> Self {
        // Create beacon nodes with provided RPC URLs
        let beacon_node = BeaconNode { rpc_url: l1_beacon_rpc };

        // Return a new OverHead instance with initialized values
        Self {
            l1_provider,
            l2_provider,
            l2_oracle,
            ext_signer,
            l1_rollup,
            beacon_node,
            gas_threshold,
            commit_scalar_buffer,
            blob_scalar_buffer,
            finalize_batch_gas_used,
            txn_per_batch,
        }
    }

    /// Update commitScalar and blobScalar.
    /// Calculate the user's average cost of the latest rollup and set it to the GasPriceOrale
    /// contract on the L2 network.
    pub async fn update(&mut self) -> Result<(), ScalarError> {
        // Step1. fetch latest batches and calculate scalar.
        let latest = self.l1_provider.get_block_number().await.map_err(|e| {
            ScalarError::Error(anyhow!(format!(
                "overhead.l1_provider.get_block_number error: {:#?}",
                e
            )))
        })?;
        let start = if latest > U64::from(100) {
            latest - U64::from(100) //100
        } else {
            U64::from(1)
        };

        let (mut commit_scalar, mut blob_scalar) = match self.calculate_scalar(start.as_u64()).await
        {
            Ok(Some(scalar)) => scalar,
            Ok(None) => {
                return Ok(());
            }
            Err(e) => return Err(e),
        };

        // Step2. fetch current scalar on l2.
        let current_commit_scalar: U256 = self.l2_oracle.commit_scalar().await.map_err(|e| {
            ScalarError::Error(anyhow!(format!("query l2_oracle.commit_scalar error: {:#?}", e)))
        })?;

        let current_blob_scalar: U256 = self.l2_oracle.blob_scalar().await.map_err(|e| {
            ScalarError::Error(anyhow!(format!("query l2_oracle.blob_scalar error: {:#?}", e)))
        })?;

        log::info!("set_commit_or_blob_scalar, latest commit_scalar: {:?}, latest blob_scalar: {:?}, current_commit_scalar on l2 is: {:?}, current_blob_scalar on l2 is: {:?}", 
        commit_scalar, blob_scalar, current_commit_scalar.as_u64(), current_blob_scalar.as_u64());

        // Fine tune the actual value
        commit_scalar += self.commit_scalar_buffer;
        blob_scalar += self.blob_scalar_buffer;

        commit_scalar = commit_scalar.min(MAX_COMMIT_SCALAR);
        blob_scalar = blob_scalar.min(MAX_BLOB_SCALAR);

        ORACLE_SERVICE_METRICS.commit_scalar.set((commit_scalar / PRECISION) as i64);
        ORACLE_SERVICE_METRICS
            .blob_scalar
            .set((1000.0 * blob_scalar as f64 / PRECISION as f64).round() / 1000.0);

        // Step3. set on L2chain
        let client: Arc<SignerMiddleware<Provider<Http>, LocalWallet>> = self.l2_oracle.client();
        if self.check_threshold_reached(
            commit_scalar,
            current_commit_scalar.as_u64(),
            "commit_scalar",
        ) {
            // Update commit_scalar
            let call = self.l2_oracle.set_commit_scalar(U256::from(commit_scalar));
            let tx_hash = send_transaction(call, &client, &self.ext_signer, &self.l2_provider)
                .await
                .map_err(|e| {
                    ScalarError::Error(anyhow!(format!("set_commit_scalar error: {:#?}", e)))
                })?;
            log::info!("set_commit_scalar success, tx_hash: {:#?}", tx_hash);
        }

        if self.check_threshold_reached(blob_scalar, current_blob_scalar.as_u64(), "blob_scalar") {
            // Update blob_scalar
            let call = self.l2_oracle.set_blob_scalar(U256::from(blob_scalar));
            let tx_hash = send_transaction(call, &client, &self.ext_signer, &self.l2_provider)
                .await
                .map_err(|e| {
                    ScalarError::Error(anyhow!(format!("set_blob_scalar error: {:#?}", e)))
                })?;
            log::info!("set_blob_scalar success, tx_hash: {:#?}", tx_hash);
        }

        Ok(())
    }

    fn check_threshold_reached(&mut self, latest: u64, current: u64, state_var_name: &str) -> bool {
        let actual_change = latest.abs_diff(current);
        let expected_change = current * self.gas_threshold / 100;
        let need_update = actual_change > expected_change;
        log::info!(
            "update {}, actual_change: {:?}, expected_change: {:?}, need_update: {:?}",
            state_var_name,
            actual_change,
            expected_change,
            need_update
        );
        need_update
    }

    async fn calculate_scalar(&mut self, start: u64) -> Result<Option<(u64, u64)>, ScalarError> {
        let filter = self
            .l1_rollup
            .commit_batch_filter()
            .filter
            .from_block(start)
            .address(self.l1_rollup.address());

        let mut logs = self.l1_provider.get_logs(&filter).await.map_err(|e| {
            ScalarError::Error(anyhow!(format!("overhead.l1_provider.get_logs error: {:#?}", e)))
        })?;

        log::debug!("overhead.l1_provider.submit_batches.get_logs.len ={:#?}", logs.len());

        logs.retain(|x| x.transaction_hash.is_some() && x.block_number.is_some());
        if logs.is_empty() {
            log::warn!("rollup logs for the last 100 blocks of l1 is empty, skip update");
            return Ok(None);
        }

        let log = logs.iter().max_by_key(|log| log.block_number.unwrap()).ok_or_else(|| {
            ScalarError::Error(anyhow!(format!(
                "no submit batches logs, start blocknum ={:#?}",
                start
            )))
        })?;

        #[allow(clippy::manual_inspect)]
        let (commit_scalar, blob_scalar) = self
            .calculate_from_rollup(log.transaction_hash.unwrap(), log.block_number.unwrap())
            .await
            .map_err(|e| {
                log::info!(
                    "scalar is none, skip update, tx_hash ={:#?}",
                    log.transaction_hash.unwrap()
                );
                e
            })?;

        Ok(Some((commit_scalar, blob_scalar)))
    }

    async fn calculate_from_rollup(
        &mut self,
        tx_hash: TxHash,
        block_num: U64,
    ) -> Result<(u64, u64), ScalarError> {
        //Step1. get_data_from_blob
        let (l2_data_len, num_blobs, l2_txn) =
            self.get_data_from_blob(tx_hash, block_num).await.map_err(|e| {
                log::error!("get_data_from_blob error: {:#?}", e);
                e
            })?;

        let blob_tx_receipt = self
            .l1_provider
            .get_transaction_receipt(tx_hash)
            .await
            .map_err(|e| ScalarError::Error(anyhow!(format!("{:#?}", e))))?
            .ok_or_else(|| {
                ScalarError::Error(anyhow!(format!(
                    "l1 get transaction receipt return none, tx_hash= {:#?}",
                    tx_hash
                )))
            })?;

        // rollup_gas_used
        let rollup_gas_used = blob_tx_receipt.gas_used.unwrap_or_default();
        if rollup_gas_used.is_zero() {
            return Err(ScalarError::Error(anyhow!(format!(
                "blob tx calldata gas_used is none or 0, tx_hash = {:#?}",
                tx_hash
            ))));
        }

        //Step2. Calculate scalar
        let commit_scalar = (rollup_gas_used.as_u64() + self.finalize_batch_gas_used) * PRECISION /
            l2_txn.max(self.txn_per_batch);
        let blob_scalar = if l2_data_len > 0 {
            num_blobs.max(1) * MAX_BLOB_TX_PAYLOAD_SIZE as u64 * PRECISION / l2_data_len
        } else {
            MAX_BLOB_SCALAR
        };

        log::info!(
            "rollup_gas_used: {:?}, l2_txn: {:?}, l2_data_len:{:?}, commit_scalar: {:?}, blob_scalar: {:.4}",
            rollup_gas_used,
            l2_txn,
            l2_data_len,
            commit_scalar/PRECISION,
            blob_scalar as f64/PRECISION as f64,
        );

        // Set metric
        ORACLE_SERVICE_METRICS.txn_per_batch.set(l2_txn as f64);
        Ok((commit_scalar, blob_scalar))
    }

    async fn get_data_from_blob(
        &self,
        tx_hash: TxHash,
        block_num: U64,
    ) -> Result<(u64, u64, u64), ScalarError> {
        let blob_tx = self
            .l1_provider
            .get_transaction(tx_hash)
            .await
            .map_err(|e| ScalarError::Error(anyhow!(format!("{:#?}", e))))?
            .ok_or_else(|| {
                ScalarError::Error(anyhow!(format!(
                    "l1 get transaction return none, tx_hash: {:#?}",
                    tx_hash
                )))
            })?;

        let blob_block = self
            .l1_provider
            .get_block_with_txs(BlockNumber::Number(block_num))
            .await
            .map_err(|e| ScalarError::Error(anyhow!(format!("{:#?}", e))))?
            .ok_or_else(|| {
                ScalarError::Error(anyhow!(format!(
                    "l1 get block info return none, block_num: {:#?}",
                    block_num
                )))
            })?;

        let indexed_hashes = data_and_hashes_from_txs(&blob_block.transactions, &blob_tx);
        if indexed_hashes.is_empty() {
            log::info!("no blob in this batch, batch_tx_hash: {:#?}", tx_hash);
            return Ok((0, 0, 0));
        }

        // Waiting for the next L1 block to be produced.
        let next_block_num = block_num + 1;
        // Max delay 5 * 3 = 15 secs
        let mut retry_times = 5;
        let prev_beacon_root = loop {
            let blk_info = self.l1_provider.get_block(BlockNumber::Number(next_block_num)).await;
            if let Ok(Some(info)) = blk_info {
                if let Some(beacon_blk_root) = info.parent_beacon_block_root {
                    break beacon_blk_root;
                } else {
                    return Err(ScalarError::Error(anyhow!(format!(
                        "next block info's pre_beacon_root is none, block number: {:?}",
                        next_block_num
                    ))));
                }
            } else if retry_times > 0 {
                retry_times -= 1;
                sleep(Duration::from_secs(3)).await;

                log::info!(
                    "request next block info, retry times= {:?}, block number: {:?}",
                    retry_times,
                    next_block_num
                );
                continue;
            } else {
                return Err(ScalarError::Error(anyhow!(format!(
                    "maximum number of requests next block info reached: {:?}, block number:{:?}",
                    retry_times, next_block_num
                ))));
            }
        };

        // Parse last_block_num
        if blob_tx.input.is_empty() {
            log::warn!("batch inspect: tx.input is empty, tx_hash =  {:#?}", tx_hash);
            return Err(ScalarError::Error(anyhow!(format!("commitBatch tx.input empty"))));
        }
        let param = if let Ok(_param) = CommitBatchCall::decode(&blob_tx.input) {
            _param
        } else {
            log::error!("batch inspect: decode tx.input error, tx_hash =  {:#?}", tx_hash);
            return Err(ScalarError::Error(anyhow!(format!("decode commitBatch tx.input error",))));
        };
        let last_block_num: u64 = param.batch_data_input.last_block_number;

        let hashes: Vec<H256> = indexed_hashes.iter().map(|item| item.hash).collect();
        let blobs =
            self.beacon_node.query_blobs(hex::encode_prefixed(prev_beacon_root), hashes).await?;

        if blobs.len() < indexed_hashes.len() {
            return Err(ScalarError::Error(anyhow!(format!(
                "expected at least {} blobs but got {}, blk_num: {:?}, blk_root: {:?}",
                indexed_hashes.len(),
                blobs.len(),
                block_num,
                prev_beacon_root
            ))));
        }

        // All blobs belong to the same batch: the batch is compressed as a whole,
        // split into multiple segments across blobs, then reconstructed by concatenating
        // the segments, trimming the valid compressed payload, and decompressing once.
        // This also remains compatible with the single-blob case.
        let num_blobs = indexed_hashes.len() as u64;
        let origin_batch = extract_tx_payload(indexed_hashes, &blobs)?;

        let batch_size = origin_batch.len() as u64;
        let txn_count = extract_txn_count(&origin_batch, last_block_num).unwrap_or_default();

        Ok((batch_size, num_blobs, txn_count))
    }
}

#[cfg(test)]
mod tests {

    use super::*;
    use std::{env::var, str::FromStr, sync::Arc};

    #[tokio::test]
    #[ignore]
    async fn test_calculate_from_current_rollup() {
        env_logger::Builder::from_env(env_logger::Env::default().default_filter_or("info")).init();
        dotenv::dotenv().ok();

        let rollup_tx_hash = "0x87b09de64fd9c433226a0c683a3b3c1d1e8ab3fa24f3213fa63e2931f205f8d8"
            .parse::<H256>()
            .unwrap();
        let rollup_tx_block_num = U64::from(1489357);

        let l1_rpc = var("GAS_ORACLE_L1_RPC").expect("GAS_ORACLE_L1_RPC env empty");
        let l2_rpc = var("GAS_ORACLE_L2_RPC").expect("GAS_ORACLE_L2_RPC env empty");
        let gas_threshold = var("GAS_THRESHOLD").expect("GAS_THRESHOLD env empty").parse().unwrap();
        let l1_rollup_address =
            Address::from_str(&var("L1_ROLLUP").expect("L1_ROLLUP env empty")).unwrap();
        let l2_oracle_address =
            Address::from_str(&var("L2_GAS_PRICE_ORACLE").expect("L2_GAS_PRICE_ORACLE env empty"))
                .unwrap();
        let private_key =
            var("L2_GAS_ORACLE_PRIVATE_KEY").expect("L2_GAS_ORACLE_PRIVATE_KEY env empty");

        let l1_provider = Provider::<Http>::try_from(l1_rpc.clone()).unwrap();
        let l1_rollup_contract = Rollup::new(l1_rollup_address, Arc::new(l1_provider.clone()));

        let l2_provider = Provider::<Http>::try_from(l2_rpc).unwrap();
        let l2_signer = Arc::new(SignerMiddleware::new(
            l2_provider.clone(),
            Wallet::from_str(private_key.as_str())
                .unwrap()
                .with_chain_id(l2_provider.get_chainid().await.unwrap().as_u64()),
        ));

        let l2_oracle_contract = GasPriceOracle::new(l2_oracle_address, l2_signer);

        let ext_signer =
            SignerClient::new("appid", "privkey_pem", "address", "chain", "url").unwrap();
        let mut overhead: ScalarUpdater = ScalarUpdater::new(
            l1_provider,
            l2_provider,
            l2_oracle_contract,
            Some(ext_signer),
            l1_rollup_contract,
            var("GAS_ORACLE_L1_BEACON_RPC")
                .expect("Cannot detect GAS_ORACLE_L1_BEACON_RPC env empty")
                .parse()
                .expect("Cannot parse GAS_ORACLE_L1_BEACON_RPC env var empty"),
            gas_threshold,
            0u64,
            0u64,
            0u64,
            50u64,
        );

        let latest_overhead =
            overhead.calculate_from_rollup(rollup_tx_hash, rollup_tx_block_num).await;

        log::info!("latest_overhead: {:#?}", latest_overhead);
    }

    /// Runs the blob path (beacon blobs fetch, KZG verification, decompression)
    /// on the commitBatch tx `GAS_ORACLE_TEST_COMMIT_TX`. Needs only L1 and beacon
    /// endpoints; the L2 side is never contacted.
    #[tokio::test]
    #[ignore]
    async fn test_get_data_from_blob() {
        dotenv::dotenv().ok();

        let tx_hash = var("GAS_ORACLE_TEST_COMMIT_TX")
            .expect("GAS_ORACLE_TEST_COMMIT_TX env empty")
            .parse::<H256>()
            .unwrap();
        let l1_rpc = var("GAS_ORACLE_L1_RPC").expect("GAS_ORACLE_L1_RPC env empty");
        let beacon_rpc =
            var("GAS_ORACLE_L1_BEACON_RPC").expect("GAS_ORACLE_L1_BEACON_RPC env empty");

        let l1_provider = Provider::<Http>::try_from(l1_rpc).unwrap();
        let tx = l1_provider.get_transaction(tx_hash).await.unwrap().unwrap();
        let block_num = tx.block_number.unwrap();

        // Placeholders: get_data_from_blob does not use the L2 side or the Rollup contract.
        let l2_provider = Provider::<Http>::try_from("http://127.0.0.1:1").unwrap();
        let l2_signer = Arc::new(SignerMiddleware::new(
            l2_provider.clone(),
            LocalWallet::new(&mut rand::thread_rng()).with_chain_id(1u64),
        ));
        let updater = ScalarUpdater::new(
            l1_provider.clone(),
            l2_provider,
            GasPriceOracle::new(Address::zero(), l2_signer),
            None,
            Rollup::new(tx.to.unwrap(), Arc::new(l1_provider)),
            beacon_rpc,
            0,
            0,
            0,
            0,
            50,
        );

        let (batch_size, num_blobs, txn_count) =
            updater.get_data_from_blob(tx_hash, block_num).await.unwrap();
        println!("batch_size: {batch_size}, num_blobs: {num_blobs}, txn_count: {txn_count}");
        assert!(num_blobs > 0);
        assert!(batch_size > 0);
    }
}
