use ethers::{
    prelude::*,
    utils::{hex, rlp},
};
use eyre::anyhow;
use serde::{Deserialize, Serialize};
use std::collections::HashMap;

use super::{
    blob::{decompress_batch, kzg_to_versioned_hash, Blob},
    error::ScalarError,
    typed_tx::TypedTransaction,
    MAX_BLOB_TX_PAYLOAD_SIZE,
};

/// Compute the EIP-4844 versioned hash of a blob: the beacon blobs endpoint
/// serves no commitment, so it is derived from the blob itself. This binds the
/// blob bytes to the hash, a stronger check than trusting a served commitment.
pub(super) fn blob_versioned_hash(blob: &[u8]) -> Result<H256, ScalarError> {
    let kzg_blob = c_kzg::Blob::from_bytes(blob)
        .map_err(|e| ScalarError::CalculateError(anyhow!("invalid blob: {:?}", e)))?;
    let commitment =
        c_kzg::KzgCommitment::blob_to_kzg_commitment(&kzg_blob, c_kzg::ethereum_kzg_settings())
            .map_err(|e| {
                ScalarError::CalculateError(anyhow!("failed to compute kzg commitment: {:?}", e))
            })?;
    Ok(kzg_to_versioned_hash(commitment.as_slice()))
}

/// Extract the full batch data from multiple blobs.
/// All blobs belong to the same batch: the batch is compressed as a whole, split into
/// multiple segments (each at most 4096 * 31 bytes), and then encoded into BLS12-381
/// field elements stored in the blobs.
/// This function remains compatible with the single-blob case.
///
/// `blobs` is the hex-encoded data served by the beacon blobs endpoint. Blobs are
/// matched to `indexed_hashes` by their recomputed versioned hash, so the result
/// does not depend on the order or count the beacon returned (e.g. a node that
/// ignores the versioned_hashes filter, or blobs of another fork at the slot).
pub(super) fn extract_tx_payload(
    indexed_hashes: Vec<IndexedBlobHash>,
    blobs: &[Option<String>],
) -> Result<Vec<u8>, ScalarError> {
    let num_blobs = indexed_hashes.len();

    let mut by_hash: HashMap<H256, Vec<u8>> = HashMap::with_capacity(blobs.len());
    for (i, encoded_blob) in blobs.iter().enumerate() {
        // A null entry or undecodable blob cannot match any hash; skip it and let the
        // missing-hash check below report the failure.
        let Some(encoded_blob) = encoded_blob else {
            log::warn!("beacon returned a null blob at position {}", i);
            continue;
        };
        let decoded_blob = match hex::decode(encoded_blob) {
            Ok(b) if b.len() == MAX_BLOB_TX_PAYLOAD_SIZE => b,
            Ok(b) => {
                log::warn!(
                    "beacon returned a blob of invalid length {} at position {}",
                    b.len(),
                    i
                );
                continue;
            }
            Err(e) => {
                log::warn!("failed to decode blob at position {}: {}", i, e);
                continue;
            }
        };
        match blob_versioned_hash(&decoded_blob) {
            Ok(hash) => {
                by_hash.insert(hash, decoded_blob);
            }
            Err(e) => log::warn!("failed to verify blob at position {}: {}", i, e),
        }
    }

    let mut combined_payload = Vec::<u8>::new();
    for i_h in indexed_hashes {
        let decoded_blob = by_hash.get(&i_h.hash).ok_or_else(|| {
            log::error!(
                "no blob in response matches versioned hash {:?} (index {})",
                i_h.hash,
                i_h.index
            );
            ScalarError::CalculateError(anyhow!(format!(
                "no blob in response matches versioned hash {:?} (index {})",
                i_h.hash, i_h.index
            )))
        })?;

        let blob_array: [u8; MAX_BLOB_TX_PAYLOAD_SIZE] =
            decoded_blob.as_slice().try_into().expect("length checked above");
        let blob_struct = Blob(blob_array);
        // Extract the raw payload segment by removing only the BLS12-381 encoding,
        // without zstd decompression.
        let payload_bytes = blob_struct.get_payload_bytes().map_err(|e| {
            ScalarError::CalculateError(anyhow!(format!(
                "Failed to get payload bytes from blob, blob_hash: {:?}, err: {}",
                i_h.hash, e
            )))
        })?;
        combined_payload.extend_from_slice(&payload_bytes);
    }

    // After concatenation, use detect_zstd_compressed to trim the valid compressed payload
    // (excluding trailing zero padding), then decompress the batch as a whole.
    let compressed_data =
        Blob::detect_zstd_compressed(combined_payload, num_blobs).map_err(|e| {
            ScalarError::CalculateError(anyhow!(format!(
                "Failed to detect zstd compressed data from combined blob payload: {}",
                e
            )))
        })?;
    decompress_batch(&compressed_data).map_err(|e| {
        ScalarError::CalculateError(anyhow!(format!(
            "Failed to decompress combined blob payload: {}",
            e
        )))
    })
}

