import Tests.Independence

/-! Executable fixtures with real blob dimensions. The primitive stubs recognize
fixed byte vectors independently of the modeled encoders. -/
namespace Morph.Example

private def zeros (n : Nat) : Bytes := List.replicate n 0
private def smallWord (n : UInt8) : Bytes := zeros 31 ++ [n]
private def blobHash (n : UInt8) : Bytes := [1] ++ zeros 30 ++ [n]

private def expectedBytes : Bytes :=
  zeros 7 ++ [1] ++ zeros 4 ++ [106, 234, 201, 223] ++ smallWord 1 ++
    [0, 0, 0, 0, 1, 201, 195, 128, 0, 2, 0, 1] ++
  zeros 7 ++ [2] ++ zeros 4 ++ [106, 234, 201, 224] ++ smallWord 1 ++
    [0, 0, 0, 0, 1, 201, 195, 128, 0, 1, 0, 1] ++ [0xc0]

private def expectedPI : Bytes :=
  [0, 0, 0, 0, 0, 0, 11, 2] ++ [107, 110, 10, 0, 51, 52].flatMap smallWord

private def hashFixture (bs : Bytes) : Word :=
  if bs == [0x7e, 5] then 41
  else if bs == [0x7e, 6] then 42
  else if bs == zeros 7 ++ [2, 0, 2] ++ smallWord 41 ++ smallWord 42 then 51
  else if bs == blobHash 3 ++ blobHash 4 then 52
  else if bs == expectedPI then 53
  else if bs == zeros 7 ++ [1, 0, 0] then 54
  else 0

private def blob (tag : UInt8) : BlobInfo :=
  let data := (ByteArray.mk (Array.replicate 131072 0)).set! 1 tag
  ⟨data.set! 131071 (tag + 1), List.replicate 48 tag, List.replicate 48 (tag + 1)⟩

private def prim : Primitives where
  keccak := hashFixture
  sha256 bytes := BitVec.append (0xff : BitVec 8) (BitVec.ofNat 248 (bytes.headD 0).toNat)
  rlpMessage m := [m.queueIndex.toUInt8]
  verifyKzg data commitment proof :=
    some (data[1]? == commitment.head? && data[131071]? == proof.head?)
  decompress bytes :=
    if bytes.length = 253952 && bytes[0]? == some 3 && bytes[126975]? == some 4 &&
        bytes[126976]? == some 4 && bytes[253951]? == some 5 then some expectedBytes
    else none

private def full : ExecutorInput :=
  ⟨input [txBlock [msg 5, ordinary], { second with transactions := [msg 6] }], [blob 3, blob 4]⟩

example : GuestSound rules ops prim := guestSound contracts neutral prim

/-- Change the state witness and the raw, uncommitted header fields. -/
private def alternative : ExecutorInput :=
  { full with evm := { full.evm with
      witness := ⟨[ByteArray.empty, ByteArray.empty], [ByteArray.empty]⟩
      blocks := full.evm.blocks.map fun b =>
        { b with beneficiary := 99, context := ⟨#[1, 2]⟩, mixHash := none } } }

private theorem fixtureBinding : Binding prim full alternative where
  data := fun _ => rfl
  blobs := fun _ => rfl
  message := by
    intro x hx y hy
    simp [alternative, full, input, txBlock, messages, msg, ordinary, Tx.message] at hx hy
    rcases hx with rfl | rfl <;> rcases hy with rfl | rfl <;>
      unfold BoundAt <;> decide +kernel
  rlp := by
    intro x hx y hy eq
    simp [alternative, full, input, txBlock, messages, msg, ordinary, Tx.message] at hx hy
    rcases hx with rfl | rfl <;> rcases hy with rfl | rfl <;>
      first | rfl | exact False.elim ((by decide +kernel : ¬ _) eq)
  versioned := by
    intro x hx y hy
    simp [alternative, full] at hx hy
    rcases hx with rfl | rfl <;> rcases hy with rfl | rfl <;> decide +kernel
  kzg := by
    intro x hx y hy _ _ eq
    simp [alternative, full] at hx hy
    rcases hx with rfl | rfl <;> rcases hy with rfl | rfl
    · rfl
    · exact False.elim ((by decide +kernel : ¬ _) eq)
    · exact False.elim ((by decide +kernel : ¬ _) eq)
    · rfl

private theorem fixtureFraming : TxFraming ops.encode full.evm.blocks alternative.evm.blocks := by
  intro x hx y hy _ _ _
  simp [alternative, full, input, txBlock, localTxs, msg, ordinary, Tx.localTx] at hx hy
  rw [← hx, ← hy]

example {x y : Bytes} (ha : guest ops prim full = some x)
    (hb : guest ops prim alternative = some y) :
    (∃ roots, executeRoots ops full.evm = some roots ∧
      executeRoots ops alternative.evm = some roots) ∧ x = y :=
  witnessIndependence contracts neutral counterCongruent prim full alternative x y
    rfl rfl ⟨7, trivial, rfl⟩ rfl fixtureBinding fixtureFraming ha hb

private def checkGuest : IO Unit := do
  let check : String → Bool → IO Unit := fun (label : String) (ok : Bool) => do
    unless ok do throw (IO.userError label)
  check "commit" (guest ops prim full == some (smallWord 53))
  check "alternative witness commit" (guest ops prim alternative == some (smallWord 53))
  check "alternative roots" (executeRoots ops alternative.evm == some ⟨110, 10⟩)
  check "empty batch" (guest ops prim { full with evm := input [] }).isNone
  check "no messages" (calculateDataHash prim [first] == some 54)
  check "blob order" (guest ops prim { full with blobs := full.blobs.reverse }).isNone
  check "KZG error" (guest ops { prim with verifyKzg := fun _ _ _ => none } full).isNone
  check "wrong proof" (!verifyRaw prim { blob 3 with proof := (blob 4).proof })
  check "wrong length" (!verifyRaw prim { blob 3 with commitment := [3] })
  check "bad scalar prefix" (!verifyRaw prim { blob 3 with data := (blob 3).data.set! 131040 1 })
  check "different decompressed bytes"
    (guest ops { prim with decompress := fun _ => some (expectedBytes ++ [0]) } full).isNone
  -- The two projections coincide. The guest must still reject this interleaving.
  let misordered := { full with evm := input [txBlock [ordinary, msg 5],
    { second with transactions := [msg 6] }] }
  check "interleaving preserves DA bytes" (verifyDA prim ops.encode misordered).isSome
  check "interleaving rejected" (guest ops prim misordered).isNone
  let badRoot := { full with evm := input [{ txBlock [msg 5, ordinary] with stateRoot := 109 },
    { second with transactions := [msg 6] }] }
  check "intermediate root" (guest ops prim badRoot).isNone
  let many := List.replicate 32768 (msg 0)
  check "block count overflow" (encodeBlocks ops.encode [txBlock (many ++ many)]).isNone
  check "batch count overflow" (calculateDataHash prim [txBlock many, txBlock many]).isNone
  check "payload limit" (preExecution ops.encode .jade (txBlock [.l2 (.ordinary (zeros 737280))]))
  check "payload overflow"
    (!preExecution ops.encode .jade (txBlock [.l2 (.ordinary (zeros 737280)), ordinary]))

#eval checkGuest

end Morph.Example
