use crate::abi::rollup_abi::{Rollup, RollupCalls};
use crate::metrics::METRICS;
use crate::util::read_env_var;
use crate::util::{self, read_parse_env};
use ethers::abi::FunctionExt;
use ethers::providers::{Http, Provider};
use ethers::signers::Wallet;
use ethers::types::Address;
use ethers::types::Bytes;
use ethers::{abi::AbiDecode, prelude::*};
use eyre::anyhow;
use remote_signer_client::SignerClient;
use serde::{Deserialize, Serialize};
use std::env::var;
use std::error::Error;
use std::str::FromStr;
use std::sync::Arc;
use std::time::Duration;
use tokio::time::{Instant, sleep, timeout};
use transaction::eip2718::TypedTransaction;

#[derive(Serialize)]
pub struct ProveRequest {
    pub batch_index: u64,
    pub start_block: u64,
    pub end_block: u64,
    pub rpc: String,
}

#[derive(Serialize, Deserialize, Debug)]
pub struct ProveResult {
    pub error_msg: String,
    pub error_code: String,
    pub proof_data: Vec<u8>,
    pub pi_data: Vec<u8>,
    pub batch_header: Vec<u8>,
}

mod task_status {
    pub const STARTED: &str = "Started";
    pub const PROVING: &str = "Proving";
    pub const PROVED: &str = "Proved";
}

type RollupType = Rollup<SignerMiddleware<Provider<Http>, LocalWallet>>;

const MAX_RETRY_TIMES: u8 = 2;
const EXT_SIGNER_PROBE_INTERVAL: Duration = Duration::from_secs(10 * 60);

#[derive(Clone)]
pub struct ChallengeHandler {
    l1_rollup: RollupType,
    l1_provider: Provider<Http>,
    l2_rpc: String,
    ext_signer: Option<SignerClient>,
}

impl ChallengeHandler {
    pub async fn prepare() -> Self {
        // Prepare parameter.
        let l1_rpc = var("HANDLER_L1_RPC").expect("Cannot detect L1_RPC env var");
        let l2_rpc = var("HANDLER_L2_RPC").expect("Cannot detect L2_RPC env var");
        let l1_rollup_address = var("HANDLER_L1_ROLLUP").expect("Cannot detect L1_ROLLUP env var");
        let _ = var("HANDLER_PROVER_RPC").expect("Cannot detect PROVER_RPC env var");

        let private_key = read_env_var(
            "CHALLENGE_HANDLER_PRIVATE_KEY",
            "0xac0974bec39a17e36ba4a6b4d238ff944bacb478cbed5efcae784d7bf4f2ff80".to_string(),
        );

        let l1_provider: Provider<Http> = Provider::<Http>::try_from(l1_rpc).expect("Cannot build l1 provider");
        let l1_signer = Arc::new(SignerMiddleware::new(
            l1_provider.clone(),
            Wallet::from_str(private_key.as_str())
                .expect("Cannot build wallet")
                .with_chain_id(l1_provider.get_chainid().await.expect("Cannot fetch chain_id").as_u64()),
        ));
        let l1_rollup: RollupType = Rollup::new(Address::from_str(l1_rollup_address.as_str()).unwrap(), l1_signer);

        let use_ext_sign: bool = read_env_var("HANDLER_EXTERNAL_SIGN", false);

        let ext_signer = if use_ext_sign {
            log::info!("Challenge handler will use remote signer");
            let handler_appid: String = read_parse_env("HANDLER_EXTERNAL_SIGN_APPID");
            // remote-signer-client expects an unwrapped Base64 PKCS#8 key and rejects CR/LF in the input.
            let privkey_pem = read_parse_env::<String>("SEQUENCER_EXTERNAL_SIGN_RSA_PRIV")
                .chars()
                .filter(|c| !c.is_ascii_whitespace())
                .collect::<String>();
            let sign_address: String = read_parse_env("HANDLER_EXTERNAL_SIGN_ADDRESS");
            let sign_chain: String = read_parse_env("HANDLER_EXTERNAL_SIGN_CHAIN");
            let sign_url: String = read_parse_env("HANDLER_EXTERNAL_SIGN_URL");
            Address::from_str(&sign_address).unwrap_or_else(|e| panic!("Invalid HANDLER_EXTERNAL_SIGN_ADDRESS: {}", e));
            let signer = SignerClient::new(&handler_appid, &privkey_pem, &sign_address, &sign_chain, &sign_url)
                .map_err(|e| anyhow!("Prepare SignerClient err: {:?}", e))
                .expect("Cannot build remote signer");
            Some(signer)
        } else {
            log::info!("Challenge handler will use local signer");
            None
        };

        Self {
            l1_rollup,
            l1_provider,
            l2_rpc,
            ext_signer,
        }
    }

