//! Read-only `revm` database over a [`SparseState`] and a [`CodeIndex`].
use core::cell::RefCell;

use alloy_primitives::{
    Bytes,
    map::{B256Map, HashMap},
};
use prover_state::{MptError, SparseState};
use revm::{
    DatabaseRef,
    context::DBErrorMarker,
    primitives::{Address, B256, KECCAK_EMPTY, U256, keccak256},
    state::{AccountInfo, Bytecode},
};

/// Error of [`WitnessDb`].
#[derive(Debug)]
pub enum WitnessDbError {
    /// The state witness is incomplete or invalid.
    Mpt(MptError),
    /// The code witness misses the bytecode with the given hash.
    MissingBytecode(B256),
    /// The bytecode with the given hash is invalid.
    InvalidBytecode(B256, String),
}

impl core::fmt::Display for WitnessDbError {
    fn fmt(&self, f: &mut core::fmt::Formatter<'_>) -> core::fmt::Result {
        match self {
            Self::Mpt(e) => write!(f, "{e}"),
            Self::MissingBytecode(hash) => write!(f, "bytecode not found for hash {hash}"),
            Self::InvalidBytecode(hash, e) => write!(f, "invalid bytecode {hash}: {e}"),
        }
    }
}

impl core::error::Error for WitnessDbError {}

impl DBErrorMarker for WitnessDbError {}

impl From<MptError> for WitnessDbError {
    fn from(e: MptError) -> Self {
        Self::Mpt(e)
    }
}

/// Bytecodes indexed by their hash.
///
/// Raw codes are only hashed on construction. They are analyzed the first time they are requested
/// and the result is cached, so a code shared by multiple blocks is analyzed only once.
#[derive(Debug, Default)]
pub struct CodeIndex {
    raw: B256Map<Bytes>,
    analyzed: RefCell<HashMap<B256, Bytecode>>,
}

impl CodeIndex {
    /// Indexes untrusted raw `codes` by their Keccak-256 hash.
    pub fn new(codes: impl IntoIterator<Item = Bytes>) -> Self {
        let raw = codes.into_iter().map(|code| (keccak256(&code), code)).collect();
        Self { raw, analyzed: RefCell::default() }
    }

    /// Adds already analyzed bytecodes, e.g. the contracts created by an executed block.
    pub fn extend<'a>(&mut self, codes: impl IntoIterator<Item = (&'a B256, &'a Bytecode)>) {
        let analyzed = self.analyzed.get_mut();
        for (hash, code) in codes {
            analyzed.entry(*hash).or_insert_with(|| code.clone());
        }
    }

    /// Returns the bytecode with the given hash.
    pub fn get(&self, hash: B256) -> Result<Bytecode, WitnessDbError> {
        if hash == KECCAK_EMPTY {
            return Ok(Bytecode::default());
        }
        if let Some(code) = self.analyzed.borrow().get(&hash) {
            return Ok(code.clone());
        }
        let raw = self.raw.get(&hash).ok_or(WitnessDbError::MissingBytecode(hash))?;
        let code = Bytecode::new_raw_checked(raw.clone())
            .map_err(|e| WitnessDbError::InvalidBytecode(hash, format!("{e:?}")))?;
        self.analyzed.borrow_mut().insert(hash, code.clone());
        Ok(code)
    }

    /// Returns the hashes of all codes that have been requested and analyzed.
    pub fn used_hashes(&self) -> Vec<B256> {
        self.analyzed.borrow().keys().copied().collect()
    }
}

/// A read-only [`DatabaseRef`] backed by a [`SparseState`] and a [`CodeIndex`].
#[derive(Debug)]
pub struct WitnessDb<'a> {
    state: &'a SparseState,
    codes: &'a CodeIndex,
    chain_id: u64,
    /// The number of the block that is executed.
    block_number: u64,
}

impl<'a> WitnessDb<'a> {
    /// Creates the database to execute block `block_number`.
    pub fn new(
        state: &'a SparseState,
        codes: &'a CodeIndex,
        chain_id: u64,
        block_number: u64,
    ) -> Self {
        Self { state, codes, chain_id, block_number }
    }
}

impl DatabaseRef for WitnessDb<'_> {
    type Error = WitnessDbError;

    fn basic_ref(&self, address: Address) -> Result<Option<AccountInfo>, Self::Error> {
        Ok(self.state.account(address)?.map(|account| AccountInfo {
            account_id: None,
            balance: account.balance,
            nonce: account.nonce,
            code_hash: account.code_hash,
            code: None,
        }))
    }

    fn code_by_hash_ref(&self, hash: B256) -> Result<Bytecode, Self::Error> {
        self.codes.get(hash)
    }

    fn storage_ref(&self, address: Address, index: U256) -> Result<U256, Self::Error> {
        Ok(self.state.storage(address, index)?)
    }

    fn block_hash_ref(&self, number: u64) -> Result<B256, Self::Error> {
        Ok(morph_block_hash(self.chain_id, self.block_number, number))
    }
}

/// Morph `BLOCKHASH` semantics executing block `current`: `keccak(chain_id || number)` for the
/// last 256 blocks, zero otherwise.
pub fn morph_block_hash(chain_id: u64, current: u64, number: u64) -> B256 {
    if number >= current || current.saturating_sub(number) > 256 {
        return B256::ZERO;
    }
    let mut buf = [0u8; 16];
    buf[..8].copy_from_slice(&chain_id.to_be_bytes());
    buf[8..].copy_from_slice(&number.to_be_bytes());
    keccak256(buf)
}
