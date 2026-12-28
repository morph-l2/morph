import Security.Theorems

namespace Morph

variable {r : Rules} {o : Ops} {rel : Relations r o}

/-- Invert the two checks without appealing to any trusted interface. -/
private theorem blockChecks {id : UInt64} {h next : o.Handle} {b : Block}
    (ok : executeBlock o id h b = some next) :
    o.precheck (environment id b) b = true ∧ compute o id h b = some (next, b.stateRoot) := by
  unfold executeBlock at ok
  split at ok
  case isFalse => contradiction
  case isTrue valid =>
    simp only [Option.bind_eq_bind, Option.bind_eq_some_iff] at ok
    obtain ⟨⟨after, root⟩, run, eq⟩ := ok
    change (if root = b.stateRoot then some after else none) = some next at eq
    split at eq
    case isFalse => contradiction
    case isTrue matchesRoot =>
      cases eq
      exact ⟨valid, matchesRoot ▸ run⟩

/-- An empty block preserves both the sparse state and the code index.
This is about the implementation path and needs no protocol premise. -/
theorem emptyBlock {id : UInt64} {h next : o.Handle} {b : Block}
    (empty : b.transactions.isEmpty = true) (ok : executeBlock o id h b = some next) :
    next = h ∧ b.stateRoot = o.currentRoot h.state := by
  have run := (blockChecks ok).2
  simp only [compute, empty, ↓reduceIte] at run
  exact Prod.mk.inj (Option.some.inj run).symm

variable (c : Contracts rel) (neutral : EmptyNeutral r o)
include c neutral

theorem blockSound {h next : o.Handle} {s : r.State} {b : Block}
    (init : rel.live h s) (ok : executeBlock o 2818 h b = some next) :
    rel.live next (r.step s b.toBlockData) ∧
    b.stateRoot = r.root (r.step s b.toBlockData) ∧ checked o b := by
  obtain ⟨valid, run⟩ := blockChecks ok
  change checked o b at valid
  cases empty : b.transactions.isEmpty with
  | true =>
    obtain ⟨rfl, header⟩ := emptyBlock empty ok
    rw [neutral s b valid empty]
    exact ⟨init, header.trans (c.current _ _ init.1), valid⟩
  | false =>
    simp only [compute, empty, Bool.false_eq_true, ↓reduceIte, Option.bind_eq_bind,
      Option.bind_eq_some_iff] at run
    obtain ⟨bundle, exec, ⟨state, root⟩, applied, eq⟩ := run
    cases eq
    have update := c.execute h s b bundle init valid empty exec
    obtain ⟨rep, header⟩ := c.apply _ _ _ _ _ _ init.1 update applied
    exact ⟨⟨rep, c.extend _ _ _ _ init.2 update⟩, header, valid⟩

theorem prefixSound : PrefixSound rel := by
  intro start s bs final init ok
  induction bs generalizing start s with
  | nil =>
    simp only [loop, Option.some.injEq] at ok
    subst final
    refine ⟨init, ?_, by simp⟩
    intro pre b rest eq
    cases pre <;> cases eq
  | cons b bs ih =>
    rw [loop] at ok
    obtain ⟨next, hb, ht⟩ := Option.bind_eq_some_iff.mp ok
    obtain ⟨hn, header, valid⟩ := blockSound c neutral init hb
    obtain ⟨hf, headers, checks⟩ := ih _ _ hn ht
    refine ⟨hf, ?_, List.forall_mem_cons.mpr ⟨valid, checks⟩⟩
    intro pre x rest eq
    cases pre with
    | nil =>
      cases eq
      exact header
    | cons y ys =>
      obtain ⟨rfl, tail⟩ := List.cons.inj eq
      exact headers ys x rest tail

end Morph