    pub async fn handle_challenge(&self) -> Result<(), Box<dyn Error>> {
        self.handle_with_prover(self.l2_rpc.clone(), &self.l1_provider, &self.l1_rollup).await;
        Ok(())
    }
    async fn handle_with_prover(&self, l2_rpc: String, l1_provider: &Provider<Http>, l1_rollup: &RollupType) {
        let mut next_ext_signer_probe_at = Instant::now();

        loop {
            sleep(Duration::from_secs(30)).await;

            if self.ext_signer.is_some() && Instant::now() >= next_ext_signer_probe_at {
                // Schedule the next attempt before probing so failures are not retried every loop.
                next_ext_signer_probe_at = Instant::now() + EXT_SIGNER_PROBE_INTERVAL;
                if let Err(e) = self.probe_ext_signer(l1_rollup).await {
                    log::error!("ext-signer health check failed: {:#?}", e);
                    continue;
                }
            }

            // Step1. fetch latest blocknum.
            let latest = match l1_provider.get_block_number().await {
                Ok(bn) => bn,
                Err(e) => {
                    log::error!("L1 provider.get_block_number error: {:#?}", e);
                    continue;
                }
            };
            log::info!("Current L1 block number: {:#?}", latest);

            let wallet = if let Some(signer) = &self.ext_signer {
                Address::from_str(&signer.address).expect("remote signer address was validated during preparation")
            } else {
                self.l1_rollup.client().address()
            };
            // Record wallet balance.
            let balance = match l1_provider.get_balance(wallet, None).await {
                Ok(b) => b,
                Err(e) => {
                    log::error!("handler_wallet.get_balance error: {:#?}", e);
                    continue;
                }
            };
            METRICS.wallet_balance.set(ethers::utils::format_ether(balance).parse().unwrap_or(0.0));

            // Step2. detect challenge events from the past 3 days.
            let batch_index = match detect_challenge_event(latest, l1_rollup).await {
                Some(value) => value,
                None => {
                    METRICS.detected_batch_index.set(0i64);
                    continue;
                }
            };
            log::warn!("Challenge event detected, batch index is: {:#?}", batch_index);
            METRICS.detected_batch_index.set(batch_index as i64);

            // Step3. query challenged batch info.
            let (commit_tx_hash, parent_hash) = match query_batch_tx(latest, l1_rollup, batch_index).await {
                Some(value) => value,
                None => continue,
            };

            let mut batch_info = match batch_inspect(latest, l1_rollup, batch_index, commit_tx_hash).await {
                Some(mut b) => {
                    b.batch_index = batch_index;
                    b.parent_batch_hash = parent_hash.into();
                    b
                }
                None => continue,
            };

            let blocks_len = batch_info.end_block - batch_info.start_block + 1;
            log::info!(
                "batch info: batch index = {:#?}, blocks len = {:#?}, start_block = {:#?}, end_block = {:#?}",
                batch_info.batch_index,
                blocks_len,
                batch_info.start_block,
                batch_info.end_block,
            );
            METRICS.blocks_len.set(blocks_len as i64);

            if let Some(batch_proof) = query_proof(batch_index).await {
                if !batch_proof.proof_data.is_empty() {
                    log::info!("query proof and prove state: {:#?}", batch_index);
                    let batch_header = batch_info.fill_ext(batch_proof.batch_header.clone()).encode();
                    sleep(Duration::from_secs(300)).await;
                    self.prove_state(batch_index, batch_header, batch_proof, l1_rollup).await;
                    continue;
                }
            }

            // Step4. Make a call to the Prove server.
            let request = ProveRequest {
                batch_index,
                start_block: batch_info.start_block,
                end_block: batch_info.end_block,
                rpc: l2_rpc.to_owned(),
            };
            let rt = tokio::task::spawn_blocking(move || util::call_prover(serde_json::to_string(&request).unwrap(), "/prove_batch"))
                .await
                .unwrap();

            match rt {
                Some(info) => match info.as_str() {
                    task_status::STARTED => log::info!("successfully submitted prove task, waiting for proof to be generated"),
                    task_status::PROVING => log::info!("waiting for prev proof to be generated"),
                    task_status::PROVED => {
                        log::info!("proof already generated");
                        if let Some(batch_proof) = query_proof(batch_index).await {
                            if !batch_proof.proof_data.is_empty() {
                                log::info!("query proof and prove state: {:#?}", batch_index);
                                let batch_header = batch_info.fill_ext(batch_proof.batch_header.clone()).encode();
                                self.prove_state(batch_index, batch_header, batch_proof, l1_rollup).await;
                            }
                        }
                        continue;
                    }
                    _ => {
                        log::error!("submit prove task failed: {:#?}", info);
                        continue;
                    }
                },
                None => {
                    log::error!("submit prove task failed");
                    continue;
                }
            }

            // Step5. query proof and prove onchain state.
            let mut max_waiting_time: usize = 20 * 60;
            while max_waiting_time > 60 {
                sleep(Duration::from_secs(60)).await;
                max_waiting_time -= 60;
                match query_proof(batch_index).await {
                    Some(batch_proof) => {
                        log::debug!("query proof and prove state: {:#?}", batch_index);
                        if !batch_proof.proof_data.is_empty() {
                            let batch_header = batch_info.fill_ext(batch_proof.batch_header.clone()).encode();
                            self.prove_state(batch_index, batch_header, batch_proof, l1_rollup).await;
                            break;
                        }
                    }
                    None => {
                        log::error!("prover status unknown, resubmit task");
                        break;
                    }
                }
            }
        }
    }

