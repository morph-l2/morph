use alloy_primitives::{B256, Bytes};
use morph_primitives::Block;
use prover_state::StateWitness;
use serde::{Deserialize, Serialize};

/// A blob with its KZG commitment and proof.
#[derive(Clone, Debug, Default, PartialEq, Eq, Serialize, Deserialize)]
pub struct BlobInfo {
    pub blob_data: Bytes,
    pub commitment: Bytes,
    pub proof: Bytes,
}

/// The input of the batch verifier.
#[derive(Debug, Clone, PartialEq, Eq, Serialize, Deserialize)]
pub struct ExecutorInput {
    pub evm: EvmInput,
    pub blob_infos: Vec<BlobInfo>,
}

/// The EVM part of the input, without DA data.
#[derive(Debug, Clone, PartialEq, Eq, Serialize, Deserialize)]
pub struct EvmInput {
    pub chain_id: u64,
    /// The state root before the first block. A public input, constrained on chain to the
    /// `post_state_root` of the previous batch.
    pub prev_state_root: B256,
    /// The blocks of the batch. RLP encoded byte strings in binary formats.
    #[serde(with = "rlp_codec")]
    pub blocks: Vec<Block>,
    /// The untrusted state of the whole batch.
    pub witness: StateWitness,
}

/// Serializes blocks as RLP byte strings in binary formats and structurally in human-readable
/// ones (e.g. the JSON testdata).
pub mod rlp_codec {
    use alloy_primitives::Bytes;
    use morph_primitives::Block;
    use serde::{Deserialize, Deserializer, Serialize, Serializer, de::Error};

    pub fn serialize<S: Serializer>(blocks: &[Block], serializer: S) -> Result<S::Ok, S::Error> {
        if serializer.is_human_readable() {
            blocks.serialize(serializer)
        } else {
            let encoded: Vec<Bytes> =
                blocks.iter().map(|block| alloy_rlp::encode(block).into()).collect();
            encoded.serialize(serializer)
        }
    }

    pub fn deserialize<'de, D: Deserializer<'de>>(deserializer: D) -> Result<Vec<Block>, D::Error> {
        if deserializer.is_human_readable() {
            Vec::<Block>::deserialize(deserializer)
        } else {
            Vec::<Bytes>::deserialize(deserializer)?
                .iter()
                .map(|rlp| alloy_rlp::decode_exact(rlp).map_err(D::Error::custom))
                .collect()
        }
    }
}

#[cfg(test)]
mod tests {
    use serde::{Serialize, de::DeserializeOwned};

    use super::*;

    fn testdata() -> EvmInput {
        let path = concat!(
            env!("CARGO_MANIFEST_DIR"),
            "/../../../testdata/block_inputs/mainnet_25215.json"
        );
        serde_json::from_reader(std::fs::File::open(path).unwrap()).unwrap()
    }

    fn input() -> ExecutorInput {
        let blob = |n: u8| BlobInfo {
            blob_data: Bytes::from(vec![n; 131072]),
            commitment: Bytes::from(vec![n; 48]),
            proof: Bytes::from(vec![n + 1; 48]),
        };
        ExecutorInput { evm: testdata(), blob_infos: vec![blob(1), blob(2)] }
    }

    /// Encodes `value` twice, checking that the encoding is deterministic and round-trips.
    fn roundtrip<T: Serialize + DeserializeOwned + PartialEq + core::fmt::Debug>(
        value: &T,
        encode: impl Fn(&T) -> Vec<u8>,
        decode: impl Fn(&[u8]) -> T,
    ) -> usize {
        let encoded = encode(value);
        assert_eq!(encode(value), encoded);
        let decoded = decode(&encoded);
        assert_eq!(&decoded, value);
        assert_eq!(encode(&decoded), encoded);
        encoded.len()
    }

    fn roundtrip_all<T: Serialize + DeserializeOwned + PartialEq + core::fmt::Debug>(
        value: &T,
    ) -> [usize; 3] {
        [
            roundtrip(
                value,
                |v| serde_json::to_vec(v).unwrap(),
                |b| serde_json::from_slice(b).unwrap(),
            ),
            roundtrip(
                value,
                |v| bincode::serialize(v).unwrap(),
                |b| bincode::deserialize(b).unwrap(),
            ),
            roundtrip(
                value,
                |v| minicbor_serde::to_vec(v).unwrap(),
                |b| minicbor_serde::from_slice(b).unwrap(),
            ),
        ]
    }

    /// All input types round-trip in JSON, bincode 1.x and CBOR.
    #[test]
    fn inputs_roundtrip_in_json_bincode_and_cbor() {
        let input = input();
        roundtrip_all(&input);
        roundtrip_all(&input.evm);
        roundtrip_all(&input.evm.witness);
        roundtrip_all(&input.blob_infos[0]);
    }

    /// In binary formats byte strings are encoded as such, i.e. with constant overhead.
    #[test]
    fn binary_formats_encode_bytes_compactly() {
        let blob = &input().blob_infos[0];
        let raw = blob.blob_data.len() + blob.commitment.len() + blob.proof.len();
        let [json, bincode, cbor] = roundtrip_all(blob);
        assert!(json > 2 * raw, "json {json}");
        assert!(bincode <= raw + 3 * 8, "bincode {bincode}");
        assert!(cbor <= raw + 64, "cbor {cbor}");

        let witness = &testdata().witness;
        let raw: usize =
            witness.state_nodes.iter().chain(&witness.codes).map(|b| b.len()).sum::<usize>();
        let items = witness.state_nodes.len() + witness.codes.len();
        let [_, bincode, cbor] = roundtrip_all(witness);
        assert!(bincode <= raw + 8 * (items + 2), "bincode {bincode}");
        assert!(cbor <= raw + 5 * (items + 2) + 32, "cbor {cbor}");
    }

    /// Blocks are RLP byte strings in binary formats.
    #[test]
    fn blocks_are_rlp_in_binary_formats() {
        let evm = testdata();
        let rlp: Vec<Bytes> = evm.blocks.iter().map(|b| alloy_rlp::encode(b).into()).collect();
        assert_eq!(
            bincode::serialize(&evm.blocks.len()).unwrap(),
            bincode::serialize(&rlp.len()).unwrap()
        );
        let encoded = bincode::serialize(&evm).unwrap();
        let expected_prefix = [
            bincode::serialize(&evm.chain_id).unwrap(),
            bincode::serialize(&evm.prev_state_root).unwrap(),
            bincode::serialize(&rlp).unwrap(),
        ]
        .concat();
        assert!(encoded.starts_with(&expected_prefix));
    }
}
