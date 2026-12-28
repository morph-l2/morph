import Proofs.Independence
import Tests.Validation

namespace Morph.Example

/-- The counter observes only the fork and whether a transaction is present. -/
theorem counterCongruent : ExecutionCongruent rules ops.encode := by
  intro s a b _ _ _ _ view
  have time : a.timestamp = b.timestamp := congrArg ExecutionView.timestamp view
  have empty := congrArg (fun v => v.transactions.isEmpty) view
  simp only [executionView, List.isEmpty_map] at empty
  simp only [Rules.step, rules, empty, time]

example (p : Primitives) : WitnessIndependence rules ops p :=
  witnessIndependence contracts neutral counterCongruent p

-- The fixture encoder accepts arbitrary strings. These particular envelopes
-- violate framing, despite having the same total count and concatenated bytes.
private def unframed (x y : Bytes) : List Block :=
  [txBlock [.l2 (.ordinary x), .l2 (.ordinary y)]]

example : blockBytes ops.encode (unframed [1] [2, 3]) =
    blockBytes ops.encode (unframed [1, 2] [3]) := by decide +kernel

example : ¬ TxFraming ops.encode (unframed [1] [2, 3]) (unframed [1, 2] [3]) := by
  intro frame
  have eq := frame (.ordinary [1]) (.head _) (.ordinary [1, 2]) (.head _) [2, 3] [3] rfl
  change [1] = ([1, 2] : Bytes) at eq
  contradiction

-- Even at the height limit, the count comes from Nat successor without wrap.
example : (lastNumber [{ first with number := 0xfffffffffffffffe },
    { second with number := 0xffffffffffffffff }]).toNat = 0xfffffffffffffffe + 1 := by
  apply lastNumber_eq
  intro pair mem
  simp [adjacent] at mem
  subst pair
  decide +kernel

end Morph.Example
