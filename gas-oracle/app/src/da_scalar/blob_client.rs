use super::error::*;
use ethers::{types::H256, utils::hex};
use eyre::anyhow;
use serde::Deserialize;

// blob_sidecars is deprecated and rejects every block from Gloas (Glamsterdam)
// onwards; blobs serves blocks of both eras.
const BLOBS_METHOD_PREFIX: &str = "/eth/v1/beacon/blobs/";

/// Response of the beacon blobs endpoint: bare hex-encoded blobs in block order.
/// The endpoint carries no index or KZG commitment, so callers must verify each
/// blob against its versioned hash themselves.
#[derive(Debug, Deserialize)]
struct GetBlobsResponse {
    data: Vec<Option<String>>,
}

pub struct BeaconNode {
    pub rpc_url: String,
}
impl BeaconNode {
    /// Fetch the blobs of `block_id` (a slot or block root) that match `hashes`.
    /// Some beacon nodes ignore the versioned_hashes filter and return every blob
    /// of the block, so the result may hold more blobs than requested.
    pub async fn query_blobs(
        &self,
        block_id: String,
        hashes: Vec<H256>,
    ) -> Result<Vec<Option<String>>, ScalarError> {
        let rpc_url = self.rpc_url.clone();

        tokio::task::spawn_blocking(move || Self::query_beacon_node(rpc_url, &block_id, &hashes))
            .await
            .expect("Tokio spawn blocking issue with query_blobs")
    }

    fn blobs_url(l1_beacon_rpc: &str, block_id: &str, hashes: &[H256]) -> String {
        let mut url =
            format!("{}{}{}", l1_beacon_rpc.trim_end_matches('/'), BLOBS_METHOD_PREFIX, block_id);
        let query: Vec<String> = hashes
            .iter()
            .map(|h| format!("versioned_hashes={}", hex::encode_prefixed(h)))
            .collect();
        if !query.is_empty() {
            url.push('?');
            url.push_str(&query.join("&"));
        }
        url
    }

    fn query_beacon_node(
        l1_beacon_rpc: String,
        block_id: &str,
        hashes: &[H256],
    ) -> Result<Vec<Option<String>>, ScalarError> {
        let url = Self::blobs_url(&l1_beacon_rpc, block_id, hashes);

        let response = reqwest::blocking::Client::new()
            .get(url)
            .header(
                reqwest::header::ACCEPT,
                reqwest::header::HeaderValue::from_static("application/json"),
            )
            .send()
            .map_err(|e| {
                ScalarError::BeaconNodeError(anyhow!(
                    "query beacon node error, block_id= {:#?}, error = {:#?}",
                    block_id,
                    e
                ))
            })?;

        let status = response.status();
        let body = response.text().map_err(|e| {
            ScalarError::BeaconNodeError(anyhow!(
                "fetch beacon node res_txt error, block_id= {:#?}, error = {:#?}",
                block_id,
                e
            ))
        })?;
        if !status.is_success() {
            return Err(ScalarError::BeaconNodeError(anyhow!(
                "beacon node returned {}, block_id= {:#?}, body = {}",
                status,
                block_id,
                body.chars().take(512).collect::<String>()
            )));
        }

        serde_json::from_str::<GetBlobsResponse>(&body).map(|resp| resp.data).map_err(|e| {
            ScalarError::BeaconNodeError(anyhow!(
                "deserialize response failed, block_id= {:#?}, error = {:#?}",
                block_id,
                e
            ))
        })
    }
}

#[cfg(test)]
mod tests {
    use super::*;
    use ethers::{prelude::*, utils::hex};
    use std::env::var;

    #[test]
    fn test_blobs_url() {
        let h1 = H256::repeat_byte(0x01);
        let h2 = H256::repeat_byte(0x02);
        assert_eq!(
            BeaconNode::blobs_url("http://beacon/", "123", &[h1, h2]),
            format!(
                "http://beacon/eth/v1/beacon/blobs/123?versioned_hashes={}&versioned_hashes={}",
                hex::encode_prefixed(h1),
                hex::encode_prefixed(h2)
            )
        );
        assert_eq!(
            BeaconNode::blobs_url("http://beacon", "head", &[]),
            "http://beacon/eth/v1/beacon/blobs/head"
        );
    }

    #[test]
    fn test_decode_blobs_response() {
        let resp: GetBlobsResponse = serde_json::from_str(
            r#"{"execution_optimistic":false,"finalized":true,"data":["0x00",null]}"#,
        )
        .unwrap();
        assert_eq!(resp.data, vec![Some("0x00".to_string()), None]);
    }

