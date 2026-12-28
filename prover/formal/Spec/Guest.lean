import Spec.Encoding

namespace Morph.Spec

/-- Mainnet statement for the single digest committed by the guest.
Its execution is logical replay. No model function occurs in the predicate. -/
def Committed (r : Rules) (p : Primitives) (encode : Encoder)
    (input : ExecutorInput) (s : r.State) (digest : Word) : Prop :=
  let bs := input.evm.blocks
  let ms := bs.flatMap messages
  let final := replay r s bs
  Available p encode input ∧ BatchChecks bs ∧
  (∀ b ∈ bs, preExecution encode (mainnetFork b.timestamp) b = true) ∧
  Headers r s bs ∧ ms.length < 65536 ∧
  ∃ last, bs.getLast? = some last ∧
    digest = p.keccak (packed (r.root s) (r.root final)
      (r.storage final 0x5300000000000000000000000000000000000001 33)
      (dataHash p last.number ms) (blobInput p input.blobs))

end Morph.Spec