    /// Probes ext-signer with a representative `l1_rollup.prove_state` transaction.
    /// The signed transaction is discarded and must never be broadcast.
    async fn probe_ext_signer(&self, l1_rollup: &RollupType) -> Result<(), Box<dyn Error>> {
        let Some(signer) = &self.ext_signer else {
            return Ok(());
        };

        // Match the encoded batch-header and Plonk-proof lengths used by real calls.
        // The placeholder contents are intentionally invalid because this tx is sign-only.
        let call = l1_rollup.prove_state(Bytes::from(vec![1u8; 257]), Bytes::from(vec![1u8; 864]));
        let method_sig = call.function.abi_signature();
        let mut tx = TypedTransaction::Eip1559(Eip1559TransactionRequest::new().data(call.calldata().unwrap_or_default()));
        tx.set_to(l1_rollup.address());
        tx.set_from(Address::from_str(&signer.address).map_err(|e| anyhow!("invalid signer address '{}': {}", signer.address, e))?);
        tx.set_chain_id(l1_rollup.client().signer().chain_id());

        log::info!("request ext-signer health check, method_sig: {}", method_sig);
        let signed_tx = timeout(Duration::from_secs(20), signer.sign_v1(&tx))
            .await
            .map_err(|_| anyhow!("remote signer timeout (20s), method_sig: {}", method_sig))??;
        log::info!("ext-signer health check succeeded, signed_tx_len: {}", signed_tx.len());
        Ok(())
    }

    async fn prove_state(&self, batch_index: u64, batch_header: Bytes, batch_proof: ProveResult, l1_rollup: &RollupType) -> bool {
        for _ in 0..MAX_RETRY_TIMES {
            sleep(Duration::from_secs(12)).await;
            log::info!("starting prove state onchain, batch index = {:#?}", batch_index);
            let proof = Bytes::from(batch_proof.proof_data.clone());

            let client: Arc<SignerMiddleware<Provider<Http>, LocalWallet>> = self.l1_rollup.client();
            let call = l1_rollup.prove_state(batch_header.clone(), proof);
            let method_sig = call.function.abi_signature();
            let result = send_transaction(
                self.l1_rollup.address(),
                call.calldata(),
                &client,
                &self.ext_signer,
                &self.l1_provider,
                &method_sig,
            )
            .await;
            if let Ok(tx_hash) = result {
                METRICS.verify_result.set(1);
                log::info!("prove_state success, batch_index: {:?}, tx_hash: {:#?}", batch_index, tx_hash);
                return true;
            }

            if let Err(e) = result {
                METRICS.verify_result.set(2);
                log::error!("send tx of prove_state error, batch_index: {:?}, err_msg: {:#?}", batch_index, e);
                continue;
            }
        }
        false
    }
}