pub fn extract_txn_count(origin_batch: &Vec<u8>, last_block_num: u64) -> Option<u64> {
    if origin_batch.is_empty() || origin_batch.len() < 8 {
        return None;
    }
    let first_block_num = u64::from_be_bytes(origin_batch[0..8].try_into().unwrap_or_default());
    let block_count = last_block_num - first_block_num + 1;
    if origin_batch.len() < 60 * block_count as usize {
        log::error!("invalid blob batch len");
        return None;
    }
    let mut txn_count_in_batch = 0u64;
    for i in 0..block_count as usize {
        let bys = &origin_batch[60 * i + 56..60 * i + 58];
        let num_txn = u16::from_be_bytes(bys.try_into().unwrap_or_default());

        let bys = &origin_batch[60 * i + 58..60 * i + 60];
        let num_l1_messages = u16::from_be_bytes(bys.try_into().unwrap_or_default());
        if num_txn < num_l1_messages {
            log::error!("total_txn_in_batch < l1_txn_in_batch");
            return None;
        }

        txn_count_in_batch += (num_txn - num_l1_messages) as u64;
    }

    Some(txn_count_in_batch)
}

#[derive(Debug, Serialize, Deserialize)]
struct BlockInfo {
    block_number: U256,
    timestamp: u64,
    base_fee: U256,
    gas_limit: u64,
    num_txs: u64,
}

#[derive(Debug, Clone)]
pub(super) struct IndexedBlobHash {
    pub(super) index: u64,
    pub(super) hash: H256,
}

pub(super) fn data_and_hashes_from_txs(
    txs: &[Transaction],
    target_tx: &Transaction,
) -> Vec<IndexedBlobHash> {
    let mut hashes = Vec::new();
    let mut blob_index = 0u64; // index of each blob in the block's blob sidecar

    for tx in txs {
        let tx_blob_versioned_hashes = tx
            .other
            .get_with("blobVersionedHashes", serde_json::from_value::<Vec<H256>>)
            .unwrap_or(Ok(Vec::<H256>::new()))
            .unwrap_or_default();

        // skip any non-batcher transactions
        if tx.hash != target_tx.hash {
            blob_index += tx_blob_versioned_hashes.len() as u64;
            continue;
        }

        for h in tx_blob_versioned_hashes {
            let idh = IndexedBlobHash { index: blob_index, hash: h };
            hashes.push(idh);
            blob_index += 1;
        }
    }
    hashes
}

#[allow(dead_code)]
pub(super) fn decode_transactions_from_blob(bs: &[u8]) -> Vec<TypedTransaction> {
    let mut txs_decoded: Vec<TypedTransaction> = Vec::new();

    let mut offset: usize = 0;
    while offset < bs.len() {
        if *bs.get(offset).unwrap() < 0xf7 {
            break;
        };
        let tx_len_size = *bs.get(offset).unwrap() as usize - 0xf7;

        let mut tx_len_bytes = [0u8; 4];
        tx_len_bytes[4 - tx_len_size..]
            .copy_from_slice(bs.get(offset + 1..offset + tx_len_size + 1).unwrap_or_default());

        let tx_len = u32::from_be_bytes(tx_len_bytes) as usize;

        let tx_bytes = bs[offset..offset + tx_len_size + tx_len + 1].to_vec();
        let tx_decoded: TypedTransaction = match rlp::decode(&tx_bytes) {
            Ok(tx) => tx,
            Err(e) => {
                log::error!("decode_transactions_from_blob error: {:?}", e);
                return vec![];
            }
        };
        txs_decoded.push(tx_decoded);
        offset += tx_len_size + tx_len + 1
    }
    txs_decoded
}

#[cfg(test)]
mod blob_tests {
    use super::*;
    use std::{fs, path::Path};