    /// Fetches the blobs of the block that includes the latest blob tx near
    /// `GAS_ORACLE_TEST_L1_BLOCK` (or the L1 head) and checks that every one
    /// verifies against the versioned hashes carried by its transactions.
    #[tokio::test]
    #[ignore]
    async fn test_query_beacon_node_blobs() {
        dotenv::dotenv().ok();

        let rpc_url = var("GAS_ORACLE_L1_BEACON_RPC").expect("GAS_ORACLE_L1_BEACON_RPC env emmpty");
        let l1_rpc = var("GAS_ORACLE_L1_RPC").expect("GAS_ORACLE_L1_RPC env empty");
        let l1_provider = Provider::<Http>::try_from(l1_rpc.clone()).unwrap();

        let mut blk_number = match var("GAS_ORACLE_TEST_L1_BLOCK") {
            Ok(n) => U64::from(n.parse::<u64>().unwrap()),
            Err(_) => l1_provider.get_block_number().await.unwrap() - 1,
        };
        // Walk back to the closest block with at least one blob tx.
        let (block, hashes) = loop {
            let block = l1_provider
                .get_block_with_txs(BlockNumber::Number(blk_number))
                .await
                .unwrap()
                .unwrap();
            let hashes: Vec<H256> = block
                .transactions
                .iter()
                .flat_map(|tx| {
                    tx.other
                        .get_with("blobVersionedHashes", serde_json::from_value::<Vec<H256>>)
                        .unwrap_or(Ok(Vec::new()))
                        .unwrap_or_default()
                })
                .collect();
            if !hashes.is_empty() {
                break (block, hashes);
            }
            blk_number -= U64::one();
        };
        let next = l1_provider
            .get_block(BlockNumber::Number(block.number.unwrap() + 1))
            .await
            .unwrap()
            .unwrap();
        let block_root = next.parent_beacon_block_root.unwrap();

        let beacon_node = BeaconNode { rpc_url };
        let blobs = beacon_node
            .query_blobs(hex::encode_prefixed(block_root), hashes.clone())
            .await
            .unwrap();
        assert!(blobs.len() >= hashes.len());

        // Every requested hash must be served by a blob that commits to it.
        let mut served = Vec::new();
        for blob in blobs.iter().flatten() {
            let bytes = hex::decode(blob).unwrap();
            served.push(super::super::calculate::blob_versioned_hash(&bytes).unwrap());
        }
        for h in hashes {
            assert!(served.contains(&h), "no blob verifies against {:?}", h);
        }
    }

    #[tokio::test]
    #[ignore]
    async fn test_get_blob_tx() {
        env_logger::Builder::from_env(env_logger::Env::default().default_filter_or("info")).init();
        dotenv::dotenv().ok();

        let l1_rpc = var("GAS_ORACLE_L1_RPC").expect("GAS_ORACLE_L1_RPC env empty");
        let l1_provider = Provider::<Http>::try_from(l1_rpc.clone()).unwrap();

        // blob tx
        let tx_hash = "0x0037beafe424df970b35eb7eb5fadb5f34c16159f6ec58818947444b10e43cdd"
            .parse::<H256>()
            .unwrap();
        let transaction = l1_provider.get_transaction(tx_hash).await.unwrap().unwrap();
        let tx_blob_versioned_hashes = transaction
            .other
            .get_with("blobVersionedHashes", serde_json::from_value::<Vec<H256>>)
            .unwrap_or(Ok(Vec::<H256>::new()))
            .unwrap_or_default();
        assert!(!tx_blob_versioned_hashes.is_empty());

        let receipt = l1_provider.get_transaction_receipt(tx_hash).await.unwrap().unwrap();
        let blob_gas_price = receipt
            .other
            .get_with("blobGasPrice", serde_json::from_value::<U256>)
            .unwrap_or(Ok(U256::zero()))
            .unwrap_or_default();
        assert!(!blob_gas_price.is_zero());

        // legacy tx
        let tx_hash = "0xd29de24c7447fb6bf4664586b5ee9c146d72e6bad74b2e9003ed5f7da80ccf51"
            .parse::<H256>()
            .unwrap();
        let transaction = l1_provider.get_transaction(tx_hash).await.unwrap().unwrap();
        let tx_blob_versioned_hashes = transaction
            .other
            .get_with("blobVersionedHashes", serde_json::from_value::<Vec<H256>>)
            .unwrap_or(Ok(Vec::<H256>::new()))
            .unwrap_or_default();
        assert!(tx_blob_versioned_hashes.is_empty());

        let receipt = l1_provider.get_transaction_receipt(tx_hash).await.unwrap().unwrap();
        let blob_gas_price = receipt
            .other
            .get_with("blobGasPrice", serde_json::from_value::<U256>)
            .unwrap_or(Ok(U256::zero()))
            .unwrap_or_default();
        assert!(blob_gas_price.is_zero());
    }
}
