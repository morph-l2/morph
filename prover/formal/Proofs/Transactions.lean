import Proofs.Blocks
import Security.Binding

namespace Morph

/-- Consume exactly one block's L2 transactions. Only the leading envelopes
need to be framed. All bytes for later blocks are carried as an arbitrary suffix. -/
theorem splitTransactions {encode : Encoder} {xs ys : List L2Tx} {u v : Bytes}
    (frame : ∀ x ∈ xs, ∀ y ∈ ys, ∀ s t : Bytes,
      encode x ++ s = encode y ++ t → encode x = encode y)
    (len : xs.length = ys.length)
    (eq : xs.flatMap encode ++ u = ys.flatMap encode ++ v) :
    xs.map encode = ys.map encode ∧ u = v := by
  induction xs generalizing ys with
  | nil =>
    cases ys with
    | nil => exact ⟨rfl, by simpa using eq⟩
    | cons => exact False.elim (Nat.succ_ne_zero _ len.symm)
  | cons x xs ih =>
    cases ys with
    | nil => exact False.elim (Nat.succ_ne_zero _ len)
    | cons y ys =>
      simp only [List.flatMap_cons, List.append_assoc] at eq
      have head := frame x (.head _) y (.head _) _ _ eq
      rw [head] at eq
      obtain ⟨rest, suffix⟩ := ih
        (fun a ha b hb => frame a (.tail _ ha) b (.tail _ hb))
        (Nat.succ.inj len) (List.append_cancel_left eq)
      exact ⟨by rw [List.map_cons, List.map_cons, head, rest], suffix⟩

private theorem txCount {a : Block} (h : Canonical a) :
    a.transactions.length = (messages a).length + (localTxs a).length := by
  simpa only [List.length_append, List.length_map] using congrArg List.length h

theorem sameTransactionStreams {encode : Encoder} {a b : Block}
    (oa : Canonical a) (ob : Canonical b)
    (l1 : messages a = messages b)
    (l2 : (localTxs a).map encode = (localTxs b).map encode) :
    a.transactions.map (txView encode) = b.transactions.map (txView encode) := by
  rw [oa, ob, List.map_append, List.map_append, l1]
  have localEq := congrArg (List.map TxView.l2) l2
  simp only [List.map_map] at localEq ⊢
  exact congrArg (_ ++ ·) localEq

private theorem fixedHeader {a : Block} (h : validHeader a = true) :
    a.mixHash.getD 0 = 0 ∧ a.difficulty = 0 := by
  simp only [validHeader, Bool.and_eq_true, decide_eq_true_eq] at h
  exact h.1.1.1

def BlockChecks (bs : List Block) : Prop :=
  ∀ b ∈ bs, b.transactions.length < 65536 ∧ validHeader b = true ∧ Canonical b

/-- Split L1 by the committed count and L2 by the remaining count. Canonical
order then determines the interleaving, including blocks with an empty section. -/
theorem sameExecutionViews {encode : Encoder} {as bs : List Block}
    (ca : BlockChecks as) (cb : BlockChecks bs) (frame : TxFraming encode as bs)
    (contexts : as.map blockContext = bs.map blockContext)
    (msgs : as.flatMap messages = bs.flatMap messages)
    (stream : (as.flatMap localTxs).flatMap encode = (bs.flatMap localTxs).flatMap encode) :
    as.map (executionView encode) = bs.map (executionView encode) := by
  induction as generalizing bs with
  | nil => cases bs <;> simp_all only [List.map_nil, List.map_cons, reduceCtorEq]
  | cons a as ih =>
    cases bs with
    | nil => simp at contexts
    | cons b bs =>
      obtain ⟨ha, va, oa⟩ := ca a (.head _)
      obtain ⟨hb, vb, ob⟩ := cb b (.head _)
      obtain ⟨head, rest⟩ := List.cons.inj contexts
      have ctx := contextFields ha hb head
      obtain ⟨l1, laterMsgs⟩ := List.append_inj (s₁ := messages a) (s₂ := messages b)
        (t₁ := as.flatMap messages) (t₂ := bs.flatMap messages) msgs ctx.l1
      have count : (localTxs a).length = (localTxs b).length := by
        have h := ctx.total
        rw [txCount oa, txCount ob, l1] at h
        exact Nat.add_left_cancel h
      simp only [TxFraming, List.flatMap_cons] at frame
      simp only [List.flatMap_cons, List.flatMap_append] at stream
      obtain ⟨l2, laterBytes⟩ := splitTransactions
        (fun x hx y hy => frame x (List.mem_append_left _ hx) y (List.mem_append_left _ hy))
        count stream
      have txs := sameTransactionStreams oa ob l1 l2
      have view : executionView encode a = executionView encode b := by
        unfold executionView
        rw [ctx.number, ctx.timestamp, ctx.fee, ctx.gas, txs, (fixedHeader va).1,
          (fixedHeader vb).1, (fixedHeader va).2, (fixedHeader vb).2]
      have tail := ih (bs := bs) (fun x hx => ca x (.tail _ hx)) (fun y hy => cb y (.tail _ hy))
        (fun x hx y hy => frame x (List.mem_append_right _ hx) y (List.mem_append_right _ hy))
        rest laterMsgs laterBytes
      rw [List.map_cons, List.map_cons, view, tail]

end Morph
