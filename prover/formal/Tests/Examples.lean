import Proofs.Roots

/-! A small executable instance of all the hypotheses. Its only storage value
is a counter. A first transaction deploys code required at height two. -/
namespace Morph.Example

def storage (s : Word) (address : Address) (slot : Word) : Word :=
  if address = 0x5300000000000000000000000000000000000001 ∧ slot = 33 then s else 0

abbrev rules : Rules where
  State := Word
  authenticated _ := True
  root s := s + 100
  storage := storage
  transition fork s b :=
    if b.transactions.isEmpty then s else s + (if fork = .celadon then 2 else 1)

/-- No nodes means initialization fails. Zero simulates a missing storage path.
A bundle with value 13 simulates failure while updating the sparse trie. -/
abbrev ops : Ops where
  Sparse := Word
  Codes := Bool
  Bundle := Word
  init root nodes := if nodes.isEmpty then none else some (root - 100)
  index codes := !codes.isEmpty
  currentRoot s := s + 100
  encode
    | .ordinary bytes => bytes
    | .morph t => t.remaining
  otherFork _ _ := .curie
  execute env db b :=
    if db.chainId = 2818 ∧ db.blockNumber = b.number ∧ (b.number ≠ 2 ∨ db.live.codes) then
      some (db.live.state + (if env = .mainnet .celadon then 2 else 1))
    else none
  extend _ _ := true
  applyBundle _ d := if d = 13 then none else some (d, d + 100)
  read s a k := if s = 0 then none else some (storage s a k)

def rel : Relations rules ops where
  represents h s := h = s
  validCodes _ := True
  implements d _ t := d = t

theorem contracts : Contracts rel where
  init := by
    intro s nodes h _ ok
    change (if nodes.isEmpty then none else some ((s : Word) + 100 - 100)) = some h at ok
    rw [BitVec.add_sub_cancel] at ok
    split at ok
    · contradiction
    · exact (Option.some.inj ok).symm
  index := by intro; trivial
  current := by
    intro h s rep
    exact congrArg (fun w : Word => w + 100) rep
  execute := by
    intro h s b d init _ ne run
    have eq : (h.state : Word) = s := init.1
    simp only [ops] at run
    split at run
    · simp only [rel, rules, Rules.step, ne, Bool.false_eq_true, ↓reduceIte,
        Environment.mainnet.injEq, eq] at run ⊢
      exact (Option.some.inj run).symm
    · contradiction
  extend := by intros; trivial
  apply := by
    intro h s d t next root _ impl run
    simp only [ops] at run
    split at run
    · contradiction
    · cases run
      exact ⟨impl, congrArg (fun w : Word => w + 100) impl⟩
  read := by
    intro h s a k v rep read
    change (if h = 0 then none else some (storage h a k)) = some v at read
    split at read
    · contradiction
    · exact (Option.some.inj read).symm.trans (congrArg (fun w => storage w a k) rep)

theorem neutral : EmptyNeutral rules ops := by
  intro s b _ empty
  simp only [Rules.step, rules, empty, ↓reduceIte]

example : FinalRoots rules ops := finalRoots contracts neutral
example : SameDataRoots rules ops := sameDataRoots contracts neutral

def first : Block :=
  { number := 1, timestamp := 1793771999, transactions := [.l2 (.ordinary [0xc0])],
    baseFee := some 1, gasLimit := 30000000, mixHash := some 0, difficulty := 0, beneficiary := 0,
    context := ByteArray.empty, stateRoot := 108 }

def second : Block := { first with number := 2, timestamp := 1793772000, stateRoot := 110 }

def empty : Block := { second with transactions := [], stateRoot := 108 }

def input (blocks : List Block) : EvmInput :=
  ⟨2818, 107, blocks, ⟨[ByteArray.empty], []⟩⟩

-- The slot changes from 7 to 8 and the empty final block retains it.
example : executeRoots ops (input [first, empty]) = some ⟨108, 8⟩ := by decide +kernel
-- Cross the Celadon boundary, using the code indexed during the first block.
example : executeRoots ops (input [first, second]) = some ⟨110, 10⟩ := by decide +kernel
-- Extra witness data can leave the result unchanged.
example : executeRoots ops { input [first, second] with
    witness := ⟨[ByteArray.empty, ByteArray.empty], [ByteArray.empty]⟩ } =
    some ⟨110, 10⟩ := by decide +kernel

-- A correct final header cannot repair an incorrect intermediate root.
example : executeRoots ops (input [{ first with stateRoot := 107 }, empty]) = none := by
  decide +kernel
-- Empty blocks still check their root.
example : executeRoots ops (input [first, { empty with stateRoot := 107 }]) = none := by
  decide +kernel
example : executeRoots ops (input []) = none := by decide +kernel
-- Missing initialization nodes, unavailable code, failed update and failed final read.
example : executeRoots ops { input [first] with witness := ⟨[], []⟩ } = none := by decide +kernel
example : executeRoots ops { input [second] with prevStateRoot := 108 } = none := by decide +kernel
example : executeRoots ops { input [{ first with stateRoot := 113 }] with prevStateRoot := 112 } =
    none := by decide +kernel
example : executeRoots ops { input [{ empty with stateRoot := 100 }] with prevStateRoot := 100 } =
    none := by decide +kernel

end Morph.Example
