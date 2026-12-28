import Security.Binding
import Spec.Guest
import Model.Guest

namespace Morph

/-- Relations specific to an implementation of the trusted interfaces. -/
structure Relations (r : Rules) (o : Ops) where
  represents : o.Sparse → r.State → Prop
  validCodes : o.Codes → Prop
  implements : o.Bundle → r.State → r.State → Prop

variable {r : Rules} {o : Ops}

def Relations.live (rel : Relations r o) (h : o.Handle) (s : r.State) : Prop :=
  rel.represents h.state s ∧ rel.validCodes h.codes

def checked (o : Ops) (b : Block) : Prop :=
  o.precheck (.mainnet (mainnetFork b.timestamp)) b = true

/-- Only leaf operations are trusted. No contract assumes a match with a header,
a successful loop, or the result of BatchInfo extraction. -/
structure Contracts (rel : Relations r o) : Prop where
  init : ∀ s nodes h, r.authenticated s →
    o.init (r.root s) nodes = some h → rel.represents h s
  index : ∀ codes, rel.validCodes (o.index codes)
  current : ∀ h s, rel.represents h s → o.currentRoot h = r.root s
  execute : ∀ h s b bundle, rel.live h s → checked o b → b.transactions.isEmpty = false →
    o.execute (.mainnet (mainnetFork b.timestamp)) ⟨h, 2818, b.number⟩ b = some bundle →
    rel.implements bundle s (r.step s b.toBlockData)
  extend : ∀ codes bundle s t, rel.validCodes codes → rel.implements bundle s t →
    rel.validCodes (o.extend codes bundle)
  apply : ∀ h s bundle t h' w, rel.represents h s → rel.implements bundle s t →
    o.applyBundle h bundle = some (h', w) → rel.represents h' t ∧ w = r.root t
  read : ∀ h s a k v, rel.represents h s → o.read h a k = some v → v = r.storage s a k

/-- Independent protocol premise needed to justify the guest's empty-block shortcut. -/
def EmptyNeutral (r : Rules) (o : Ops) : Prop :=
  ∀ s b, checked o b → b.transactions.isEmpty = true → r.step s b.toBlockData = s

/-- Applies to any prefix, including the empty one. -/
def PrefixSound (rel : Relations r o) : Prop :=
  ∀ start s bs final, rel.live start s → loop o 2818 start bs = some final →
    rel.live final (replay r s bs) ∧ Headers r s bs ∧ ∀ b ∈ bs, checked o b

def FinalRoots (r : Rules) (o : Ops) : Prop :=
  ∀ input s result,
    input.chainId = 2818 → r.authenticated s → input.prevStateRoot = r.root s →
    executeRoots o input = some result →
    input.blocks ≠ [] ∧ (∀ b ∈ input.blocks, checked o b) ∧ Headers r s input.blocks ∧
    result.post = r.root (replay r s input.blocks) ∧
    result.withdraw = r.storage (replay r s input.blocks)
      0x5300000000000000000000000000000000000001 33

/-- A restricted comparison. Equality of decoded execution data is stronger
than equality of L1 commitments. Witness bytes and declared roots may differ. -/
def SameDataRoots (r : Rules) (o : Ops) : Prop :=
  ∀ a b s x y, a.chainId = 2818 → b.chainId = 2818 → r.authenticated s →
    a.prevStateRoot = r.root s → b.prevStateRoot = r.root s →
    a.blocks.map Block.toBlockData = b.blocks.map Block.toBlockData →
    executeRoots o a = some x → executeRoots o b = some y → x = y

/-- Soundness from the decoded ExecutorInput through the SP1 commit boundary. -/
def GuestSound (r : Rules) (o : Ops) (p : Primitives) : Prop :=
  ∀ input s publicBytes,
    input.evm.chainId = 2818 → r.authenticated s → input.evm.prevStateRoot = r.root s →
    guest o p input = some publicBytes →
    publicBytes.length = 32 ∧
      ∃ digest, publicBytes = wordBytes digest ∧ Spec.Committed r p o.encode input s digest

/-- Two successful mainnet runs on a root with an authenticated interpretation.
Only the previous root and the two V2 data commitments are fixed. Both roots
extracted by the model and the actual public bytes must agree. -/
def WitnessIndependence (r : Rules) (o : Ops) (p : Primitives) : Prop :=
  ∀ a b piA piB,
    a.evm.chainId = 2818 → b.evm.chainId = 2818 →
    (∃ s, r.authenticated s ∧ a.evm.prevStateRoot = r.root s) →
    commitments p a = commitments p b →
    Binding p a b → TxFraming o.encode a.evm.blocks b.evm.blocks →
    guest o p a = some piA → guest o p b = some piB →
    (∃ roots, executeRoots o a.evm = some roots ∧ executeRoots o b.evm = some roots) ∧
      piA = piB

end Morph
