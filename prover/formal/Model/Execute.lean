import Spec.Validation

namespace Morph

/-- Only the mainnet schedule is expanded. Other networks remain opaque. -/
inductive Environment where
  | mainnet (fork : Fork)
  | hoodi
  | devnet (id : UInt64)
  deriving DecidableEq

def environment (id : UInt64) (b : Block) : Environment :=
  if id = 2818 then .mainnet (mainnetFork b.timestamp)
  else if id = 2910 then .hoodi else .devnet id

structure Live (Sparse Codes : Type) where
  state : Sparse
  codes : Codes

structure WitnessDb (Sparse Codes : Type) where
  live : Live Sparse Codes
  chainId : UInt64
  blockNumber : UInt64

/-- Opaque leaf operations. Failure collapses to none as only success is observed.
extend indexes the contracts of its bundle. Internal read caches are unobservable. -/
structure Ops where
  Sparse : Type
  Codes : Type
  Bundle : Type
  init : Word → List ByteArray → Option Sparse
  index : List ByteArray → Codes
  encode : Encoder
  otherFork : Environment → Block → Fork
  currentRoot : Sparse → Word
  execute : Environment → WitnessDb Sparse Codes → Block → Option Bundle
  extend : Codes → Bundle → Codes
  applyBundle : Sparse → Bundle → Option (Sparse × Word)
  read : Sparse → Address → Word → Option Word

abbrev Ops.Handle (o : Ops) := Live o.Sparse o.Codes

def Ops.precheck (o : Ops) (env : Environment) (b : Block) : Bool :=
  let fork := match env with
    | .mainnet f => f
    | other => o.otherFork other b
  preExecution o.encode fork b

/-- Root computation in evm_verifier.rs, before comparison with the header. -/
def compute (o : Ops) (id : UInt64) (h : o.Handle) (b : Block) :
    Option (o.Handle × Word) := do
  if b.transactions.isEmpty then
    return (h, o.currentRoot h.state)
  let db := WitnessDb.mk h id b.number
  let bundle ← o.execute (environment id b) db b
  let codes := o.extend h.codes bundle
  let (state, root) ← o.applyBundle h.state bundle
  return (⟨state, codes⟩, root)

def executeBlock (o : Ops) (id : UInt64) (h : o.Handle) (b : Block) : Option o.Handle :=
  if o.precheck (environment id b) b then do
    let (next, computed) ← compute o id h b
    if computed = b.stateRoot then some next else none
  else none

def loop (o : Ops) (id : UInt64) (h : o.Handle) : List Block → Option o.Handle
  | [] => some h
  | b :: bs => (executeBlock o id h b).bind fun next => loop o id next bs

structure Roots where
  post : Word
  withdraw : Word
  deriving DecidableEq

/-- Root fields of BatchInfo::from_blocks. The caller calculates dataHash next. -/
def fromBlocks (o : Ops) (bs : List Block) (state : o.Sparse) : Option Roots := do
  let last ← bs.getLast?
  let withdrawal ← o.read state 0x5300000000000000000000000000000000000001 33
  return ⟨last.stateRoot, withdrawal⟩

/-- The execution and root extraction part of EVMVerifier, starting at execute. -/
def executeRoots (o : Ops) (input : EvmInput) : Option Roots := do
  let state ← o.init input.prevStateRoot input.witness.stateNodes
  let start : o.Handle := ⟨state, o.index input.witness.codes⟩
  let final ← loop o input.chainId start input.blocks
  fromBlocks o input.blocks final.state

end Morph
