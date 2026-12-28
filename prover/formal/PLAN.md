# Morph mainnet verification plan

Use one Lean 4 Lake project. Keep the intended behavior independent of the transcription
of the Rust control flow. The directories below separate these responsibilities.

| Path | Responsibility |
| --- | --- |
| `Spec/` | Logical state, execution rules, trusted interfaces and public input encoding |
| `Model/` | Guest control flow, fallible calls and concrete field selection |
| `Security/Theorems.lean` | Public claims with their parameters and assumptions |
| `Proofs/` | Proofs of the claims and supporting lemmas |
| `Bridge/` | Rust extraction, correspondence proofs and native trace comparison |
| `Tests/` | Executable examples, fork boundaries and axiom checks |

## 1. Prove that both roots refer to one final state

- [x] Pin Lean, configure a single Lake package and add a reproducible build check.
- [x] Keep the input chain ID in the model. Under the premise `input.evm.chain_id = 2818`,
  show that pre-execution checks and execution use `MORPH_MAINNET` and that `WitnessDb`
  receives the same chain ID. Preserve per-block fork selection.
- [x] Define a relation between a sparse state handle and a logical state. Parameterize
  the model by the [trusted interfaces](LIMITATIONS.md). Allow operations to fail.
- [x] Model the empty and nonempty branches of `execute_block`, the header root check,
  the batch loop and the final storage read. Keep the post-state root sourced from
  the last header, as in Rust.
- [x] Prove by induction that after each successful prefix the live state represents the
  specified execution of that prefix and every processed header matches its computed root.
  Derive the two final root equalities for a nonempty batch.
- [x] Check a successful mixed batch, a mismatched intermediate root and a failed final
  storage read. Include a case where the withdrawal slot changes before an empty last block.

[Proofs and checks](README.md#reading-the-proof)

**Exit criterion** — The two root equalities follow from successful execution of the
modeled loop and extraction, without assuming correctness of `EVMVerifier` or `BatchInfo`.

## 2. Connect the roots to the public input

- [x] Model the ordered L1 hashes, checked counts, blob aggregation and Rust field encoding.
  Specify the Solidity packed layout independently. Prove equality before hashing,
  including the eight-byte prefix `0x0000000000000b02` for mainnet.
- [x] Model the reachable path through `verify_batch`, including blob comparisons, header
  validation, L1 ordering and pre-execution checks. Propagate failures through `main`.
- [x] Prove that a commit implies the checks passed and the digest equals the
  [target expression](README.md#guest-statement). Cover count overflow, reordered blobs
  and a batch with no L1 messages in examples.

**Exit criterion** — [`guestSound`](Proofs/Guest.lean) relates a successful commit to the specified
public input preimage, with each required assumption visible.

## 3. Establish witness independence

- [x] Fix chain ID 2818, the shared mainnet rules, previous root, L1 data commitment
  and V2 blob commitment. Leave both output roots and PI unconstrained.
- [x] State pairwise binding and envelope framing premises explicitly. Prove
  fixed-width uniqueness, recover the block count from the two heights, and
  partition the L1 and L2 streams by block before restoring canonical order.
- [x] Define the execution view and document how each field is fixed. Isolate
  the remaining executor dependency as a local one-block contract.
- [x] Prove agreement after every prefix, both extracted roots and the final commit.
  Exercise the premises with different raw headers, nodes and code witnesses.

**Exit criterion** — [`witnessIndependence`](Proofs/Independence.lean) establishes
conditional uniqueness for successful modeled executions. The [trusted
interfaces](LIMITATIONS.md) identify the remaining obligations for actual primitives.

## 4. Relate the model to the implementation

- [x] Map decoded Rust fields and primitive calls to the existing Lean types.
  Track reviewed local sources and the dependency lockfile.
- [x] Check fork and environment selection against native mainnet execution.
  Derive execution congruence under the explicit `ImplementsArgs` contract.
- [x] Derive framing from a per-envelope length check. Compare supported
  transaction types, sender recovery, signing RLP and Morph validation fields.
- [x] Regenerate V2 PI vectors from inputs selected by decoded chain ID 2818.
  Compare the native client and Lean model, including rejection cases.
- [x] Prove [`mainEq`](Bridge/Correspondence.lean) for the restricted translation
  and transfer P3 to the extracted entry. Prove the [V2 field and queue
  correspondence](Bridge/Rollup.lean) for a matching authenticated header.
- [ ] Establish the faithfulness of extraction and input decoding against
  Rust semantics. Discharge the remaining executor and codec implementation
  premises for arbitrary inputs. Compilation and zkVM execution are separate
  boundaries.
- [ ] Prove that the Solidity implementation and deployed verifier supply the
  authenticated fields and digest assumed by the V2 theorem.

[Bridge checks and review procedure](Bridge/README.md)

For each milestone, require a clean `lake build`, no `sorry` or `admit`, and inspect
`#print axioms` for the exported theorems. Review explicit hypotheses separately.

## Dependencies

The project uses only Lean's standard library. No local
[EthLib](https://github.com/ethereum/EthLib) checkout is required. Revisit EthLib when
replacing the abstract authenticated-state assumptions with concrete trie semantics.
Check compatibility with the pinned toolchain and the state model before adding a
revision-pinned Lake dependency.
