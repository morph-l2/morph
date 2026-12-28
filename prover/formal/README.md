# Morph mainnet prover guest verification

**Status** — Lean proves [`guestSound`](Proofs/Guest.lean) for a model of the
mainnet guest at `6c0ed5e1`. For an authenticated starting state, every successful
modeled commit satisfies [`Spec.Committed`](Spec/Guest.lean) under the
[interface contracts](LIMITATIONS.md). For two successful runs with the same
**L1 input commitments**, [`witnessIndependence`](Proofs/Independence.lean) proves
equal output roots and public bytes under additional [local assumptions](Security/Binding.lean).
[P4](Bridge/README.md) adds a source translation and native comparisons.
[`mainEq`](Bridge/Correspondence.lean) proves equality of the extracted
control flow and the Guest model for every decoded input. The extractor,
compiled binary and deployed L1 verifier remain [outside the proof](LIMITATIONS.md).

**Scope** — Morph mainnet only. The guest reads the chain ID from its input.
The mainnet security theorems require `input.evm.chain_id = 2818`, the Rust
[`MAINNET_CHAIN_ID`](../crates/executor/core/src/lib.rs). Under this premise,
[`chain_spec_by_chain_id`](../crates/executor/core/src/executor.rs) selects
`MORPH_MAINNET` with its mainnet fork schedule.

## Why verify the guest?

[The guest](../bin/client/src/main.rs) reads an untrusted `ExecutorInput`, calls
`verify(input).unwrap()` and commits a single 32-byte digest. Even if the zkVM faithfully
executes that program, we still need to establish what a successful execution says about
the batch.

In particular, [BatchInfo::from_blocks](../crates/executor/client/src/types/batch.rs)
takes the post-state root from the **last block header** and reads the withdrawal root
from **live storage**. Their connection depends on the checks performed by
[execute_block](../crates/executor/client/src/verifier/evm_verifier.rs) and the state
passed between calls. The root proof establishes that connection in the model.

## Check the proofs

With elan installed, run the following from the repository root. The package pins
Lean 4.36.0 and has no external Lake dependencies.

```sh
cd prover/formal
./check.sh
```

For a clean build run `lake clean` first. The script checks for proof placeholders
and runs `lake build` with warnings as errors. The default targets include
[fork boundaries](Tests/Forks.lean), [state and code examples](Tests/Examples.lean),
[validation cases](Tests/Validation.lean), [end-to-end fixtures](Tests/Guest.lean)
and [kernel axiom checks](Tests/Axioms.lean). The examples discharge the state
contracts for a counter machine. The two-blob fixture uses real byte dimensions
with controlled primitive results. Its executable checks run when the test module
is built. They supplement the universally quantified Lean proofs.

### Check Rust correspondence

Run the following in `prover/formal` to also regenerate the Lean translation,
check source revisions, build the proofs and compare native mainnet runs with
Lean. The regular `check.sh` uses the checked-in translation.

```sh
./check-rust.sh
```

The [bridge guide](Bridge/README.md) describes the 20 source functions, trace
inputs, [PI vectors](Bridge/mainnet.pi) and the remaining implementation assumptions.

## Reading the proof

1. Read [`GuestSound`](Security/Theorems.lean) and [`Committed`](Spec/Guest.lean)
   for the hypotheses and conclusion. The specification imports no model code.
2. Follow [`guest`](Model/Guest.lean) from a decoded [input](Spec/Input.lean).
   `none` means failure without a commit. `some bytes` is the single committed digest.
3. Check the [proof](Proofs/Guest.lean) against the following obligations.

| Proof | Result |
| --- | --- |
| [`daSound`](Proofs/Guest.lean) | Each blob passed size, KZG and scalar padding checks. Decompression of the concatenated payload yields exactly the ordered block encoding. |
| [`canonicalOrder` and `validateSound`](Proofs/Guest.lean) | Headers meet the local and parent checks. Each block consists of its L1 messages followed by its L2 transactions. Queue indices are consecutive across blocks. |
| [`emptyBlock`](Proofs/Execute.lean) | Successful empty blocks preserve the state and code index and check the current root, independently of the protocol assumptions. |
| [`blockSound` and `prefixSound`](Proofs/Execute.lean) | Every successful prefix represents logical replay. Each block passed its mainnet precheck and its header root agrees with replay. |
| [`finalRoots`](Proofs/Roots.lean) | The last header root and withdrawal slot describe the same final logical state. |
| [`dataSound`, `preimageEq` and `packedLength`](Proofs/Guest.lean) | The L1 count fits, the hashes are ordered, and the modeled preimage agrees with the 200-byte mainnet packed layout before hashing. |
| [`guestSound`](Proofs/Guest.lean) | Successful execution implies all the checks and exactly 32 committed bytes satisfying the statement below. |
| [`sameDataRoots`](Proofs/Roots.lean) | Equal decoded execution data and the same authenticated initial state give equal roots across successful runs with different witnesses. |

