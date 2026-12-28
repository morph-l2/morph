//! Native mainnet traces for formal/check-rust.sh. No RPC or proving key is needed.
use std::{fs, io::Write, path::Path};

use alloy_consensus::{SignableTransaction, Signed, TxEip2930, transaction::SignerRecoverable};
use alloy_eips::{
    eip2718::{Decodable2718, Encodable2718},
    eip7702::Authorization,
};
use alloy_primitives::{Address, B256, Bytes, Signature, TxKind, U256, hex, keccak256};
use anyhow::{Context, Result, ensure};
use morph_evm::MorphEvmConfig;
use morph_primitives::{Block, MorphTxEnvelope as Tx, TxMorph};
use prover_executor_client::{
    BlobVerifier, EVMVerifier,
    types::input::{EvmInput, ExecutorInput},
    verify_batch,
};
use prover_executor_core::{
    MAINNET_CHAIN_ID, MorphExecutor, chain_spec_by_chain_id, validate_block_pre_execution,
};
use prover_executor_host::blob::get_blob_infos_from_blocks;
use prover_primitives::{
    predeployed::l2_to_l1_message::{WITHDRAW_ROOT_ADDRESS, WITHDRAW_ROOT_SLOT},
    types::blob::get_blob_data_from_blocks,
};
use prover_state::SparseState;
use prover_storage_witness::{CodeIndex, WitnessDb};
use reth_evm::ConfigureEvm;
use serde_json::{Value, json};
use sha2::{Digest, Sha256};

fn word(n: U256) -> String {
    hex::encode(n.to_be_bytes::<32>())
}

// Decode one envelope with trailing bytes. Check the exact boundary, signed
// bytes and sender after recovery, including the unsigned L1 sender field.
fn transaction(tx: &Tx) -> Result<Value> {
    let wire = tx.encoded_2718();
    ensure!(wire.len() == tx.encode_2718_len());
    let mut stream = wire.clone();
    stream.extend([0xc0, 0x01]);
    let mut cursor = stream.as_slice();
    let decoded = Tx::decode_2718(&mut cursor)?;
    ensure!(cursor == [0xc0, 0x01] && decoded.encoded_2718() == wire);
    ensure!(tx.recover_signer()? == decoded.recover_signer()?);
    let mut value = json!({"wire": hex::encode(&wire)});
    match tx {
        Tx::L1Msg(m) => {
            ensure!(wire == m.encoded_for_signing() && keccak256(&wire) == m.signature_hash());
            value["message"] = json!({
                "queue":m.queue_index, "gas":m.gas_limit, "target":hex::encode(m.to),
                "amount":word(m.value), "sender":hex::encode(m.sender), "input":hex::encode(&m.input),
                "hash":hex::encode(m.signature_hash())
            });
        }
        Tx::Morph(signed) => {
            let m = signed.tx();
            value["morph"] = json!({
                "version":m.version,"token":m.fee_token_id,"limit":word(m.fee_limit),
                "fee":hex::encode(m.max_fee_per_gas.to_be_bytes()),
                "priority":hex::encode(m.max_priority_fee_per_gas.to_be_bytes()),
                "reference":m.reference.map(hex::encode),"memo":m.memo.as_ref().map(hex::encode),
                "auth":m.authorization_list.iter().map(|a|hex::encode(alloy_rlp::encode(a))).collect::<Vec<_>>(),
                "create":m.to.is_create()
            });
        }
        _ => {}
    }
    Ok(value)
}

fn environment(block: &Block) -> Result<Value> {
    let config = MorphEvmConfig::new_with_default_factory(chain_spec_by_chain_id(MAINNET_CHAIN_ID));
    let env = config.evm_env(&block.header)?;
    let cfg = env.cfg_env;
    let b = env.block_env.inner;
    let blob = b.blob_excess_gas_and_price.context("missing blob gas")?;
    let h = &block.header.inner;
    ensure!(b.number == U256::from(h.number) && b.timestamp == U256::from(h.timestamp));
    ensure!(b.gas_limit == h.gas_limit && b.basefee == h.base_fee_per_gas.unwrap_or_default());
    ensure!(b.difficulty == h.difficulty && b.prevrandao == Some(h.mix_hash));
    ensure!(cfg.disable_eip7623 && cfg.tx_gas_limit_cap == Some(h.gas_limit));
    ensure!(cfg.chain_id == MAINNET_CHAIN_ID);
    ensure!(blob.excess_blob_gas == 0 && blob.blob_gasprice == 1 && b.slot_num == 0);
    Ok(json!({"fork":format!("{:?}",cfg.spec),"recipient":hex::encode(b.beneficiary)}))
}

