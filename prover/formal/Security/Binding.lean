import Spec.Commitments

namespace Morph

/-- Binding only for the two byte strings under comparison. Global injectivity
of a fixed-width hash on arbitrary byte strings would be inconsistent. -/
def BoundAt (hash : Bytes → Word) (x y : Bytes) : Prop := hash x = hash y → x = y

/-- Local assumptions about primitives on the inputs of these two runs.
No binding premise mentions the public input digest or either output root. -/
structure Binding (p : Primitives) (a b : ExecutorInput) : Prop where
  data : BoundAt p.keccak
    (Spec.dataPreimage p (lastNumber a.evm.blocks) (a.evm.blocks.flatMap messages))
    (Spec.dataPreimage p (lastNumber b.evm.blocks) (b.evm.blocks.flatMap messages))
  message : ∀ x ∈ a.evm.blocks.flatMap messages, ∀ y ∈ b.evm.blocks.flatMap messages,
    BoundAt p.keccak (0x7e :: p.rlpMessage x) (0x7e :: p.rlpMessage y)
  rlp : ∀ x ∈ a.evm.blocks.flatMap messages, ∀ y ∈ b.evm.blocks.flatMap messages,
    p.rlpMessage x = p.rlpMessage y → x = y
  blobs : BoundAt p.keccak (a.blobs.flatMap (wordBytes ∘ versionedHash p))
    (b.blobs.flatMap (wordBytes ∘ versionedHash p))
  versioned : ∀ x ∈ a.blobs, ∀ y ∈ b.blobs, versionedHash p x = versionedHash p y →
    x.commitment = y.commitment
  kzg : ∀ x ∈ a.blobs, ∀ y ∈ b.blobs, ValidBlob p x → ValidBlob p y →
    x.commitment = y.commitment → x.data = y.data

/-- An EIP-2718 envelope at the head of a stream has a unique byte boundary.
Only require this on the transactions actually supplied. -/
def TxFraming (encode : Encoder) (as bs : List Block) : Prop :=
  ∀ x ∈ as.flatMap localTxs, ∀ y ∈ bs.flatMap localTxs, ∀ u v : Bytes,
    encode x ++ u = encode y ++ v → encode x = encode y

/-- Local contract for the trusted executor, including sender recovery.
The step cannot observe omitted context or distinguish equivalent wire values. -/
def ExecutionCongruent (r : Rules) (encode : Encoder) : Prop :=
  ∀ (s : r.State) (a b : Block), validHeader a = true → validHeader b = true →
    preExecution encode (mainnetFork a.timestamp) a = true →
    preExecution encode (mainnetFork b.timestamp) b = true →
    executionView encode a = executionView encode b →
    r.step s a.toBlockData = r.step s b.toBlockData

end Morph