/**
 * Query the plonk proof for the specified batch index.
 * Only return result when proof data exists, otherwise return None.
 */
async fn query_proof(batch_index: u64) -> Option<ProveResult> {
    // Make a call to the Prove server.
    let rt = tokio::task::spawn_blocking(move || util::call_prover(batch_index.to_string(), "/query_proof"))
        .await
        .unwrap();
    let rt_text = match rt {
        Some(info) => info,
        None => {
            log::error!("query proof failed");
            return None;
        }
    };

    let prove_result: ProveResult = match serde_json::from_str(rt_text.as_str()) {
        Ok(pr) => pr,
        Err(_) => {
            log::error!("deserialize prove_result failed, batch index = {:#?}", batch_index);
            return None;
        }
    };
    Some(prove_result)
}

async fn committed_hash(latest: U64, l1_rollup: &Rollup<impl Middleware>, index: u64) -> Option<H256> {
    match l1_rollup.committed_batches(index.into()).block(latest).call().await {
        Ok(hash) if hash != [0; 32] => Some(hash.into()),
        Ok(_) => {
            log::warn!("batch {index} is not committed at L1 block {latest}");
            None
        }
        Err(e) => {
            log::error!("failed to read committedBatches({index}) at L1 block {latest}: {e:?}");
            None
        }
    }
}

async fn query_batch_tx(latest: U64, l1_rollup: &Rollup<impl Middleware>, batch_index: u64) -> Option<(H256, H256)> {
    // Reverting a batch clears its hash but leaves the old successful commit in the logs.
    // Read both hashes and bound the log search at the same L1 height.
    let parent_index = batch_index.checked_sub(1)?;
    let current_hash = committed_hash(latest, l1_rollup, batch_index).await?;
    let tx_hash = query_tx_hash(latest, l1_rollup, batch_index, current_hash).await?;
    let parent_hash = committed_hash(latest, l1_rollup, parent_index).await?;
    Some((tx_hash, parent_hash))
}

async fn query_tx_hash(latest: U64, l1_rollup: &Rollup<impl Middleware>, batch_index: u64, batch_hash: H256) -> Option<H256> {
    let query_period: u64 = read_env_var("HANDLER_L1_LOGS_PERIOD", 7200 * 3);
    let start = latest.as_u64().saturating_sub(query_period).max(1);
    let index = H256::from_low_u64_be(batch_index);
    let l1_provider = l1_rollup.client();
    let filter = l1_rollup
        .commit_batch_filter()
        .filter
        .from_block(start)
        .to_block(latest)
        .topic1(index)
        .topic2(batch_hash)
        .address(l1_rollup.address());
    let mut logs = match l1_provider.get_logs(&filter).await {
        Ok(logs) => logs,
        Err(e) => {
            log::error!("l1_rollup.commit_batch.get_logs error: {:#?}", e);
            return None;
        }
    };
    // A recommit can even reproduce the same hash. Do not rely on RPC response order.
    logs.sort_by_key(|log| (log.block_number, log.transaction_index, log.log_index));
    for log in logs.into_iter().rev() {
        if log.removed == Some(true) || log.topics.get(1) != Some(&index) || log.topics.get(2) != Some(&batch_hash) {
            continue;
        }
        let Some(tx_hash) = log.transaction_hash else { continue };
        match l1_provider.get_transaction_receipt(tx_hash).await {
            Ok(Some(receipt)) if receipt.status == Some(1.into()) => return Some(tx_hash),
            Ok(_) => log::warn!("missing or failed commit receipt for batch {batch_index}: {tx_hash:?}"),
            Err(e) => {
                log::error!("failed to fetch commit receipt for {tx_hash:?}: {e:?}");
                return None;
            }
        }
    }
    log::error!("unable to find valid commit_batch log, batch index = {:?}", batch_index);

    None
}

