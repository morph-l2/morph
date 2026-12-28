import Proofs.Guest
import Proofs.Binding
import Proofs.Transactions

namespace Morph

variable {r : Rules} {o : Ops} {p : Primitives} {encode : Encoder}

def ExecutionChecks (encode : Encoder) (bs : List Block) : Prop :=
  ∀ b ∈ bs, validHeader b = true ∧ preExecution encode (mainnetFork b.timestamp) b = true

/-- A local executor contract suffices even if the raw headers differ. -/
theorem sameReplay (step : ExecutionCongruent r encode) (s : r.State)
    {as bs : List Block} (ca : ExecutionChecks encode as) (cb : ExecutionChecks encode bs)
    (views : as.map (executionView encode) = bs.map (executionView encode)) :
    replay r s as = replay r s bs := by
  induction as generalizing s bs with
  | nil => cases bs <;> simp_all only [List.map_nil, List.map_cons, reduceCtorEq]
  | cons a as ih =>
    cases bs with
    | nil => simp at views
    | cons b bs =>
      obtain ⟨ha, pa⟩ := ca a (.head _)
      obtain ⟨hb, pb⟩ := cb b (.head _)
      obtain ⟨head, rest⟩ := List.cons.inj views
      change replay r (r.step s a.toBlockData) as = replay r (r.step s b.toBlockData) bs
      rw [step s a b ha hb pa pb head]
      exact ih _ (fun x hx => ca x (.tail _ hx)) (fun y hy => cb y (.tail _ hy)) rest

/-- Project the P2 statement onto its execution obligations. -/
private theorem checkedBlocks {i : ExecutorInput} {s : r.State} {d : Word}
    (ok : Spec.Committed r p encode i s d) :
    i.evm.blocks ≠ [] ∧ BlockChecks i.evm.blocks ∧ ExecutionChecks encode i.evm.blocks := by
  obtain ⟨da, checks, pre, _, _, _, last, _⟩ := ok
  refine ⟨?_, fun b hb => ⟨da.2.1 b hb, checks.2.1 b hb⟩,
    fun b hb => ⟨(checks.2.1 b hb).1, pre b hb⟩⟩
  intro empty
  rw [empty] at last
  cases last

/-- The digest is reconstructed in the forward direction only. -/
private theorem digestEq {i : ExecutorInput} {s : r.State} {d : Word}
    (ok : Spec.Committed r p encode i s d) :
    let final := replay r s i.evm.blocks
    d = p.keccak (Spec.packed (r.root s) (r.root final)
      (r.storage final 0x5300000000000000000000000000000000000001 33)
      (commitments p i).data (commitments p i).blobs) := by
  obtain ⟨_, _, _, _, _, _, last, digest⟩ := ok
  simpa only [commitments, lastNumber, last, Option.map_some, Option.getD_some] using digest

theorem sameCommittedReplay (step : ExecutionCongruent r encode)
    {a b : ExecutorInput} {s : r.State} {da db : Word}
    (same : commitments p a = commitments p b)
    (binding : Binding p a b) (frame : TxFraming encode a.evm.blocks b.evm.blocks)
    (ca : Spec.Committed r p encode a s da) (cb : Spec.Committed r p encode b s db) :
    replay r s a.evm.blocks = replay r s b.evm.blocks ∧ da = db ∧
    ∀ n, replay r s (a.evm.blocks.take n) = replay r s (b.evm.blocks.take n) := by
  obtain ⟨na, checksA, execA⟩ := checkedBlocks ca
  obtain ⟨nb, checksB, execB⟩ := checkedBlocks cb
  have hashA := digestEq ca
  have hashB := digestEq cb
  obtain ⟨availableA, batchA, _, _, countA, _⟩ := ca
  obtain ⟨availableB, batchB, _, _, countB, _⟩ := cb
  obtain ⟨last, msgs⟩ := sameDataHashMessages binding (congrArg Commitments.data same)
    countA countB
  have bytes := sameBlobInputBytes binding (congrArg Commitments.blobs same) availableA availableB
  obtain ⟨contexts, stream⟩ := sameBlockContexts na nb batchA.1 batchB.1 last bytes
  have views := sameExecutionViews checksA checksB frame contexts msgs stream
  have replayEq := sameReplay step s execA execB views
  refine ⟨replayEq, by rw [hashA, hashB, replayEq, same], ?_⟩
  intro n
  apply sameReplay step s
  · exact fun x hx => execA x (List.mem_of_mem_take hx)
  · exact fun y hy => execB y (List.mem_of_mem_take hy)
  · rw [List.map_take, List.map_take, views]

private theorem rootsExist {i : ExecutorInput} {pi : Bytes}
    (ok : guest o p i = some pi) : ∃ x, executeRoots o i.evm = some x := by
  simp only [guest, verify, Option.map_eq_some_iff, verifyBatch, verifyEvm,
    Option.bind_eq_bind, Option.bind_eq_some_iff] at ok
  obtain ⟨_, ⟨_, ⟨_, _, _, _, _, ⟨_, _, roots, exec, _⟩, _⟩, _⟩, _⟩ := ok
  exact ⟨roots, exec⟩

theorem witnessIndependence {rel : Relations r o} (c : Contracts rel)
    (neutral : EmptyNeutral r o) (step : ExecutionCongruent r o.encode) (primitives : Primitives) :
    WitnessIndependence r o primitives := by
  intro a b piA piB mainA mainB start same binding frame runA runB
  obtain ⟨s, auth, prevA⟩ := start
  have prevB : b.evm.prevStateRoot = r.root s :=
    (congrArg Commitments.prev same).symm.trans prevA
  have sound := guestSound c neutral primitives
  obtain ⟨_, _, rfl, ca⟩ := sound a s piA mainA auth prevA runA
  obtain ⟨_, _, rfl, cb⟩ := sound b s piB mainB auth prevB runB
  obtain ⟨eq, digest, _⟩ := sameCommittedReplay step same binding frame ca cb
  refine ⟨?_, congrArg wordBytes digest⟩
  obtain ⟨x, execA⟩ := rootsExist runA
  obtain ⟨y, execB⟩ := rootsExist runB
  obtain ⟨_, _, _, px, wx⟩ := finalRoots c neutral _ s x mainA auth prevA execA
  obtain ⟨_, _, _, py, wy⟩ := finalRoots c neutral _ s y mainB auth prevB execB
  rw [eq] at px wx
  have roots : x = y := by
    cases x
    cases y
    exact (Roots.mk.injEq ..).mpr ⟨px.trans py.symm, wx.trans wy.symm⟩
  exact ⟨x, execA, roots.symm ▸ execB⟩

end Morph
