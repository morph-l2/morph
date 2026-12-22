//! Print the bytes32 verification key of the embedded verifier or a supplied ELF.
//!
//! ```shell
//! cargo run --release --bin vkey [-- /path/to/verifier-client]
//! ```

use std::{env, fs, path::PathBuf};

use anyhow::{Context, Result};
use morph_prove::BATCH_VERIFIER_ELF;
use sp1_sdk::{Elf, HashableKey, Prover, ProverClient, ProvingKey};

#[tokio::main(flavor = "current_thread")]
async fn main() -> Result<()> {
    let elf = match env::args_os().nth(1).map(PathBuf::from) {
        Some(path) => {
            let bytes =
                fs::read(&path).with_context(|| format!("failed to read {}", path.display()))?;
            Elf::Dynamic(bytes.into())
        }
        None => Elf::Static(BATCH_VERIFIER_ELF),
    };

    let client = ProverClient::builder().light().build().await;
    let pk = client.setup(elf).await.context("failed to set up verifier-client")?;
    println!("{}", pk.verifying_key().bytes32());
    Ok(())
}