async fn detect_challenge_event(latest: U64, l1_rollup: &Rollup<impl Middleware>) -> Option<u64> {
    let query_period: u64 = read_env_var("HANDLER_L1_LOGS_PERIOD", 7200 * 3);
    let start = latest.as_u64().saturating_sub(query_period).max(1);
    let filter = l1_rollup
        .challenge_state_filter()
        .filter
        .from_block(start)
        .to_block(latest)
        .address(l1_rollup.address());
    let mut logs: Vec<Log> = match l1_rollup.client().get_logs(&filter).await {
        Ok(logs) => logs,
        Err(e) => {
            log::error!("l1_rollup.challenge_state.get_logs error: {:#?}", e);
            return None;
        }
    };
    log::info!(
        "{:#?} batches have already been challenged, and been found in recent {:?} L1 blocks.",
        logs.len(),
        query_period
    );

    if logs.is_empty() {
        log::debug!("no challenge state logs, start blocknum = {:#?}, latest blocknum = {:#?}", start, latest);
        return None;
    }
    logs.sort_by(|a, b| a.block_number.unwrap().cmp(&b.block_number.unwrap()));

    for log in logs {
        let batch_index: u64 = log.topics[1].to_low_u64_be();
        let batch_in_challenge = match l1_rollup.batch_in_challenge(batch_index.into()).block(latest).call().await {
            Ok(x) => x,
            Err(e) => {
                log::info!("query l1_rollup.batch_in_challenge error, batch index = {:#?}, {:#?}", batch_index, e);
                return None;
            }
        };
        let is_batch_finalized = match l1_rollup.is_batch_finalized(batch_index.into()).block(latest).call().await {
            Ok(x) => x,
            Err(e) => {
                log::info!("query l1_rollup.is_batch_finalized error, batch index = {:#?}, {:#?}", batch_index, e);
                return None;
            }
        };
        if batch_in_challenge && !is_batch_finalized {
            return Some(batch_index);
        }
        log::debug!("batch status not in challenge or already finalized, batch index = {:#?}", batch_index);
    }
    log::info!("all batch's status not in challenge now");
    None
}

#[derive(Default, Clone)]
struct BatchInfo {
    version: u8,
    batch_index: u64,
    start_block: u64,
    end_block: u64,
    l1_message_popped: u64,
    total_l1_message_popped: u64,
    data_hash: [u8; 32],
    blob_hashes: Vec<[u8; 32]>,
    prev_state_root: [u8; 32],
    post_state_root: [u8; 32],
    withdrawal_root: [u8; 32],
    parent_batch_hash: [u8; 32],
}

async fn batch_inspect(latest: U64, l1_rollup: &Rollup<impl Middleware>, batch_index: u64, hash: TxHash) -> Option<BatchInfo> {
    let parent = l1_rollup.batch_data_store(batch_index.checked_sub(1)?.into()).block(latest);
    let prev_batch_last_bn = match parent.call().await {
        Ok(s) => u64::try_from(s.2).ok()?,
        Err(e) => {
            log::error!("l1_rollup.batch_data_store err: {:#?}", e);
            return None;
        }
    };
    let tx = match l1_rollup.client().get_transaction(hash).await {
        Ok(Some(tx)) => tx,
        Ok(None) => {
            log::error!("l1_provider.get_transaction is none");
            return None;
        }
        Err(e) => {
            log::error!("l1_provider.get_transaction err: {:#?}", e);
            return None;
        }
    };

    // All three entry points emit CommitBatch and carry the same BatchDataInput.
    let batch = match RollupCalls::decode(tx.input) {
        Ok(RollupCalls::CommitBatch(call)) => call.batch_data_input,
        Ok(RollupCalls::CommitState(call)) => call.batch_data_input,
        Ok(RollupCalls::CommitBatchWithProof(call)) => call.batch_data_input,
        _ => {
            log::error!("batch inspect: invalid commit calldata, tx_hash = {hash:?}");
            return None;
        }
    };
    if batch.last_block_number <= prev_batch_last_bn {
        log::error!("batch inspect: invalid block range for batch {batch_index}, tx_hash = {hash:?}");
        return None;
    }
    let prev_total = u64::from_be_bytes(batch.parent_batch_header.get(17..25)?.try_into().ok()?);
    let l1_message_popped = u64::from(batch.num_l1_messages);
    Some(BatchInfo {
        version: batch.version,
        prev_state_root: batch.prev_state_root,
        post_state_root: batch.post_state_root,
        withdrawal_root: batch.withdrawal_root,
        start_block: prev_batch_last_bn + 1,
        end_block: batch.last_block_number,
        l1_message_popped,
        total_l1_message_popped: prev_total.checked_add(l1_message_popped)?,
        ..Default::default()
    })
}

