import Model.Guest

namespace Morph.Bridge

/-- The outer option is failure. The inner option is the expected queue index.
A successful increment is representable in u64 by the explicit bound. -/
def advance (expected : Option Nat) (m : Message) : Option (Option Nat) :=
  if expected.all (fun n => m.queueIndex.toNat == n) && m.queueIndex < 0xffffffffffffffff
  then some (some (m.queueIndex.toNat + 1)) else none

/-- The L2 flag resets per block. Only the expected queue index escapes. -/
def scan (over : Bool) (expected : Option Nat) : List Tx → Option (Option Nat)
  | [] => some expected
  | .l2 _ :: ts => scan true expected ts
  | .l1 m :: ts =>
    if over then none else (advance expected m).bind (fun next => scan false next ts)

def scanBlock (expected : Option Nat) (b : Block) := scan false expected b.transactions

private def ordered (over : Bool) (ts : List Tx) : Bool :=
  let rest := if over then ts else ts.dropWhile (·.message.isSome)
  rest.all (·.localTx.isSome)

private theorem scan_eq (ts : List Tx) (over : Bool) (q : Option Nat) :
    scan over q ts =
      if ordered over ts then (ts.filterMap Tx.message).foldlM advance q else none := by
  induction ts generalizing q over with
  | nil => cases over <;> rfl
  | cons t ts ih =>
    cases t with
    | l2 t =>
      rw [scan, ih]
      cases over <;> rfl
    | l1 m =>
      cases over with
      | true => rfl
      | false =>
        have order : ordered false (.l1 m :: ts) = ordered false ts := rfl
        rw [order, scan, List.filterMap_cons]
        simp only [Tx.message, List.foldlM_cons, Bool.false_eq_true, ↓reduceIte, ih,
          Option.bind_eq_bind]
        cases advance q m <;> cases ordered false ts <;> rfl

private theorem blocks_eq (bs : List Block) (q : Option Nat) :
    bs.foldlM scanBlock q =
      if bs.all l1First then (bs.flatMap messages).foldlM advance q else none := by
  induction bs generalizing q with
  | nil => rfl
  | cons b bs ih =>
    have single : scanBlock q b =
        if l1First b then (messages b).foldlM advance q else none :=
      scan_eq b.transactions false q
    rw [List.foldlM_cons, single, List.all_cons, List.flatMap_cons, List.foldlM_append]
    simp only [ih, Option.bind_eq_bind]
    cases l1First b <;> cases bs.all l1First <;> cases (messages b).foldlM advance q <;> rfl

private theorem messages_eq (ms : List Message) (q : Option Nat) :
    (ms.foldlM advance q).isSome =
      (ms.head?.all (fun m => q.all (fun n => m.queueIndex.toNat == n)) &&
       ms.all (fun m => m.queueIndex < 0xffffffffffffffff) &&
       (adjacent ms).all (fun p => consecutive p.1 p.2)) := by
  induction ms generalizing q with
  | nil => rfl
  | cons m ms ih =>
    rw [List.foldlM_cons]
    simp only [advance, Option.bind_eq_bind, List.head?_cons, Option.all_some, List.all_cons]
    split
    · rename_i ok
      obtain ⟨expect, bound⟩ := Bool.and_eq_true_iff.mp ok
      rw [Option.bind_some, ih, expect, bound]
      cases ms with
      | nil => rfl
      | cons n ms =>
        simp only [adjacent, List.tail_cons, List.zip_cons_cons, List.all_cons, consecutive,
          List.head?_cons, Option.all_some, Bool.true_and, Bool.and_assoc, Bool.and_left_comm]
    · rename_i fail
      simp only [Option.bind_none, Option.isSome_none, ← Bool.and_assoc,
        Bool.eq_false_iff.mpr fail, Bool.false_and]

theorem queueEq (bs : List Block) :
    (bs.foldlM scanBlock none).isSome =
      (bs.all l1First && (bs.flatMap messages).all (fun m => m.queueIndex < 0xffffffffffffffff) &&
        (adjacent (bs.flatMap messages)).all (fun p => consecutive p.1 p.2)) := by
  rw [blocks_eq]
  cases bs.all l1First with
  | false => rfl
  | true =>
    simp only [↓reduceIte, messages_eq, Bool.true_and]
    cases (bs.flatMap messages).head? <;> rfl

end Morph.Bridge
