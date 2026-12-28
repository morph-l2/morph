import Bridge.Availability
import Bridge.Execution

namespace Morph.Bridge

variable (o : Ops) (p : Primitives)

theorem hashEq (b : BatchInfo) (hs : List Word) :
    Extracted.hashBatch p b hs =
      some (p.keccak (hs.flatMap wordBytes),
        p.keccak (b.preimage (p.keccak (hs.flatMap wordBytes)))) := by
  simp [Extracted.hashBatch, Extracted.pi, BatchInfo.preimage]

theorem dataEq (bs : List Block) :
    Extracted.dataHash p bs = calculateDataHash p bs := by
  simp only [Extracted.dataHash, Extracted.messageBytes, calculateDataHash, fitsCount,
    List.nil_append, List.flatMap_map, List.flatMap_assoc, Function.comp_def, messages, decide_eq_true_eq]
  rfl

private theorem guarded {α : Type} (q : Prop) [Decidable q] (x : Option α) :
    (do guard q; x) = if q then x else none := by
  unfold guard
  split <;> rfl

private theorem isSomeGuard {α : Type} (q : Prop) [Decidable q] (x : Option α) :
    (do guard q; x : Option α).isSome = (decide q && x.isSome) := by
  rw [guarded]
  split <;> simp_all

theorem precheckEq (env : Environment) (b : Block) :
    (Extracted.precheck o env b).isSome = o.precheck env b := by
  simp only [Extracted.precheck, Extracted.transactions, Extracted.payload, bind_assoc,
    pure_bind, Ops.precheck, preExecution]
  simp only [activeFields, isSomeGuard, satBound, Nat.zero_add]
  apply Bool.eq_iff_iff.mpr
  simp only [Bool.and_eq_true, decide_eq_true_eq, Option.pure_def, Option.isSome_some, and_true]
  rfl

theorem stepEq (id : UInt64) (h : o.Handle) (b : Block) :
    Extracted.step o id h b = executeBlock o id h b := by
  simp only [Extracted.step, precheckEq, guarded, executeBlock, compute]
  cases o.precheck (environment id b) b <;> simp
  split <;> simp only [Option.bind_assoc, Option.bind_some]

theorem foldEq (id : UInt64) (h : o.Handle) (bs : List Block) :
    bs.foldlM (Extracted.step o id) h = loop o id h bs := by
  induction bs generalizing h with
  | nil => rfl
  | cons b bs ih =>
    simp only [List.foldlM_cons, stepEq, ih, loop, Option.bind_eq_bind]

theorem executeEq (i : EvmInput) :
    Extracted.execute o p i = (do
      let roots ← executeRoots o i
      let data ← calculateDataHash p i.blocks
      return ⟨i.chainId, i.prevStateRoot, roots, data⟩) := by
  simp only [Extracted.execute, foldEq, Extracted.fromBlocks, dataEq,
    executeRoots, fromBlocks, bind_assoc, pure_bind]

private theorem guardBoth (a b : Bool) :
    (guard (a && b) : Option Unit) = (do guard a; guard b) := by
  cases a <;> cases b <;> rfl

theorem headerEq (b : Block) : (Extracted.header b).isSome = validHeader b := by
  simp only [Extracted.header, validHeader, isSomeGuard]
  cases b.baseFee <;> simp only [Option.bind_eq_bind, Option.bind_some, Option.bind_none]
  · simp
  simp only [← Option.bind_eq_bind, isSomeGuard]
  simp [Bool.and_assoc]

theorem parentEq (a b : Block) : (Extracted.parent a b).isSome = follows a b := by
  have delta (x y : Nat) : (if x < y then y - x else x - y) = max x y - min x y := by
    split <;> omega
  have natEq (x y : Nat) : ((x == y) = true) = (x = y) := Nat.beq_eq
  apply Bool.eq_iff_iff.mpr
  simp only [Extracted.parent, isSomeGuard, delta, follows, Bool.and_eq_true, decide_eq_true_eq,
    Option.pure_def, Option.isSome_some, and_true, and_assoc, natEq]
  exact ⟨And.right, fun h => ⟨h.1 ▸ b.number.toNat_lt, h⟩⟩

theorem orderEq (bs : List Block) :
    (Extracted.ordered bs).isSome =
      (bs.all l1First && (bs.flatMap messages).all (fun m => m.queueIndex < 0xffffffffffffffff) &&
        (adjacent (bs.flatMap messages)).all (fun p => consecutive p.1 p.2)) := by
  rw [← queueEq]
  simp only [Extracted.ordered]
  cases bs.foldlM scanBlock none <;> rfl

theorem evmEq (i : EvmInput) : Extracted.verifyEvm o p i = verifyEvm o p i := by
  simp only [Extracted.verifyEvm, executeEq, verifyEvm, validateBatch]
  simp only [orderEq, parentEq, headerEq]
  repeat erw [guardBoth]
  simp only [bind_assoc]

theorem batchEq (i : ExecutorInput) : Extracted.verifyBatch o p i = verifyBatch o p i := by
  simp only [Extracted.verifyBatch, blobsEq, encodeEq, evmEq, hashEq, verifyBatch, verifyDA,
    Option.bind_assoc, Option.pure_def, Option.bind_eq_bind, Option.bind_some]

/-- Equality includes rejection and is independent of the state and binding hypotheses. -/
theorem mainEq (i : ExecutorInput) : Extracted.main o p i = guest o p i := by
  simp only [Extracted.main, Extracted.verify, batchEq, guest, verify,
    Option.map_eq_bind, Option.bind_eq_bind, Function.comp_def]
  rfl

/-- Specialize P3 to the explicit configuration and per-envelope length checks. -/
theorem independence {r : Rules} {o : Ops} {rel : Relations r o}
    (c : Contracts rel) (neutral : EmptyNeutral r o) {run : r.State → Args → r.State}
    (impl : ImplementsArgs r o.encode run) {p : Primitives} {a b : ExecutorInput} {x y : Bytes}
    (ma : a.evm.chainId = 2818) (mb : b.evm.chainId = 2818)
    (start : ∃ s, r.authenticated s ∧ a.evm.prevStateRoot = r.root s)
    (same : commitments p a = commitments p b) (binding : Binding p a b)
    (sa : SizedEnvelopes o.encode a.evm.blocks) (sb : SizedEnvelopes o.encode b.evm.blocks)
    (ra : Extracted.main o p a = some x) (rb : Extracted.main o p b = some y) :
    (∃ roots, executeRoots o a.evm = some roots ∧ executeRoots o b.evm = some roots) ∧ x = y := by
  rw [mainEq] at ra rb
  exact witnessIndependence c neutral (congruent impl) p a b x y ma mb start same binding
    (framing sa sb) ra rb

end Morph.Bridge