## Witness independence

[`WitnessIndependence`](Security/Theorems.lean) compares two successful mainnet runs.
Fix only the triple [`(prevStateRoot, dataHash, blobInput)`](Spec/Commitments.lean)
and require that the previous root admits an authenticated logical state. The
same initialization contract applies to each witness against that state.
Neither the output roots nor the PI digest are premises. The following steps
establish the result without assuming raw `BlockData` equality.

| Step | What Lean derives |
| --- | --- |
| [Encoding](Proofs/Encoding.lean) | Big-endian fields are injective within their representable ranges. |
| [Commitment binding](Proofs/Binding.lean) | The last height, ordered L1 messages and decompressed batch bytes agree under the scoped binding premises. |
| [Block boundaries](Proofs/Blocks.lean) | The first eight bytes fix the first height. Consecutive height checks and the last height determine the number of 60-byte contexts. All six fields of each context agree. |
| [Transactions](Proofs/Transactions.lean) | Per-block counts split the two streams. Envelope framing fixes the L2 byte boundaries. Canonical order fixes the merged transaction list in the execution view. |
| [Replay](Proofs/Independence.lean) | Equal views and the local step contract give equal logical states after every prefix. The P2 root and encoding results give identical extracted roots and committed bytes. |

The [counter example](Tests/Independence.lean) proves the local step contract.
The [two-blob fixture](Tests/Guest.lean) discharges the binding and framing
premises for a pair of inputs with different witnesses and raw headers, and
checks both runs with controlled primitives. The fixture encoder also admits
ambiguous boundaries on other inputs, covered by a negative framing example.

## Guest statement

Fix an initial logical state `S₀` authenticated by `prevStateRoot`.
For every mainnet input whose modeled guest commits `pi`, show that the batch
is nonempty, all required checks succeeded, and for blocks 1 through n the following hold.

```text
Sᵢ              = MorphStep(Sᵢ₋₁, blockᵢ, MORPH_MAINNET)
blockᵢ.stateRoot = root(Sᵢ)
postStateRoot   = root(Sₙ)
withdrawRoot    = storage(Sₙ, 0x5300000000000000000000000000000000000001, 33)
```

The public input must then satisfy the following byte-level specification.
Here `K` is Keccak-256, `||` concatenates bytes, and all integers are big-endian.

```text
dataHash  = K(u64(lastBlockNumber) || u16(l1Count) || ordered L1 message hashes)
blobInput = K(ordered blob versioned hashes)
pi        = K(u64(2818) || prevStateRoot || postStateRoot || withdrawRoot
              || zeroBytes(32) || dataHash || blobInput)
```

The [packed specification](Spec/Encoding.lean) describes `_verifyProof` in
[Rollup.sol](../../contracts/contracts/l1/rollup/Rollup.sol) for the same field
values, with the sequencer set hash fixed to zero.
Equality of encodings and the binding of a digest to its fields are separate claims.

## Source map

| Proof obligation | Implementation |
| --- | --- |
| Successful commit and error propagation | [Guest entry](../bin/client/src/main.rs), [verify_batch](../crates/executor/client/src/lib.rs) |
| [Blob verification and equality with block data](Model/Blob.lean) | [BlobVerifier](../crates/executor/client/src/verifier/blob_verifier.rs), [block encoding](../crates/primitives/src/types/blob.rs) |
| [Header checks and message order](Spec/Validation.lean), [state continuity](Model/Execute.lean) | [EVMVerifier](../crates/executor/client/src/verifier/evm_verifier.rs) |
| [Transaction and payload checks](Spec/Validation.lean) | [Pre-execution](../crates/executor/core/src/validation.rs), `TxMorph::validate` in the pinned morph-reth |
| Final storage read and public input encoding | [Withdrawal constants](../crates/primitives/src/predeployed.rs), [BatchInfo](../crates/executor/client/src/types/batch.rs) |
| Expected L1 fields | [Rollup.sol](../../contracts/contracts/l1/rollup/Rollup.sol) — `_commitBatch`, `_computeBlobVersionedHash`, `_verifyProof` |
