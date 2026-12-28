import Security.Binding
import Proofs.Encoding

namespace Morph

/-- Split fixed-width words in order, using a local implication for each pair.
Lists of different length cannot have the same encoding. -/
theorem splitWords {α β : Type} (hash : α → Word) (project : α → β)
    {xs ys : List α}
    (bind : ∀ x ∈ xs, ∀ y ∈ ys, hash x = hash y → project x = project y)
    (eq : xs.flatMap (wordBytes ∘ hash) = ys.flatMap (wordBytes ∘ hash)) :
    xs.map project = ys.map project := by
  induction xs generalizing ys with
  | nil =>
    cases ys with
    | nil => rfl
    | cons y ys =>
      have := congrArg List.length eq
      simp only [List.flatMap_nil, List.flatMap_cons, List.length_nil, List.length_append,
        Function.comp_apply, wordBytes, be_length] at this
      exact False.elim ((Nat.ne_of_gt (Nat.add_pos_left (by decide : 0 < 32) _)) this.symm)
  | cons x xs ih =>
    cases ys with
    | nil =>
      have := congrArg List.length eq
      simp only [List.flatMap_nil, List.flatMap_cons, List.length_nil, List.length_append,
        Function.comp_apply, wordBytes, be_length] at this
      exact False.elim ((Nat.ne_of_gt (Nat.add_pos_left (by decide : 0 < 32) _)) this)
    | cons y ys =>
      simp only [List.flatMap_cons, Function.comp_apply] at eq
      obtain ⟨head, tail⟩ := splitWord eq
      rw [List.map_cons, List.map_cons, bind x (.head _) y (.head _) head]
      exact congrArg _ (ih (fun u hu v hv => bind u (.tail _ hu) v (.tail _ hv)) tail)

variable {p : Primitives} {a b : ExecutorInput}

theorem sameDataHashMessages (binding : Binding p a b)
    (same : (commitments p a).data = (commitments p b).data)
    (ca : (a.evm.blocks.flatMap messages).length < 65536)
    (cb : (b.evm.blocks.flatMap messages).length < 65536) :
    lastNumber a.evm.blocks = lastNumber b.evm.blocks ∧
    a.evm.blocks.flatMap messages = b.evm.blocks.flatMap messages := by
  have eq := binding.data same
  simp only [Spec.dataPreimage, List.append_assoc] at eq
  obtain ⟨last, rest⟩ := split64 eq
  obtain ⟨_, hashes⟩ := splitBE (w := 2) ca cb rest
  refine ⟨last, ?_⟩
  have msgs := splitWords (messageHash p) id (xs := a.evm.blocks.flatMap messages)
    (ys := b.evm.blocks.flatMap messages) (fun x hx y hy h =>
      binding.rlp x hx y hy (List.cons.inj (binding.message x hx y hy h)).2) hashes
  simpa using msgs

theorem sameBlobInputBytes {encode : Encoder} (binding : Binding p a b)
    (same : (commitments p a).blobs = (commitments p b).blobs)
    (da : Available p encode a) (db : Available p encode b) :
    blockBytes encode a.evm.blocks = blockBytes encode b.evm.blocks := by
  have payload : a.blobs.map scalarBytes = b.blobs.map scalarBytes := by
    apply splitWords (versionedHash p) scalarBytes _ (binding.blobs same)
    intro x hx y hy eq
    have data := binding.kzg x hx y hy (da.1 x hx) (db.1 y hy)
      (binding.versioned x hx y hy eq)
    unfold scalarBytes
    rw [data]
  have stream : a.blobs.flatMap scalarBytes = b.blobs.flatMap scalarBytes := by
    rw [List.flatMap_def, List.flatMap_def, payload]
  have dec := da.2.2
  rw [stream, db.2.2] at dec
  exact (Option.some.inj dec).symm

end Morph
