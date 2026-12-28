import Bridge.Correspondence

namespace Morph.Bridge

/-- Inputs of a fresh V2 commit. The caller supplies the authenticated
parent root and the queue cursor from its header. Queue arithmetic here
is mathematical, with representability delegated to the L1 boundary. -/
structure Submission where
  parentRoot : Word
  cursor : Nat
  queue : Nat → Word
  last : UInt64
  count : UInt16
  blobs : List Word
  post : Word
  withdrawal : Word

def Submission.messages (h : Submission) : List Word :=
  (List.range h.count.toNat).map (fun i => h.queue (h.cursor + i))

def Submission.data (h : Submission) : Bytes :=
  be 8 h.last.toNat ++ be 2 h.count.toNat ++ h.messages.flatMap wordBytes

def Submission.inputs (h : Submission) (p : Primitives) : Commitments :=
  ⟨h.parentRoot, p.keccak h.data, p.keccak (h.blobs.flatMap wordBytes)⟩

def Submission.packed (h : Submission) (p : Primitives) : Bytes :=
  Spec.packed h.parentRoot h.post h.withdrawal (h.inputs p).data (h.inputs p).blobs

private theorem packedFields {a b c d e a' b' c' d' e' : Word}
    (eq : Spec.packed a b c d e = Spec.packed a' b' c' d' e') :
    a = a' ∧ b = b' ∧ c = c' ∧ d = d' ∧ e = e' := by
  unfold Spec.packed at eq
  have fields := List.append_cancel_left eq
  simp only [List.flatMap_cons, List.flatMap_nil] at fields
  obtain ⟨ha, rest⟩ := splitWord fields
  obtain ⟨hb, rest⟩ := splitWord rest
  obtain ⟨hc, rest⟩ := splitWord rest
  obtain ⟨_, rest⟩ := splitWord rest
  obtain ⟨hd, rest⟩ := splitWord rest
  exact ⟨ha, hb, hc, hd, (splitWord rest).1⟩

/-- Separately from P3, relate one accepted PI to the fields selected for
verification. This assumes the matched digest, never two equal output roots. -/
theorem rollupFields {p : Primitives} {r : Rules} {enc : Encoder}
    {i : ExecutorInput} {s : r.State} {h : Submission}
    (prev : i.evm.prevStateRoot = r.root s)
    (ok : Spec.Committed r p enc i s (p.keccak (h.packed p)))
    (binding : BoundAt p.keccak (h.packed p)
      (Spec.packed (r.root s) (r.root (replay r s i.evm.blocks))
        (r.storage (replay r s i.evm.blocks) 0x5300000000000000000000000000000000000001 33)
        (commitments p i).data (commitments p i).blobs)) :
    commitments p i = h.inputs p ∧ h.post = r.root (replay r s i.evm.blocks) ∧
    h.withdrawal = r.storage (replay r s i.evm.blocks)
      0x5300000000000000000000000000000000000001 33 := by
  obtain ⟨_, _, _, _, _, _, last, eq⟩ := ok
  have fields := binding (by simpa only [commitments, lastNumber, last,
    Option.map_some, Option.getD_some] using eq)
  obtain ⟨root, post, withdraw, data, blobs⟩ := packedFields fields
  exact ⟨(Commitments.mk.injEq ..).mpr ⟨prev.trans root.symm, data.symm, blobs.symm⟩,
    post, withdraw⟩

theorem queueSelection {p : Primitives} {i : ExecutorInput} {h : Submission}
    (same : commitments p i = h.inputs p)
    (binding : BoundAt p.keccak
      (Spec.dataPreimage p (lastNumber i.evm.blocks) (i.evm.blocks.flatMap messages)) h.data)
    (fits : (i.evm.blocks.flatMap messages).length < 65536) :
    lastNumber i.evm.blocks = h.last ∧
    (i.evm.blocks.flatMap messages).length = h.count.toNat ∧
    (i.evm.blocks.flatMap messages).map (messageHash p) = h.messages := by
  have bytes := binding (congrArg Commitments.data same)
  simp only [Spec.dataPreimage, Submission.data, List.append_assoc] at bytes
  obtain ⟨last, rest⟩ := split64 bytes
  obtain ⟨count, hashes⟩ := splitBE (w := 2) fits h.count.toNat_lt rest
  let ms := (i.evm.blocks.flatMap messages).map (messageHash p)
  have eq : ms.flatMap (wordBytes ∘ id) = h.messages.flatMap (wordBytes ∘ id) := by
    simpa only [ms, List.flatMap_map, Function.comp_def, id_eq] using hashes
  have ordered := splitWords id id (fun _ _ _ _ he => he) eq
  exact ⟨last, count, by simpa only [List.map_id] using ordered⟩

/-- Match the extracted commit to an externally authenticated V2 header.
The proof verifier and the actual Solidity storage path are outside this theorem. -/
theorem acceptedV2 {p : Primitives} {r : Rules} {o : Ops} {rel : Relations r o}
    (c : Contracts rel) (neutral : EmptyNeutral r o)
    {i : ExecutorInput} {s : r.State} {h : Submission}
    (main : i.evm.chainId = 2818) (auth : r.authenticated s)
    (prev : i.evm.prevStateRoot = r.root s)
    (run : Extracted.main o p i = some (wordBytes (p.keccak (h.packed p))))
    (piBinding : BoundAt p.keccak (h.packed p)
      (Spec.packed (r.root s) (r.root (replay r s i.evm.blocks))
        (r.storage (replay r s i.evm.blocks) 0x5300000000000000000000000000000000000001 33)
        (commitments p i).data (commitments p i).blobs))
    (dataBinding : BoundAt p.keccak
      (Spec.dataPreimage p (lastNumber i.evm.blocks) (i.evm.blocks.flatMap messages)) h.data)
    (blobBinding : BoundAt p.keccak (i.blobs.flatMap (wordBytes ∘ versionedHash p))
      (h.blobs.flatMap wordBytes)) :
    commitments p i = h.inputs p ∧ lastNumber i.evm.blocks = h.last ∧
    (i.evm.blocks.flatMap messages).length = h.count.toNat ∧
    (i.evm.blocks.flatMap messages).map (messageHash p) = h.messages ∧
    i.blobs.map (versionedHash p) = h.blobs ∧
    h.post = r.root (replay r s i.evm.blocks) ∧
    h.withdrawal = r.storage (replay r s i.evm.blocks)
      0x5300000000000000000000000000000000000001 33 := by
  rw [mainEq] at run
  obtain ⟨_, d, digest, ok⟩ := guestSound c neutral p i s _ main auth prev run
  have hd : p.keccak (h.packed p) = d := wordBytes_injective digest
  subst d
  obtain ⟨same, post, withdrawal⟩ := rollupFields prev ok piBinding
  obtain ⟨_, _, _, _, fits, _⟩ := ok
  obtain ⟨last, count, messagesEq⟩ := queueSelection same dataBinding fits
  have bytes := blobBinding (congrArg Commitments.blobs same)
  have eq : (i.blobs.map (versionedHash p)).flatMap (wordBytes ∘ id) =
      h.blobs.flatMap (wordBytes ∘ id) := by
    simpa only [List.flatMap_map, Function.comp_def, id_eq] using bytes
  have ordered := splitWords id id (fun _ _ _ _ he => he) eq
  exact ⟨same, last, count, messagesEq, by simpa only [List.map_id] using ordered, post, withdrawal⟩

end Morph.Bridge