fn vector(name: &str, evm: EvmInput) -> Result<Value> {
    let blobs = get_blob_infos_from_blocks(&evm.blocks)?;
    let initial = ExecutorInput { evm, blob_infos: blobs };
    let binary = bincode::serialize(&initial)?;
    let input: ExecutorInput = bincode::deserialize(&binary)?;
    ensure!(binary == bincode::serialize(&input)?);
    let evm = &input.evm;
    let verified = verify_batch(input.clone())?;
    let info = EVMVerifier::verify(evm.clone())?;
    let (hashes, compressed) = BlobVerifier::verify_blobs(&input.blob_infos)?;
    let bytes = get_blob_data_from_blocks(&evm.blocks)?;
    ensure!(info.chain_id() == 2818 && verified.data_hash == info.data_hash());
    ensure!(info.public_input_hash(&hashes) == verified.public_input_hash);
    let blobs = input
        .blob_infos
        .iter()
        .map(|b| {
            json!({
                "data":hex::encode(&b.blob_data),"commitment":hex::encode(&b.commitment),
                "proof":hex::encode(&b.proof),"sha":hex::encode(Sha256::digest(&b.commitment))
            })
        })
        .collect::<Vec<_>>();

    // Obtain the actual bundle roots separately from the declared headers.
    let spec = chain_spec_by_chain_id(evm.chain_id);
    let mut state = SparseState::new(evm.prev_state_root, evm.witness.state_nodes.clone())?;
    let mut codes = CodeIndex::new(evm.witness.codes.clone());
    let mut blocks = Vec::new();
    for block in &evm.blocks {
        let h = &block.header.inner;
        validate_block_pre_execution(block, &spec)?;
        let before = state.state_root();
        let computed = if block.body.transactions.is_empty() {
            before
        } else {
            let db = WitnessDb::new(&state, &codes, evm.chain_id, h.number);
            let bundle = MorphExecutor::new_ref(db, spec.clone()).execute_block(block.clone())?;
            codes.extend(&bundle.contracts);
            state.apply_bundle(&bundle)?
        };
        ensure!(computed == h.state_root);
        let txs = block.body.transactions.iter().map(transaction).collect::<Result<Vec<_>>>()?;
        blocks.push(json!({
            "number":h.number,"timestamp":h.timestamp,"gas":h.gas_limit,"baseFee":h.base_fee_per_gas,
            "difficulty":word(h.difficulty),"mix":hex::encode(h.mix_hash),
            "beneficiary":hex::encode(h.beneficiary),"env":environment(block)?,
            "transactions":txs,"root":hex::encode(h.state_root),
            "before":hex::encode(before),"computed":hex::encode(computed)
        }));
    }
    let withdrawal = state.storage(WITHDRAW_ROOT_ADDRESS, WITHDRAW_ROOT_SLOT)?;
    ensure!(B256::from(withdrawal) == info.withdraw_root());
    ensure!(state.state_root() == info.post_state_root());

    // Change omitted context, keeping the commitment-bearing fields fixed.
    let mut changed = evm.clone();
    for (block, original) in changed.blocks.iter_mut().zip(&evm.blocks) {
        block.header.inner.beneficiary = Address::repeat_byte(0x55);
        block.header.inner.parent_hash = B256::repeat_byte(0x77);
        block.header.inner.extra_data = Bytes::from_static(b"formal");
        block.header.next_l1_msg_index ^= 1;
        ensure!(environment(block)? == environment(original)?);
    }
    let other = EVMVerifier::verify(changed)?;
    ensure!(other.post_state_root() == info.post_state_root());
    ensure!(other.withdraw_root() == info.withdraw_root() && other.data_hash() == info.data_hash());
    let mut invalid = evm.clone();
    invalid.blocks[0].header.inner.mix_hash = B256::with_last_byte(1);
    ensure!(EVMVerifier::verify(invalid).is_err());
    let mut invalid = evm.clone();
    invalid.blocks[0].header.inner.state_root[0] ^= 1;
    ensure!(EVMVerifier::verify(invalid).is_err());

    let messages = evm
        .blocks
        .iter()
        .flat_map(|b| &b.body.transactions)
        .filter_map(|t| if let Tx::L1Msg(m) = t { Some(m.signature_hash()) } else { None })
        .collect::<Vec<_>>();
    let mut data = evm.blocks.last().unwrap().header.inner.number.to_be_bytes().to_vec();
    data.extend(u16::try_from(messages.len())?.to_be_bytes());
    for h in messages {
        data.extend(h.0);
    }
    let aggregate: Vec<_> = hashes.iter().flat_map(|h| h.0).collect();
    let mut pi = evm.chain_id.to_be_bytes().to_vec();
    for h in [
        evm.prev_state_root,
        info.post_state_root(),
        info.withdraw_root(),
        B256::ZERO,
        verified.data_hash,
        verified.blob_input,
    ] {
        pi.extend(h.0);
    }
    ensure!(keccak256(&data) == verified.data_hash && keccak256(&aggregate) == verified.blob_input);
    ensure!(pi.len() == 200 && keccak256(&pi) == verified.public_input_hash);
    Ok(json!({
        "name":name,"chain":evm.chain_id,"prev":hex::encode(evm.prev_state_root),"blocks":blocks,
        "blobs":blobs,"compressed":hex::encode(compressed),"encoded":hex::encode(bytes),
        "post":hex::encode(info.post_state_root()),"withdraw":word(withdrawal),
        "dataBytes":hex::encode(data),"dataHash":hex::encode(verified.data_hash),
        "blobBytes":hex::encode(aggregate),"blobHash":hex::encode(verified.blob_input),
        "piBytes":hex::encode(pi),"pi":hex::encode(verified.public_input_hash)
    }))
}

