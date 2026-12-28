import Proofs.Execute

namespace Morph

variable {r : Rules} {o : Ops} {rel : Relations r o}
  (c : Contracts rel) (neutral : EmptyNeutral r o)

include c neutral

/-- Derive the post root from the final header and the withdrawal root from
the live handle. The two paths meet at the same replay of all blocks. -/
theorem finalRoots : FinalRoots r o := by
  intro input s result main auth prev ok
  simp only [executeRoots, main, prev, fromBlocks, Option.bind_eq_bind,
    Option.bind_eq_some_iff] at ok
  obtain ⟨sparse, initialized, live, run, last, hl, w, read, fields⟩ := ok
  cases fields
  have start := c.init s _ sparse auth initialized
  obtain ⟨hf, headers, checks⟩ := prefixSound c neutral _ s _ live
    ⟨start, c.index _⟩ run
  refine ⟨?_, checks, headers, ?_, c.read _ _ _ _ _ hf.1 read⟩
  · intro e
    rw [e] at hl
    cases hl
  · obtain ⟨pre, eq⟩ := List.getLast?_eq_some_iff.mp hl
    have header := headers pre last [] eq
    rw [eq]
    simp only [replay, List.map_append, List.foldl_append]
    exact header

theorem sameDataRoots : SameDataRoots r o := by
  intro a b s x y mainA mainB auth prevA prevB data runA runB
  obtain ⟨_, _, _, px, wx⟩ := finalRoots c neutral a s x mainA auth prevA runA
  obtain ⟨_, _, _, py, wy⟩ := finalRoots c neutral b s y mainB auth prevB runB
  have same : replay r s a.blocks = replay r s b.blocks := by
    unfold replay
    rw [data]
  rw [same] at px wx
  cases x
  cases y
  exact Roots.mk.injEq .. |>.mpr ⟨px.trans py.symm, wx.trans wy.symm⟩

end Morph