    fn load_blob_hex() -> String {
        let data = fs::read_to_string(Path::new("data/blob_with_zstd_batch.data")).unwrap();
        let data = data.trim();
        if data.starts_with("0x") {
            data.to_string()
        } else {
            format!("0x{}", data)
        }
    }

    fn zero_blob_hex() -> String {
        format!("0x{}", "00".repeat(MAX_BLOB_TX_PAYLOAD_SIZE))
    }

    fn hash_of(blob_hex: &str) -> H256 {
        blob_versioned_hash(&hex::decode(blob_hex).unwrap()).unwrap()
    }

    #[test]
    fn test_zero_blob_versioned_hash() {
        // The all-zero blob commits to the G1 point at infinity (0xc0 || 0^47).
        let mut infinity = [0u8; 48];
        infinity[0] = 0xc0;
        assert_eq!(hash_of(&zero_blob_hex()), kzg_to_versioned_hash(&infinity));
    }

    #[test]
    fn test_extract_tx_payload_matches_by_hash() {
        let blob = load_blob_hex();
        let hash = hash_of(&blob);
        let want = vec![IndexedBlobHash { index: 1, hash }];

        // A node that ignores the filter serves every blob of the block, in any order,
        // possibly with null or garbage entries; only the hash decides the match.
        let served = vec![
            Some(zero_blob_hex()),
            None,
            Some("0xzz".to_string()),
            Some("0x00".to_string()),
            Some(blob.clone()),
        ];
        let payload = extract_tx_payload(want.clone(), &served).unwrap();
        assert_eq!(payload.len(), 125091);
        assert_eq!(payload, extract_tx_payload(want, &[Some(blob)]).unwrap());
    }

    #[test]
    fn test_extract_tx_payload_rejects_blob_not_matching_hash() {
        // Right count, wrong bytes (corruption, or another fork's blob at the slot).
        let want = vec![IndexedBlobHash { index: 0, hash: hash_of(&load_blob_hex()) }];
        let err = extract_tx_payload(want, &[Some(zero_blob_hex())]).unwrap_err();
        assert!(err.to_string().contains("no blob in response matches versioned hash"));
    }

    #[test]
    fn test_extract_tx_payload_rejects_empty_and_null() {
        let want = vec![IndexedBlobHash { index: 0, hash: hash_of(&load_blob_hex()) }];
        assert!(extract_tx_payload(want.clone(), &[]).is_err());
        assert!(extract_tx_payload(want, &[None]).is_err());
    }

    #[test]
    fn test_blob_versioned_hash_rejects_non_canonical_field_element() {
        // 0xff.. exceeds the BLS12-381 modulus, so c-kzg must refuse it.
        let blob = vec![0xffu8; MAX_BLOB_TX_PAYLOAD_SIZE];
        assert!(blob_versioned_hash(&blob).is_err());
    }
}

#[tokio::test]
async fn test_decode_transactions_from_blob() {
    use ethers::{prelude::*, types::transaction::eip2718::TypedTransaction, utils::to_checksum};

    let wallet: LocalWallet =
        "0xac0974bec39a17e36ba4a6b4d238ff944bacb478cbed5efcae784d7bf4f2ff80".parse().unwrap();

    let addresses = vec![
        "0x4e6bA705D14b2237374cF3a308ec466cAb24cA6a",
        "0x0425266311AA5858625cD399EADBBfab183494f7",
        "0x1f68c776FBe7285eBe02111F0A982D1640b0a483",
    ];

    let txs: Vec<TypedTransaction> = addresses
        .iter()
        .map(|to| {
            let req = TransactionRequest::new()
                .to(*to)
                .value(1000000000000000000u64)
                .gas(21000)
                .chain_id(1u64);
            TypedTransaction::Legacy(req)
        })
        .collect();

    let mut txs_bytes: Vec<u8> = Vec::new();
    for tx in txs {
        let sig = wallet.sign_transaction(&tx).await.unwrap();
        txs_bytes.extend_from_slice(&tx.rlp_signed(&sig));
    }

    let txs_decoded: Vec<super::typed_tx::TypedTransaction> =
        decode_transactions_from_blob(txs_bytes.as_slice());

    for (tx, address_str) in txs_decoded.iter().zip(addresses) {
        if let super::typed_tx::TypedTransaction::Legacy(tr) = tx.clone() {
            let address_to = tr.to.unwrap();
            let to_tx = to_checksum(address_to.as_address().unwrap(), None);
            assert_eq!(to_tx.as_str(), address_str);
        };
    }
}
