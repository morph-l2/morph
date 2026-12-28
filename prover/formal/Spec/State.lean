import Spec.Input

namespace Morph

inductive Fork where
  | curie | morph203 | viridian | emerald | jade | celadon
  deriving DecidableEq

/-- morph-reth c25b9a3, crates/chainspec/res/genesis/mainnet.json and
morph_hardfork_at. Curie is active from block zero on mainnet. -/
def mainnetFork (timestamp : UInt64) : Fork :=
  if timestamp ≥ 1793772000 then .celadon
  else if timestamp ≥ 1775628000 then .jade
  else if timestamp ≥ 1767765600 then .emerald
  else if timestamp ≥ 1762149600 then .viridian
  else if timestamp ≥ 1747029600 then .morph203
  else .curie

/-- The transition describes mainnet execution on accepted inputs.
Authentication is scoped to the chosen initial state under its root. -/
structure Rules where
  State : Type
  authenticated : State → Prop
  root : State → Word
  storage : State → Address → Word → Word
  transition : Fork → State → BlockData → State

def Rules.step (r : Rules) (s : r.State) (b : BlockData) : r.State :=
  r.transition (mainnetFork b.timestamp) s b

def replay (r : Rules) (s : r.State) (blocks : List Block) : r.State :=
  (blocks.map Block.toBlockData).foldl r.step s

/-- Check each header against independent replay through that block. -/
def Headers (r : Rules) (s : r.State) (blocks : List Block) : Prop :=
  ∀ pre b rest, blocks = pre ++ b :: rest →
    b.stateRoot = r.root (r.step (replay r s pre) b.toBlockData)

end Morph
