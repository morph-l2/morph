import Bridge.Extracted

namespace Morph.Bridge

private theorem checkedMap {α β : Type} (run : α → Option β) (ok : α → Bool) (out : α → β)
    (one : ∀ a, run a = if ok a then some (out a) else none) (xs : List α) :
    xs.mapM run = if xs.all ok then some (xs.map out) else none := by
  induction xs with
  | nil => rfl
  | cons x xs ih =>
    rw [List.mapM_cons, one, ih, List.all_cons]
    cases ok x <;> cases xs.all ok <;> rfl

theorem rawEq (p : Primitives) (b : BlobInfo) :
    Extracted.raw p b =
      if verifyRaw p b then some (versionedHash p b, scalarBytes b) else none := by
  simp only [Extracted.raw, verifyRaw, guard, Bool.and_eq_true, decide_eq_true_eq, ← and_assoc]
  split
  · rename_i valid
    simp only [valid, true_and]
    split <;> split <;> simp_all <;> rfl
  · rename_i bad
    simp only [bad, false_and, ↓reduceIte]
    rfl

theorem blobsEq (p : Primitives) (infos : List BlobInfo) :
    Extracted.blobs p infos = verifyBlobs p infos := by
  simp only [Extracted.blobs, checkedMap _ _ _ (rawEq p), verifyBlobs]
  split <;> simp [List.flatMap_map, Function.comp_def]

theorem rowEq (enc : Encoder) (b : Block) :
    Extracted.row enc b =
      if fitsCount b.transactions.length then
        some (blockContext b, (localTxs b).flatMap enc) else none := by
  simp only [Extracted.row, blockContext, localTxs, messages, List.nil_append,
    Nat.zero_add, fitsCount, decide_eq_true_eq, guard]
  split <;> rfl

theorem encodeEq (enc : Encoder) (bs : List Block) :
    Extracted.encode enc bs = encodeBlocks enc bs := by
  have rows := checkedMap (Extracted.row enc) (fun b => fitsCount b.transactions.length)
    (fun b => (blockContext b, (localTxs b).flatMap enc)) (rowEq enc) bs
  simp only [Extracted.encode, rows, encodeBlocks]
  split <;> simp [List.flatMap_def, Function.comp_def]

end Morph.Bridge