impl BatchInfo {
    fn fill_ext(&mut self, batch_header_ex: Vec<u8>) -> &Self {
        log::debug!("batch_header_ex len: {:#?}", batch_header_ex.len());

        self.data_hash = batch_header_ex.get(0..32).unwrap_or_default().try_into().unwrap_or_default();

        // All versions: single hash at [32..64] (aggregated for V2, versioned for V0/V1)
        let hash: [u8; 32] = batch_header_ex.get(32..64).unwrap_or_default().try_into().unwrap_or_default();
        self.blob_hashes = vec![hash];
        self
    }

    fn encode(&self) -> Bytes {
        let mut batch_header: Vec<u8> = vec![];
        batch_header.extend_from_slice(&self.version.to_be_bytes());
        batch_header.extend_from_slice(&self.batch_index.to_be_bytes());
        batch_header.extend_from_slice(&self.l1_message_popped.to_be_bytes());
        batch_header.extend_from_slice(&self.total_l1_message_popped.to_be_bytes());
        batch_header.extend_from_slice(&self.data_hash);
        // blob hash at offset 57 (same position for all versions; aggregated for V2)
        batch_header.extend_from_slice(self.blob_hashes.first().unwrap_or(&[0u8; 32]));
        batch_header.extend_from_slice(&self.prev_state_root);
        batch_header.extend_from_slice(&self.post_state_root);
        batch_header.extend_from_slice(&self.withdrawal_root);
        batch_header.extend_from_slice(&[0u8; 32]);
        batch_header.extend_from_slice(&self.parent_batch_hash);
        batch_header.extend_from_slice(&self.end_block.to_be_bytes());
        Bytes::from(batch_header)
    }
}

async fn send_transaction(
    contract: Address,
    calldata: Option<Bytes>,
    local_signer: &Arc<SignerMiddleware<Provider<Http>, LocalWallet>>,
    ext_signer: &Option<SignerClient>,
    l2_provider: &Provider<Http>,
    method_sig: &str,
) -> Result<H256, Box<dyn Error>> {
    let req = Eip1559TransactionRequest::new().data(calldata.unwrap_or_default());
    let mut tx = TypedTransaction::Eip1559(req);
    tx.set_to(contract);
    if let Some(signer) = ext_signer {
        let from = Address::from_str(&signer.address).map_err(|e| anyhow!("invalid signer address '{}': {}", signer.address, e))?;
        tx.set_from(from);
    } else {
        tx.set_from(local_signer.address());
    }
    local_signer.fill_transaction(&mut tx, None).await.map_err(|e| {
        let msg = contract_error(ContractError::<SignerMiddleware<Provider<Http>, LocalWallet>>::from_middleware_error(e));
        anyhow!("prove_state fill_transaction error: {:#?}", msg)
    })?;

    let signed_tx = sign_tx(tx, local_signer, ext_signer, method_sig)
        .await
        .map_err(|e| anyhow!("prove_state sign_tx error: {}", e))?;

    let pending_tx = l2_provider.send_raw_transaction(signed_tx).await.map_err(|e| {
        let msg = contract_error(ContractError::<Provider<Http>>::from(e));
        anyhow!("prove_state call contract error: {}", msg)
    })?;

    let tx_hash = pending_tx.tx_hash();

    let receipt = timeout(Duration::from_secs(120), pending_tx)
        .await
        .map_err(|_| anyhow!("prove_state check_receipt timeout (120s), tx_hash: {:#?}", tx_hash))?
        .map_err(|e| anyhow!(format!("prove_state check_receipt of {:#?} is error: {:#?}", tx_hash, e)))?
        .ok_or(anyhow!(format!("prove_state check_receipt is none, tx_hash: {:#?}", tx_hash)))?;

    if receipt.status == Some(1.into()) {
        Ok(tx_hash)
    } else {
        Err(anyhow!(format!("tx of prove_state failed, transaction_hash: {:#?}", receipt.transaction_hash)).into())
    }
}

