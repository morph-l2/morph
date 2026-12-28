import Proofs.Roots

namespace Morph

variable {p : Primitives} {encode : Encoder} {input : ExecutorInput}

private theorem guardOk {q : Prop} [Decidable q] {u : Unit}
    (ok : (guard q : Option Unit) = some u) : q := by
  unfold guard at ok
  split at ok
  · assumption
  · contradiction

theorem daSound {hashes : List Word} (ok : verifyDA p encode input = some hashes) :
    Available p encode input ∧ hashes = input.blobs.map (versionedHash p) := by
  simp only [verifyDA, Option.bind_eq_bind, Option.bind_eq_some_iff] at ok
  obtain ⟨⟨hs, compressed⟩, blobs, _, _, decoded, dec, encoded, enc, _, cmp, out⟩ := ok
  unfold verifyBlobs at blobs
  split at blobs
  case isFalse => contradiction
  case isTrue accepted =>
    cases blobs
    cases out
    unfold encodeBlocks at enc
    split at enc
    case isFalse => contradiction
    case isTrue counts =>
      cases enc
      refine ⟨⟨?_, ?_, ?_⟩, rfl⟩
      · intro info mem
        have h := List.all_eq_true.mp accepted info mem
        simpa only [ValidBlob, verifyRaw, Bool.and_eq_true, decide_eq_true_eq,
          and_assoc] using h
      · exact fun b mem => of_decide_eq_true (List.all_eq_true.mp counts b mem)
      · rw [guardOk cmp] at dec
        unfold blockBytes
        rw [List.flatMap_assoc, List.flatMap_def (f := blockContext)]
        exact dec

private theorem onlyLocal (ts : List Tx) (ok : ts.all (·.localTx.isSome) = true) :
    ts.filterMap Tx.message = [] ∧ ts = (ts.filterMap Tx.localTx).map Tx.l2 := by
  induction ts with
  | nil => exact ⟨rfl, rfl⟩
  | cons t ts ih =>
    obtain ⟨head, tail⟩ := Bool.and_eq_true_iff.mp (List.all_cons ▸ ok)
    cases t with
    | l1 => contradiction
    | l2 tx =>
      obtain ⟨noneLeft, locals⟩ := ih tail
      exact ⟨noneLeft, congrArg (Tx.l2 tx :: ·) locals⟩

/-- The two ordered projections determine the original transaction list. -/
theorem canonicalOrder {b : Block} (ok : l1First b = true) : Canonical b := by
  unfold l1First at ok
  unfold Canonical messages localTxs
  generalize b.transactions = ts at ok ⊢
  induction ts with
  | nil => rfl
  | cons t ts ih =>
    cases t with
    | l1 m => exact congrArg (Tx.l1 m :: ·) (ih ok)
    | l2 t =>
      obtain ⟨empty, eq⟩ := onlyLocal (Tx.l2 t :: ts) ok
      rw [empty]
      exact eq

theorem validateSound {bs : List Block} (ok : validateBatch bs = true) : BatchChecks bs := by
  simp only [validateBatch, Bool.and_eq_true, List.all_eq_true, decide_eq_true_eq] at ok
  obtain ⟨⟨⟨⟨⟨_, parents⟩, headers⟩, order⟩, indices⟩, pairs⟩ := ok
  exact ⟨parents, fun b mem => ⟨headers b mem, canonicalOrder (order b mem)⟩, indices, pairs⟩

theorem dataSound {bs : List Block} {data : Word} (ok : calculateDataHash p bs = some data) :
    (bs.flatMap messages).length < 65536 ∧
    ∃ last, bs.getLast? = some last ∧ data = Spec.dataHash p last.number (bs.flatMap messages) := by
  simp only [calculateDataHash, Option.bind_eq_bind, Option.bind_eq_some_iff] at ok
  obtain ⟨last, hl, _, count, result⟩ := ok
  cases result
  refine ⟨of_decide_eq_true (guardOk count), last, hl, ?_⟩
  rw [List.flatMap_map]
  rfl

theorem packedLength (prev post withdrawal data blobs : Word) :
    (Spec.packed prev post withdrawal data blobs).length = 200 := by
  simp [Spec.packed, wordBytes, be]

theorem preimageEq (batch : BatchInfo) (blobs : Word) (main : batch.chainId = 2818) :
    batch.preimage blobs =
    Spec.packed batch.prev batch.roots.post batch.roots.withdraw batch.dataHash blobs := by
  unfold BatchInfo.preimage Spec.packed
  rw [main]
  have idBytes : be 8 (2818 : UInt64).toNat = [0, 0, 0, 0, 0, 0, 11, 2] := by decide +kernel
  rw [idBytes]
  simp only [List.flatMap_cons, List.flatMap_nil, List.append_nil, List.append_assoc]

/-- Peel off the fallible calls in the guest. The storage proof supplies both
roots, while the DA proof fixes the ordered blob hashes used by the commitment. -/
theorem guestSound {r : Rules} {o : Ops} {rel : Relations r o}
    (c : Contracts rel) (neutral : EmptyNeutral r o) (primitives : Primitives) :
    GuestSound r o primitives := by
  intro i s bytes main auth prev ok
  simp only [guest, verify, Option.map_eq_some_iff] at ok
  obtain ⟨digest, ⟨verified, run, rfl⟩, rfl⟩ := ok
  refine ⟨by simp [wordBytes, be], _, rfl, ?_⟩
  simp only [verifyBatch, verifyEvm, Option.bind_eq_bind, Option.bind_eq_some_iff] at run
  obtain ⟨_, _, hashes, da, batch, ⟨_, checks, roots, exec, data, calculated, fields⟩, result⟩ := run
  cases fields
  cases result
  obtain ⟨available, rfl⟩ := daSound da
  obtain ⟨_, prechecks, headers, post, withdrawal⟩ :=
    finalRoots c neutral i.evm s roots main auth prev exec
  obtain ⟨count, last, hl, dataEq⟩ := dataSound calculated
  refine ⟨available, validateSound (guardOk checks), prechecks, headers, count, last, hl, ?_⟩
  dsimp only
  rw [preimageEq _ _ main]
  dsimp only
  rw [prev, post, withdrawal, dataEq, List.flatMap_map]
  rfl

end Morph
