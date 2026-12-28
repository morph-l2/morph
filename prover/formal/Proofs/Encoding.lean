import Spec.Encoding

namespace Morph

@[simp] theorem be_length (w n : Nat) : (be w n).length = w := by simp [be]

private theorem be_succ (w n : Nat) :
    be (w + 1) n = be w (n / 256) ++ [UInt8.ofNat n] := by
  unfold be
  rw [List.range_succ, List.map_append]
  congr 1
  · apply List.map_congr_left
    intro i hi
    have bound := List.mem_range.mp hi
    rw [show w + 1 - 1 - i = (w - 1 - i) + 1 by omega, Nat.mul_add, Nat.mul_one,
      Nat.shiftRight_eq_div_pow, Nat.shiftRight_eq_div_pow, Nat.div_div_eq_div_mul,
      Nat.pow_add, Nat.mul_comm _ (2 ^ 8)]
  · simp

/-- The range check matters for counts, since be keeps only the low bytes. -/
theorem be_injective {w m n : Nat} (hm : m < 256 ^ w) (hn : n < 256 ^ w)
    (eq : be w m = be w n) : m = n := by
  induction w generalizing m n with
  | zero => simp at hm hn; omega
  | succ w ih =>
    rw [be_succ, be_succ] at eq
    obtain ⟨hi, lo⟩ := List.append_inj eq (by simp)
    rw [Nat.pow_succ] at hm hn
    have div := ih ((Nat.div_lt_iff_lt_mul (by decide)).mpr hm)
      ((Nat.div_lt_iff_lt_mul (by decide)).mpr hn) hi
    have rem := congrArg UInt8.toNat (List.cons.inj lo).1
    change m % 256 = n % 256 at rem
    omega

theorem wordBytes_injective {a b : Word} (eq : wordBytes a = wordBytes b) : a = b :=
  BitVec.toNat_inj.mp (be_injective a.isLt b.isLt (w := 32) eq)

theorem splitBE {w m n : Nat} {x y : Bytes} (hm : m < 256 ^ w) (hn : n < 256 ^ w)
    (eq : be w m ++ x = be w n ++ y) : m = n ∧ x = y := by
  obtain ⟨h, rest⟩ := List.append_inj eq (by simp)
  exact ⟨be_injective hm hn h, rest⟩

theorem split64 {a b : UInt64} {x y : Bytes}
    (eq : be 8 a.toNat ++ x = be 8 b.toNat ++ y) : a = b ∧ x = y := by
  obtain ⟨h, rest⟩ := splitBE (w := 8) a.toNat_lt b.toNat_lt eq
  exact ⟨UInt64.toNat_inj.mp h, rest⟩

theorem splitWord {a b : Word} {x y : Bytes}
    (eq : wordBytes a ++ x = wordBytes b ++ y) : a = b ∧ x = y := by
  obtain ⟨h, rest⟩ := List.append_inj eq (by simp [wordBytes])
  exact ⟨wordBytes_injective h, rest⟩

end Morph