fn probes() -> Result<Vec<Value>> {
    let spec = chain_spec_by_chain_id(MAINNET_CHAIN_ID);
    let mut cases = Vec::new();
    for boundary in [1747029600, 1762149600, 1767765600, 1775628000, 1793772000] {
        for timestamp in [boundary - 1, boundary] {
            for version in 0..=3 {
                let mut block = Block::default();
                block.header.inner.timestamp = timestamp;
                let tx = if version == 3 {
                    Tx::Eip2930(Signed::new_unchecked(
                        TxEip2930::default(),
                        Signature::test_signature(),
                        B256::ZERO,
                    ))
                } else {
                    let m = TxMorph { version, fee_token_id: 1, ..Default::default() };
                    Tx::Morph(Signed::new_unchecked(m, Signature::test_signature(), B256::ZERO))
                };
                let wire = transaction(&tx)?;
                block.body.transactions.push(tx);
                cases.push(json!({"timestamp":timestamp,"tx":wire,"env":environment(&block)?,
                    "ok":validate_block_pre_execution(&block,&spec).is_ok()}));
            }
        }
    }
    let authorization = Authorization {
        chain_id: U256::from(MAINNET_CHAIN_ID),
        address: Address::repeat_byte(0x22),
        nonce: 2,
    }
    .into_signed(Signature::test_signature());
    let authorized = TxMorph {
        version: 2,
        authorization_list: vec![authorization],
        to: TxKind::Call(Address::ZERO),
        ..Default::default()
    };
    // V0 with fee token zero fails during binary decoding, before the model starts.
    let invalid = Tx::Morph(Signed::new_unchecked(
        TxMorph::default(),
        Signature::test_signature(),
        B256::ZERO,
    ));
    ensure!(Tx::decode_2718(&mut invalid.encoded_2718().as_slice()).is_err());
    for tx in [
        TxMorph { version: 1, fee_limit: U256::from(1), ..Default::default() },
        TxMorph { version: 1, max_priority_fee_per_gas: 1, ..Default::default() },
        TxMorph {
            version: 1,
            reference: Some(B256::ZERO),
            memo: Some(Bytes::from(vec![1; 64])),
            ..Default::default()
        },
        TxMorph { version: 1, memo: Some(Bytes::new()), ..Default::default() },
        TxMorph { to: TxKind::Create, ..authorized.clone() },
        authorized,
    ] {
        let timestamp = 1793772000;
        let mut block = Block::default();
        block.header.inner.timestamp = timestamp;
        let tx = Tx::Morph(Signed::new_unchecked(tx, Signature::test_signature(), B256::ZERO));
        let wire = transaction(&tx)?;
        block.body.transactions.push(tx);
        cases.push(json!({"timestamp":timestamp,"tx":wire,"env":environment(&block)?,
            "ok":validate_block_pre_execution(&block, &spec).is_ok()}));
    }
    Ok(cases)
}

fn main() -> Result<()> {
    let dir = Path::new(env!("CARGO_MANIFEST_DIR")).join("../../../testdata/block_inputs");
    let mut paths =
        fs::read_dir(dir)?.map(|e| e.map(|e| e.path())).collect::<std::io::Result<Vec<_>>>()?;
    paths.sort();
    let mut output = std::io::BufWriter::new(std::io::stdout().lock());
    writeln!(output, "{}", json!(probes()?))?;
    for path in paths {
        if !path.extension().is_some_and(|ext| ext == "json") {
            continue;
        }
        let input: EvmInput = serde_json::from_reader(fs::File::open(&path)?)?;
        if input.chain_id != MAINNET_CHAIN_ID {
            continue;
        }
        let name = path.file_stem().unwrap().to_str().unwrap();
        let row = vector(name, input).with_context(|| name.to_owned())?;
        writeln!(output, "{row}")?;
    }
    output.flush()?;
    Ok(())
}
