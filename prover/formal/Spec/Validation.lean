import Spec.State

namespace Morph

def messages (b : Block) := b.transactions.filterMap Tx.message
def localTxs (b : Block) := b.transactions.filterMap Tx.localTx

/-- Rules in morph-reth c25b9a3, TxMorph::validate and validate_version.
These numbers are transaction wire tags. -/
def validMorph (fork : Fork) (t : MorphTx) : Bool :=
  let memo := t.memo.getD []
  let allowed := decide (t.feeTokenId ≠ 0) || decide (t.feeLimit = 0)
  let auth := !t.authorizations.isEmpty
  let emerald := fork == .emerald || fork == .jade || fork == .celadon
  t.priorityFee ≤ t.maxFee && memo.length ≤ 64 && emerald &&
    match t.version with
    | 0 => decide (t.feeTokenId ≠ 0) && decide (t.reference.getD 0 = 0) && memo.isEmpty && !auth
    | 1 => (fork == .jade || fork == .celadon) && allowed && !auth
    | 2 => fork == .celadon && allowed && !(auth && t.create)
    | _ => false

/-- Natural sums have the same acceptance threshold as saturating u64 addition
for representable transaction lengths, since the limit is below u64::MAX. -/
def preExecution (encode : Encoder) (fork : Fork) (b : Block) : Bool :=
  let txs := localTxs b
  txs.all (fun
    | .ordinary _ => true
    | .morph t => validMorph fork t) &&
  (txs.map fun t => (encode t).length).sum ≤ 720 * 1024

def validHeader (b : Block) : Bool :=
  decide (b.mixHash.getD 0 = 0) && decide (b.difficulty = 0) &&
  b.baseFee.any (· ≤ 10000000000) && 5000 ≤ b.gasLimit && b.gasLimit ≤ 0x7fffffffffffffff

/-- Nat successor excludes wraparound. Parent checks only apply within the batch. -/
def follows (p b : Block) : Bool :=
  let x := p.gasLimit.toNat
  let y := b.gasLimit.toNat
  b.number.toNat == p.number.toNat + 1 && p.timestamp ≤ b.timestamp &&
    max x y - min x y < x / 1024

def adjacent {α : Type} (xs : List α) := xs.zip xs.tail

def Canonical (b : Block) : Prop :=
  b.transactions = (messages b).map Tx.l1 ++ (localTxs b).map Tx.l2

def consecutive (p m : Message) : Bool :=
  m.queueIndex.toNat == p.queueIndex.toNat + 1

/-- The last increment in the Rust loop is checked too. The first queue
index is free here. Its link to the L1 queue is external to the guest. -/
def BatchChecks (bs : List Block) : Prop :=
  (∀ pair ∈ adjacent bs, follows pair.1 pair.2 = true) ∧
  (∀ b ∈ bs, validHeader b = true ∧ Canonical b) ∧
  (∀ m ∈ bs.flatMap messages, m.queueIndex < 0xffffffffffffffff) ∧
  (∀ pair ∈ adjacent (bs.flatMap messages), consecutive pair.1 pair.2 = true)

end Morph