async fn sign_tx(
    tx: TypedTransaction,
    local_signer: &Arc<SignerMiddleware<Provider<Http>, LocalWallet>>,
    ext_signer: &Option<SignerClient>,
    method_sig: &str,
) -> Result<Bytes, Box<dyn Error>> {
    if let Some(signer) = ext_signer {
        log::info!("request remote sign, method_sig: {}", method_sig);
        let signed_tx = timeout(Duration::from_secs(60), signer.sign_v1(&tx))
            .await
            .map_err(|_| anyhow!("remote signer timeout (60s), method_sig: {}", method_sig))??;
        Ok(signed_tx)
    } else {
        let signature = local_signer.signer().sign_transaction(&tx).await?;
        Ok(tx.rlp_signed(&signature))
    }
}

pub fn contract_error<M: Middleware>(e: ContractError<M>) -> String {
    let error_msg = if let Some(contract_err) = e.as_revert() {
        format!("contract error: {:?}", contract_err)
    } else {
        format!("error: {:?}", e)
    };
    error_msg
}

#[cfg(test)]
mod tests {
    use super::*;
    use crate::abi::rollup_abi::{BatchDataInput, ChallengeStateFilter, CommitBatchFilter};
    use ethers::abi::AbiEncode;

    fn commit_log(hash: H256, block: u64, index: u64, tx: u64) -> Log {
        Log {
            topics: vec![CommitBatchFilter::signature(), H256::from_low_u64_be(7), hash],
            block_number: Some(block.into()),
            transaction_index: Some(index.into()),
            transaction_hash: Some(H256::from_low_u64_be(tx)),
            ..Default::default()
        }
    }

    fn receipt(tx: u64, status: u64) -> TransactionReceipt {
        TransactionReceipt {
            transaction_hash: H256::from_low_u64_be(tx),
            status: Some(status.into()),
            ..Default::default()
        }
    }

    #[tokio::test]
    async fn challenge_detection_does_not_read_past_the_commit_snapshot() {
        let (provider, mock) = Provider::mocked();
        let rollup = Rollup::new(Address::zero(), Arc::new(provider));
        let latest = U64::from(1);
        let log = Log {
            topics: vec![ChallengeStateFilter::signature(), H256::from_low_u64_be(7)],
            block_number: Some(latest),
            ..Default::default()
        };
        mock.push::<Bytes, _>(Bytes::from(false.encode())).unwrap();
        mock.push::<Bytes, _>(Bytes::from(true.encode())).unwrap();
        mock.push::<Vec<Log>, _>(vec![log]).unwrap();
        assert_eq!(detect_challenge_event(latest, &rollup).await, Some(7));

        let filter = rollup
            .challenge_state_filter()
            .filter
            .from_block(1u64)
            .to_block(latest)
            .address(rollup.address());
        mock.assert_request("eth_getLogs", [filter]).unwrap();
        mock.assert_request("eth_call", (rollup.batch_in_challenge(7.into()).tx, latest)).unwrap();
        mock.assert_request("eth_call", (rollup.is_batch_finalized(7.into()).tx, latest)).unwrap();
    }

