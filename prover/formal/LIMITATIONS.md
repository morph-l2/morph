# Assumptions and limitations

The [guest theorem](Proofs/Guest.lean) is conditional on the local state contracts
and empty-block premise below. It is quantified over primitive functions. This
proves which calls and checks must have succeeded and how their results determine
the commit. Interpreting them as real KZG verification, Keccak, execution and
decoding requires the corresponding trusted implementations.

## State and execution

[`FinalRoots`](Security/Theorems.lean) assumes an authenticated logical state and
equality of its root with the supplied previous root. The `Contracts` hypotheses
describe successful operations on arbitrary witness nodes and code bytes.
`Relations.represents` and `validCodes` are parameters. The execution contract
combines the database lookup guarantees and the executor's transition guarantee.
The proof checks how the model constructs the database, threads the code index
and applies the returned bundle. Reads abstract away internal cache updates.

## Guest checks and encodings

[Shared rules](Spec/Validation.lean) specify the numeric header limits, fork
gates, Morph transaction checks, payload size and consecutive indices.
[Encoding definitions](Spec/Encoding.lean) specify fixed-width big-endian fields,
the L1 message type byte, the 60-byte block context, blob scalars and the version
byte of the commitment hash. The model and specification share these local
definitions. Their fidelity to the source needs review. The proofs establish
their composition, including rejection on failed checks and agreement of the
Rust and Solidity layout models for the same fields.

- The input starts after decoding. The message variant always carries a queue
  index, as in the pinned envelope type. Ordinary signed transactions and
  uninspected fields are opaque. The same EIP-2718 encoder determines the L2
  payload size and bytes. Its length must be representable in the guest.
  A natural sum models the saturating sum for the 737280-byte acceptance test.
- Only acceptance is observed. Equivalent checks can be grouped, and failures
  collapse to no commit. Resource limits, failure order and error text are
  outside the model. No extra nonempty-blob or first-queue-index check is added.
- Raw block context, witness bytes and header beneficiary can differ. The
  execution dependency assumed for the comparison theorem is described below.

## Mainnet scope

The mainnet theorem assumes `input.evm.chain_id = 2818`. The guest uses this input
to [select `MORPH_MAINNET`](../crates/executor/core/src/executor.rs) from the
`morph-chainspec` dependency pinned in [Cargo.lock](../Cargo.lock). The [fork selector](Spec/State.lean)
uses the mainnet timestamps from morph-reth revision `c25b9a3` per block. The
transition itself is a parameter. Other networks have no modeled schedule.

## Trusted interfaces

| Interface | Contract needed by the model |
| --- | --- |
| [SparseState and MPT](../crates/state/src/state.rs) | Given an authenticated initial state, successful initialization represents it. Successful reads agree with that state, including the zero value for absent storage. Reads preserve logical state. Applying a bundle represents the specified update and returns the updated root. |
| [WitnessDb and CodeIndex](../crates/storage/witness-db/src/lib.rs) | Successful account, code and storage lookups agree with authenticated state or previously executed deployments. Block hashes follow Morph rules for the supplied chain and height. Missing witness data may cause failure. |
| [MorphExecutor, morph-evm and revm](../crates/executor/core/src/executor.rs) | For the supplied state, block and environment, a successful execution yields a bundle implementing the specified Morph transition. The caller must still supply the correct arguments and apply that bundle. |
| Empty blocks | The guest skips execution. Prove unchanged state directly from the model. Relating this to protocol execution requires the independent premise that an empty block passing the modeled precheck has no state effects for the selected fork (`EmptyNeutral`). |
| Blob primitives | KZG, SHA-256 and decompression are parameters. The guest checks lengths, the KZG verdict and each scalar padding byte, sets the version byte, concatenates payloads in order and compares decompressed bytes with the block encoding. |
| Transaction encodings | Signing RLP and EIP-2718 serialization are trusted functions of decoded values. Their canonicality and binding are separate obligations for witness independence. |
| Cryptographic commitments | The guest theorem uses abstract hashes without any injectivity premise. Inferring agreement of committed values from equal digests needs separate binding hypotheses. |

## Additional assumptions for V2 witness independence

[`Binding`](Security/Binding.lean) scopes hash binding to the two inputs and
their constituent messages and blobs. It assumes equal digests bind the
corresponding data, message and blob preimages, and that the six-field signing
RLP identifies each L1 message. It separately assumes binding of the **versioned**
hash, where the version replaces eight bits of SHA-256, and binding of an
accepted KZG commitment to the blob data. The proof allows distinct proofs.
Decompression is a shared function, so agreement follows in the forward direction.
No assumption of global hash injectivity or binding of the output PI is used.

