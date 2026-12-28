import Model.Guest

namespace Morph.Bridge

/-- The selected fork is already fixed for this block. Keep version activation
separate from the fork-independent TxMorph::validate call. -/
def active (fork : Fork) (version : UInt8) : Bool :=
  (fork == .emerald || fork == .jade || fork == .celadon) &&
  (decide (version ≠ 1) || fork == .jade || fork == .celadon) &&
  (decide (version ≠ 2) || fork == .celadon)

def fields (t : MorphTx) : Bool :=
  let auth := !t.authorizations.isEmpty
  let allowed := decide (t.feeTokenId ≠ 0) || decide (t.feeLimit = 0)
  t.priorityFee ≤ t.maxFee && (t.memo.getD []).length ≤ 64 &&
    match t.version with
    | 0 => decide (t.feeTokenId ≠ 0) && decide (t.reference.getD 0 = 0) &&
      (t.memo.getD []).isEmpty && !auth
    | 1 => allowed && !auth
    | 2 => allowed && !(auth && t.create)
    | _ => false

theorem activeFields (f : Fork) (t : MorphTx) :
    (active f t.version && fields t) = validMorph f t := by
  unfold fields validMorph active
  dsimp only
  split <;> cases f <;> simp_all [BEq.beq, Bool.and_assoc]

def satAdd (a b : Nat) : Nat := min (a + b) 0xffffffffffffffff

theorem satBound (xs : List Nat) (start : Nat) :
    (xs.foldl satAdd start ≤ 737280) ↔ (start + xs.sum ≤ 737280) := by
  induction xs generalizing start with
  | nil => simp
  | cons x xs ih =>
    rw [List.foldl_cons, ih, List.sum_cons]
    rw [← Nat.add_assoc]
    unfold satAdd
    by_cases h : start + x ≤ 0xffffffffffffffff
    · rw [Nat.min_eq_left h]
    · have large := Nat.lt_of_not_le h
      rw [Nat.min_eq_right (Nat.le_of_lt large)]
      have bound : 737280 < 0xffffffffffffffff := by decide
      exact iff_of_false (Nat.not_le_of_lt (Nat.lt_of_lt_of_le bound (Nat.le_add_right _ _)))
        (Nat.not_le_of_lt (Nat.lt_of_lt_of_le (Nat.lt_trans bound large) (Nat.le_add_right _ _)))

end Morph.Bridge