    #[tokio::test]
    async fn selects_latest_successful_commit_for_the_current_batch_hash() {
        let (provider, mock) = Provider::mocked();
        let rollup = Rollup::new(Address::zero(), Arc::new(provider));
        let parent = H256::repeat_byte(6);
        let current = H256::repeat_byte(7);
        let stale = H256::repeat_byte(8);
        let logs = vec![
            commit_log(stale, 90, 0, 1),
            commit_log(current, 94, 0, 5),
            commit_log(current, 95, 2, 3),
            commit_log(current, 95, 1, 2),
            commit_log(stale, 96, 0, 4),
        ];
        // The mock returns RPC responses in reverse order.
        mock.push(parent).unwrap();
        mock.push(receipt(3, 1)).unwrap();
        mock.push::<Vec<Log>, _>(logs).unwrap();
        mock.push(current).unwrap();

        let result = query_batch_tx(100.into(), &rollup, 7).await;
        assert_eq!(result, Some((H256::from_low_u64_be(3), parent)));
        mock.assert_request("eth_call", (rollup.committed_batches(7.into()).tx, U64::from(100)))
            .unwrap();
    }

    #[tokio::test]
    async fn skips_removed_incomplete_and_failed_commits() {
        let (provider, mock) = Provider::mocked();
        let rollup = Rollup::new(Address::zero(), Arc::new(provider));
        let current = H256::repeat_byte(7);
        let logs = vec![
            Log {
                removed: Some(true),
                ..commit_log(current, 99, 0, 4)
            },
            Log {
                topics: vec![],
                ..commit_log(current, 98, 0, 3)
            },
            Log {
                transaction_hash: None,
                ..commit_log(current, 97, 0, 2)
            },
            commit_log(current, 96, 0, 1),
            commit_log(current, 95, 0, 5),
        ];
        mock.push(receipt(5, 1)).unwrap();
        mock.push(receipt(1, 0)).unwrap();
        mock.push::<Vec<Log>, _>(logs).unwrap();

        let tx = query_tx_hash(100.into(), &rollup, 7, current).await;
        assert_eq!(tx, Some(H256::from_low_u64_be(5)));
    }

    #[tokio::test]
    async fn inspects_all_commit_selectors() {
        let (provider, mock) = Provider::mocked();
        let rollup = Rollup::new(Address::zero(), Arc::new(provider));
        let mut header = vec![0; 257];
        header[17..25].copy_from_slice(&42u64.to_be_bytes());
        let batch = BatchDataInput {
            version: 2,
            parent_batch_header: header.into(),
            last_block_number: 107,
            num_l1_messages: 3,
            prev_state_root: [1; 32],
            post_state_root: [2; 32],
            withdrawal_root: [3; 32],
        };
        for call in [
            rollup.commit_batch(batch.clone()),
            rollup.commit_state(batch.clone()),
            rollup.commit_batch_with_proof(batch, vec![1].into(), vec![2].into()),
        ] {
            let input = call.calldata().unwrap();
            mock.push(Transaction { input, ..Default::default() }).unwrap();
            let store = (U256::zero(), U256::zero(), U256::from(100), Address::zero()).encode();
            mock.push::<Bytes, _>(Bytes::from(store)).unwrap();
            let info = batch_inspect(100.into(), &rollup, 7, H256::zero()).await.expect(&call.function.name);
            assert_eq!((info.version, info.start_block, info.end_block), (2, 101, 107));
            assert_eq!((info.l1_message_popped, info.total_l1_message_popped), (3, 45));
            assert_eq!(info.prev_state_root, [1; 32]);
            assert_eq!(info.post_state_root, [2; 32]);
            assert_eq!(info.withdrawal_root, [3; 32]);
        }
    }

    #[tokio::test]
    async fn rejects_invalid_batch_inputs() {
        let (provider, mock) = Provider::mocked();
        let rollup = Rollup::new(Address::zero(), Arc::new(provider));
        let short_header = BatchDataInput {
            last_block_number: 1,
            ..Default::default()
        };
        let invalid_range = BatchDataInput {
            parent_batch_header: vec![0; 257].into(),
            ..Default::default()
        };
        for call in [rollup.commit_batch(short_header), rollup.commit_state(invalid_range)] {
            let input = call.calldata().unwrap();
            mock.push(Transaction { input, ..Default::default() }).unwrap();
            mock.push::<Bytes, _>(Bytes::from(vec![0; 128])).unwrap();
            assert!(batch_inspect(100.into(), &rollup, 7, H256::zero()).await.is_none());
        }
    }
}