[`TxFraming`](Security/Binding.lean) says that for L2 envelopes occurring in
the respective batches, equal byte streams beginning with those envelopes
force the leading encoded bytes to agree. This is a property of the EIP-2718
and RLP codecs. Per-block counts determine how many envelopes to consume.
[`ExecutionCongruent`](Security/Binding.lean) requires the same logical step
for two locally checked blocks with equal [execution views](Spec/Commitments.lean)
from the same state. In particular, sender recovery, authorization processing
and all other transaction effects must depend only on the L1 message fields or
the signed L2 bytes. Encodings with multiple in-memory representations require
equivalent behavior on the accepted domain.

| Execution input | Source or local obligation |
| --- | --- |
| Height, timestamp, base fee, gas limit | Context bytes. The header check requires a present base fee. Height and timestamp determine the mainnet environment. |
| Difficulty and PREVRANDAO | Header checks force zero. The local contract treats missing and zero mix hashes alike on accepted blocks. |
| Chain, fee recipient, blob gas and slot | Mainnet chain 2818. In morph-reth `c25b9a3`, `crates/evm/src/config.rs` selects the configured fee vault (`0x530000000000000000000000000000000000000a` in the mainnet genesis) and sets excess blob gas, blob gas price and slot to 0, 1 and 0. The [argument model](Bridge/Execution.lean) makes these constants explicit. |
| Parent hashes, extra data, withdrawals and other omitted context | The pinned `crates/evm/src/block/factory.rs` ignores the additional execution context. The step contract assumes no effect from any omitted field. [WitnessDb](../crates/storage/witness-db/src/lib.rs) supplies BLOCKHASH from chain and heights. |
| State witness and codes | One authenticated interpretation of the common previous root suffices. `Contracts.init` covers arbitrary successful node witnesses for that root. The existing code and execution contracts cover lookups and deployments. |

This source review motivates the local contract. Proving it for the actual
executor and proving the codec properties remain implementation obligations.

## Implementation bridge

[`mainEq`](Bridge/Correspondence.lean) is unconditional for the checked-in
translation and the model with identical primitive functions. The [Rust
extractor](../crates/executor/host/examples/formal_extract.rs) and its mappings
from statements to Lean are trusted. Review covers selected function bodies.
Type resolution, primitive implementations, error details, side effects of
logging, resource exhaustion and unwinding have no independent semantics in
the translation. Field constants and library behavior depend on the reviewed
revisions. Run [the source check](check-rust.sh) when relying on this result.

The [trace comparison](Bridge/README.md) uses real native execution with
regenerated blobs. Lean uses supplied EVM and storage results, signed L2 bytes,
hash results, KZG verdicts and decompression results. It independently checks
how the model selects and combines these values. Finite tests cannot establish
`ImplementsArgs` or `SizedEnvelopes` for arbitrary Rust inputs.

[`acceptedV2`](Bridge/Rollup.lean) assumes the previous root and queue cursor
come from the correct parent and a verified digest matches the extracted commit.
It compares the selected queue hashes and ordered versioned hashes under scoped
binding assumptions. L1 authentication, cursor range and non-wrapping arithmetic,
blob availability, proof verification and the deployed contract configuration
are external obligations. The digest binding here is separate from P3, which
never assumes PI equality across runs.

## Boundaries of the claim

- **L1 context.** Assume the mainnet [Rollup](../../contracts/contracts/l1/rollup/Rollup.sol)
  has `LAYER_2_CHAIN_ID = 2818`. Relating a guest run to that chain and the previous batch
  requires the L1 previous-root check, a matching public input and digest binding.
  The comparison uses the V2 aggregate. V0/V1 use a different blob input.
  The modeled guest does not enforce the fresh V2 commit's nonempty blob
  requirement or authenticate the first message against the L1 queue cursor.
  No claim covers every finalization path or verifies deployed contract settings.
- **Withdrawal semantics.** The target is the value read from the final state's designated
  slot. Proving that it represents exactly the authorized messages would also require
  verifying [L2ToL1MessagePasser](../../contracts/contracts/l2/system/L2ToL1MessagePasser.sol),
  its storage layout and [Tree](../../contracts/contracts/libraries/common/Tree.sol).
- **Implementation correspondence.** Start from a decoded [ExecutorInput](../crates/executor/client/src/types/input.rs).
  The proof begins after deserialization. Faithful lowering, compilation and zkVM
  execution remain external obligations.
- **Successful executions only.** The theorem does not guarantee termination, witness
  availability, or acceptance of every valid batch. Include successful examples to guard
  against a model that always rejects.
