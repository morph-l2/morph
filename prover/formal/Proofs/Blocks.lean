import Proofs.Encoding
import Spec.Commitments

namespace Morph

def ConsecutiveBlocks (bs : List Block) : Prop :=
  ∀ pair ∈ adjacent bs, follows pair.1 pair.2 = true

/-- Consecutive numbers in Nat exclude wraparound at the UInt64 boundary. -/
theorem lastNumber_eq (b : Block) (bs : List Block) (parents : ConsecutiveBlocks (b :: bs)) :
    (lastNumber (b :: bs)).toNat = b.number.toNat + bs.length := by
  induction bs generalizing b with
  | nil => rfl
  | cons c cs ih =>
    have head := parents (b, c) (.head _)
    have next : c.number.toNat = b.number.toNat + 1 :=
      Nat.eq_of_beq_eq_true (Bool.and_eq_true_iff.mp (Bool.and_eq_true_iff.mp head).1).1
    have tail : ConsecutiveBlocks (c :: cs) := by
      exact fun pair mem => parents pair (.tail _ mem)
    have last : lastNumber (b :: c :: cs) = lastNumber (c :: cs) := by
      simp only [lastNumber, List.getLast?_cons_cons]
    rw [last, ih c tail, List.length_cons, next]
    rw [Nat.add_right_comm, Nat.add_assoc]

private theorem contextLength (b : Block) : (blockContext b).length = 60 := by
  simp [blockContext]

private theorem splitContexts {as bs : List Block} {x y : Bytes}
    (len : as.length = bs.length)
    (eq : as.flatMap blockContext ++ x = bs.flatMap blockContext ++ y) :
    as.map blockContext = bs.map blockContext ∧ x = y := by
  induction as generalizing bs with
  | nil =>
    cases bs with
    | nil => exact ⟨rfl, by simpa using eq⟩
    | cons => exact False.elim (Nat.succ_ne_zero _ len.symm)
  | cons a as ih =>
    cases bs with
    | nil => exact False.elim (Nat.succ_ne_zero _ len)
    | cons b bs =>
      simp only [List.flatMap_cons, List.append_assoc] at eq
      obtain ⟨head, rest⟩ := List.append_inj eq (by rw [contextLength, contextLength])
      obtain ⟨tail, suffix⟩ := ih (Nat.succ.inj len) rest
      exact ⟨by rw [List.map_cons, List.map_cons, head, tail], suffix⟩

/-- There is no block count prefix. The first eight bytes and the last number
from dataHash, together with the parent check, fix the context boundary. -/
theorem sameBlockContexts {encode : Encoder} {as bs : List Block}
    (na : as ≠ []) (nb : bs ≠ []) (pa : ConsecutiveBlocks as) (pb : ConsecutiveBlocks bs)
    (last : lastNumber as = lastNumber bs)
    (eq : blockBytes encode as = blockBytes encode bs) :
    as.map blockContext = bs.map blockContext ∧
    (as.flatMap localTxs).flatMap encode = (bs.flatMap localTxs).flatMap encode := by
  apply splitContexts _ eq
  cases as with
  | nil => contradiction
  | cons a as =>
    cases bs with
    | nil => contradiction
    | cons b bs =>
      simp only [blockBytes, List.flatMap_cons, blockContext, List.append_assoc] at eq
      have first := (split64 eq).1
      have count := congrArg UInt64.toNat last
      rw [lastNumber_eq a as pa, lastNumber_eq b bs pb, first] at count
      exact congrArg Nat.succ (Nat.add_left_cancel count)

/-- All six fields of a single 60-byte context. -/
structure SameContext (a b : Block) : Prop where
  number : a.number = b.number
  timestamp : a.timestamp = b.timestamp
  fee : a.baseFee.getD 0 = b.baseFee.getD 0
  gas : a.gasLimit = b.gasLimit
  total : a.transactions.length = b.transactions.length
  l1 : (messages a).length = (messages b).length

theorem contextFields {a b : Block} (ca : a.transactions.length < 65536)
    (cb : b.transactions.length < 65536) (eq : blockContext a = blockContext b) :
    SameContext a b := by
  simp only [blockContext, List.append_assoc] at eq
  obtain ⟨number, tail⟩ := split64 eq
  obtain ⟨timestamp, tail⟩ := split64 tail
  have feeBound (n : UInt64) : n.toNat < 256 ^ 32 :=
    Nat.lt_trans n.toNat_lt (by decide)
  obtain ⟨fee, tail⟩ := splitBE (w := 32) (feeBound _) (feeBound _) tail
  obtain ⟨gas, tail⟩ := split64 tail
  obtain ⟨total, l1⟩ := splitBE (w := 2) ca cb tail
  have bound (x : Block) (h : x.transactions.length < 65536) :
      (messages x).length < 65536 :=
    Nat.lt_of_le_of_lt (List.length_filterMap_le _ _) h
  exact ⟨number, timestamp, UInt64.toNat_inj.mp fee, gas, total,
    be_injective (w := 2) (bound a ca) (bound b cb) l1⟩

end Morph
