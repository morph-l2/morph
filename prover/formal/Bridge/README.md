# P4 implementation correspondence

Run `./check-rust.sh` from [the Lean project](../README.md) with the prover
workspace's Rust toolchain, Lean 4.36.0 and GNU sha256sum. Both Rust programs
are host examples with development dependencies. No RPC, SP1 key or deployed
contract is required. The script compares regenerated artifacts in a temporary
directory and leaves the reviewed files untouched.

## What is machine checked

[The extractor](../../crates/executor/host/examples/formal_extract.rs) parses
the bodies of 20 Rust functions with syn. It recognizes statements by token
sequence, drops host-only logging and emits [Lean code](Extracted.lean) in
source order. One nested block loop has its own generated function. Unrecognized
statements in these bodies stop extraction. The script compares the result byte
for byte with the checked-in translation and verifies [source hashes](sources.sha256)
for the reviewed local files, manifests and lockfile. The source review used
Morph `6c0ed5e1`, morph-reth `c25b9a3`, reth `b3b64033` and DA codec `6817275`.

[The correspondence proof](Correspondence.lean) establishes the following
equation for every decoded input and shared set of primitive functions.

```lean
Extracted.main o p i = guest o p i
```

Both sides return `none` on failure, or the same public bytes. The proof does
not need collision resistance, successful execution or mainnet configuration.
The security conclusions transferred through this equality retain their
mainnet and primitive hypotheses.

| Rust path | Lean obligation |
| --- | --- |
| [Header and queue checks](../../crates/executor/client/src/verifier/evm_verifier.rs) | `headerEq` and `parentEq` handle absent fees, checked height increments and gas differences. [`queueEq`](Queue.lean) proves a streaming scan with a per-block L2 flag and a batch-wide next index agrees with the projections, including last-index overflow. |
| [Pre-execution](../../crates/executor/core/src/validation.rs) | [`activeFields` and `satBound`](Precheck.lean) combine separate fork gates and transaction checks and relate saturating addition to the mathematical payload bound. This assumes the supplied byte lengths are representable and match the encoder. |
| [Blob verification](../../crates/executor/client/src/verifier/blob_verifier.rs) and [encoding](../../crates/primitives/src/types/blob.rs) | [`blobsEq` and `encodeEq`](Availability.lean) relate fallible traversal to the model, including the context field order, checked counts and trailing L2 payload. |
| [Execution](../../crates/executor/client/src/verifier/evm_verifier.rs) and [BatchInfo](../../crates/executor/client/src/types/batch.rs) | `stepEq`, `foldEq` and `executeEq` cover the empty branch, bundle application, code extension, header checks, final storage and data hash. `hashEq` covers the V2 aggregate and PI field sequence. |
| [Client](../../crates/executor/client/src/lib.rs) and [entry](../../bin/client/src/main.rs) | `batchEq` and `mainEq` cover failure propagation and the single commit after decoding. |
| [Rollup V2](../../../contracts/contracts/l1/rollup/Rollup.sol) | [`acceptedV2`](Rollup.lean) relates a matching public digest to a supplied parent root, consecutive queue slice, ordered blob hashes and both roots under three pairwise binding premises. The header, cursor and queue are external inputs. |

[`Bridge.independence`](Correspondence.lean) transfers P3 to the extracted
entry. [`framing`](Framing.lean) proves that a leading RLP length is stable
under appending a suffix. A successful size check for each individual L2
envelope then establishes the pairwise framing premise. It recognizes the
encoder's legacy, 1, 2, 4 and 0x7f formats, including Morph V0, V1 and V2.
It checks the boundary only. The signed fields and signatures are handled
by the codec and executor. [`sameArgs`](Execution.lean) derives equal normalized
mainnet arguments from equal views. `ImplementsArgs` still requires the real
transition to factor through those arguments.

## Native comparison

[formal_vectors](../../crates/executor/host/examples/formal_vectors.rs) filters
the JSON fixtures by decoded chain ID. It regenerates DA blobs with the host
encoder and c-kzg, performs a bincode round trip through the block RLP codec,
calls native `verify_batch` and replays bundles against SparseState. The
[expected PI list](mainnet.pi) records the resulting test batches. The blob
packaging is local and may differ from historical L1 submissions.

[Replay](Replay.lean) runs the existing Lean Guest over the decoded fields.
The current corpus has 11 batches, 70 blocks, 43 empty blocks and 37 transactions.
The additional 46 probes cover both sides of all five timestamp forks, EIP-2930,
Morph V0/V1/V2, fee rules, memo normalization and an authorization list with
both CALL and CREATE. A separate Rust check expects the binary decoder to
reject V0 with a zero fee token. This case occurs before Lean's input boundary.

| Wire or state field | Comparison |
| --- | --- |
| Chain, number, timestamp, gas limit, base fee, difficulty, mix hash and beneficiary | Native configuration is checked against source fields and mainnet constants. Lean compares fork and fee vault, recomputes the block bytes and checks headers. A second native execution changes beneficiary, parent hash, extra data and next L1 index together. |
| L1 queue index, gas, target, value, calldata, sender | Lean [rebuilds the signing RLP](Wire.lean) and compares the complete typed bytes. |
| L2 signed bytes and Morph validation fields | Native decoding checks the remaining suffix, re-encoding, length and recovered sender. Lean checks envelope sizes and prechecks using version, fee token, fee limit, fee caps, reference, memo, authorization entries and CREATE flag. The signed bytes occupy the opaque transaction payload. |
| Nodes, code and state roots | Rust applies actual bundles. Lean uses prior root and block-specific trace entries for nonempty steps, checks the header chain of state roots and reads the designated slot. The Lean trace adapter has empty witness lists and opaque context. |
| Blob data, proof, commitment and scalar padding | Rust verifies KZG and decompresses. Lean rechecks sizes, scalar extraction, ordered concatenation, versioned hashes and the decoded byte comparison against the supplied results. |
| DataHash, BlobInput and PI | Compare exact preimages before using native hash results. Native BatchInfo and the full client must agree. The resulting 32 bytes must match the reviewed PI for every fixture. |

## Review on source changes

1. Inspect changes to the monitored sources, transitive versions and mainnet
   constants. Recheck the mappings for calls and loop bodies, including helper
   functions invoked from the matched Rust statements.
2. Run `cargo run --locked --manifest-path ../Cargo.toml -p prover-executor-host --example formal_extract`
   and review the generated Lean diff. Update the translation and proofs together.
3. Update the affected entries in `sources.sha256` after review. Investigate any
   PI changes before updating `mainnet.pi`. Run `lake clean && ./check-rust.sh`.

The extractor, binding of names and types, primitive contracts and choice of
observations are trusted. The extractor recognizes reviewed shapes of loops
and calls, including the queue scanner and transaction validation. It has no
general Rust semantics, macro expansion or compiler proof. See the
[limits of the claim](../LIMITATIONS.md) before relying on the result.
