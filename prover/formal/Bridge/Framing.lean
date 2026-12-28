import Security.Binding

namespace Morph.Bridge

def fromBE (bs : Bytes) : Nat :=
  bs.foldl (fun n b => n * 256 + b.toNat) 0

/-- Read only an RLP list length, including the list header and any type/version bytes.
A missing length byte fails. Canonical field decoding belongs to the codec. -/
def listSize (extra : Nat) (tag : UInt8) (rest : Bytes) : Option Nat :=
  if tag.toNat < 0xc0 then none
  else if tag.toNat < 0xf8 then some (extra + 1 + (tag.toNat - 0xc0))
  else
    let width := tag.toNat - 0xf7
    if width ≤ rest.length then some (extra + 1 + width + fromBE (rest.take width))
    else none

def typedSize (extra : Nat) : Bytes → Option Nat
  | [] => none
  | tag :: rest => listSize extra tag rest

/-- Legacy, EIP-2930/1559/7702 and Morph V0, V1, V2. L1 is a separate projection. -/
def envelopeSize : Bytes → Option Nat
  | [] => none
  | tag :: rest =>
    if Nat.beq tag.toNat 1 || Nat.beq tag.toNat 2 || Nat.beq tag.toNat 4 then typedSize 1 rest
    else if Nat.beq tag.toNat 0x7f then
      match rest with
      | [] => none
      | v :: tail =>
        if Nat.beq v.toNat 1 || Nat.beq v.toNat 2 then typedSize 2 tail else listSize 1 v tail
    else listSize 0 tag rest

private theorem listSize_append {k n : Nat} {t : UInt8} {xs : Bytes}
    (ok : listSize k t xs = some n) (ys : Bytes) : listSize k t (xs ++ ys) = some n := by
  unfold listSize at *
  split <;> rename_i h <;> simp only [h, ↓reduceIte] at ok
  · contradiction
  split <;> rename_i short <;> simp only [short, ↓reduceIte] at ok
  · exact ok
  dsimp only at *
  split at ok
  · rename_i bound
    rw [ite_eq_left (Nat.le_trans bound (by rw [List.length_append]; exact Nat.le_add_right _ _)),
      List.take_append_of_le_length bound]
    exact ok
  · contradiction

private theorem typedSize_append {k n : Nat} {xs : Bytes}
    (ok : typedSize k xs = some n) (ys : Bytes) : typedSize k (xs ++ ys) = some n := by
  cases xs with
  | nil => contradiction
  | cons => exact listSize_append ok ys

theorem envelopeSize_append {xs : Bytes} {n : Nat} (ok : envelopeSize xs = some n)
    (ys : Bytes) : envelopeSize (xs ++ ys) = some n := by
  cases xs with
  | nil => contradiction
  | cons t ts =>
    simp only [List.cons_append, envelopeSize] at *
    split <;> rename_i h <;> simp only [h, ↓reduceIte] at ok
    · exact typedSize_append ok ys
    split <;> rename_i m <;> simp only [m, ↓reduceIte] at ok
    · cases ts with
      | nil => contradiction
      | cons v tail =>
        simp only [List.cons_append] at *
        split <;> rename_i ver <;> simp only [ver, ↓reduceIte] at ok
        · exact typedSize_append ok ys
        · exact listSize_append ok ys
    · exact listSize_append ok ys

def SizedEnvelopes (encode : Encoder) (bs : List Block) : Prop :=
  ∀ t ∈ bs.flatMap localTxs, envelopeSize (encode t) = some (encode t).length

/-- Reduce pairwise framing to one executable length check per envelope. -/
theorem framing {encode : Encoder} {as bs : List Block}
    (a : SizedEnvelopes encode as) (b : SizedEnvelopes encode bs) : TxFraming encode as bs := by
  intro x hx y hy u v eq
  have len := envelopeSize_append (a x hx) u
  rw [eq, envelopeSize_append (b y hy) v] at len
  exact List.append_inj_left eq (Option.some.inj len).symm

end Morph.Bridge
