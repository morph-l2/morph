import Bridge.Execution
import Bridge.Wire
import Lean.Data.Json

/-! Read the native trace in formal_vectors.rs. Reuse the Guest model,
restricting primitive calls to the results witnessed by the Rust run. -/

namespace Morph.Bridge.Replay

open Lean (Json FromJson fromJson?)

private abbrev Check := Except String

private def check (name : String) (ok : Bool) : Check Unit :=
  unless ok do throw name

private def field {α : Type} [FromJson α] (j : Json) (k : String) : Check α :=
  j.getObjValAs? α k

private def nat (j : Json) (k : String) (bits : Nat := 64) : Check Nat := do
  let n : Nat ← field j k
  check k (n < 2 ^ bits)
  return n

private def digit (b : UInt8) : Check UInt8 :=
  if 48 ≤ b && b ≤ 57 then .ok (b - 48)
  else if 97 ≤ b && b ≤ 102 then .ok (b - 87)
  else .error "invalid lowercase hex"

private def hex (s : String) : Check ByteArray := do
  let bs := s.toUTF8
  check "hex length" (bs.size % 2 == 0)
  let mut out := ByteArray.emptyWithCapacity (bs.size / 2)
  for i in [:bs.size / 2] do
    out := out.push ((← digit bs[2*i]!) * 16 + (← digit bs[2*i+1]!))
  return out

private def bytes (j : Json) (k : String) : Check Bytes := do
  return (← hex (← field j k)).toList

private def bits (w : Nat) (s : String) : Check (BitVec w) := do
  let bs ← hex s
  check "integer width" (bs.size * 8 == w)
  return BitVec.ofNat w (fromBE bs.toList)

private def word (j : Json) (k : String) : Check Word := do
  bits 256 (← field j k)

private def address (j : Json) (k : String) : Check Address := do
  bits 160 (← field j k)

private def checkEnv (env : Json) (timestamp : UInt64) : Check Unit := do
  let fork := match mainnetFork timestamp with
    | .curie => "Curie" | .morph203 => "Morph203" | .viridian => "Viridian"
    | .emerald => "Emerald" | .jade => "Jade" | .celadon => "Celadon"
  check "fork" (fork == (← field env "fork"))
  check "fee vault" (feeVault == (← address env "recipient"))

private def encode : Encoder
  | .ordinary wire => wire
  | .morph m => m.remaining

private abbrev HashCalls := List (Bytes × Word)

private def readTx (j : Json) : Check (Tx × HashCalls) := do
  let wire ← bytes j "wire"
  if let .ok msg := j.getObjVal? "message" then
    let m : Message := ⟨(← nat msg "queue").toUInt64, (← nat msg "gas").toUInt64,
      ← address msg "target", ← word msg "amount", ← address msg "sender", ← bytes msg "input"⟩
    check "L1 signing RLP" (wire == 0x7e :: rlpMessage m)
    return (.l1 m, [(wire, ← word msg "hash")])
  check "L2 envelope boundary" (envelopeSize wire == some wire.length)
  if let .ok m := j.getObjVal? "morph" then
    let ref : Option String ← field m "reference"
    let memo : Option String ← field m "memo"
    let auth : List String ← field m "auth"
    let tx : MorphTx := ⟨(← nat m "version" 8).toUInt8, (← nat m "token" 16).toUInt16,
      ← word m "limit", ← bits 128 (← field m "fee"), ← bits 128 (← field m "priority"),
      ← ref.mapM (bits 256), ← memo.mapM (fun s => ByteArray.toList <$> hex s),
      ← auth.mapM (fun s => ByteArray.toList <$> hex s), ← field m "create", wire⟩
    return (.l2 (.morph tx), [])
  return (.l2 (.ordinary wire), [])

def probes (js : List Json) : Check Unit := do
  check "missing fork probes" (js.length == 46)
  for j in js do
    let t := (← nat j "timestamp").toUInt64
    checkEnv (← field j "env") t
    let (tx, _) ← readTx (← field j "tx")
    let b : Block := ⟨⟨0, t, none, 0, none, 0, 0, [tx], .empty⟩, 0⟩
    check "fork precheck" (preExecution encode (mainnetFork t) b == (← field j "ok"))

private structure Step where
  block : Block
  before : Word
  computed : Word
  hashes : HashCalls

private def readStep (j : Json) : Check Step := do
  let time := (← nat j "timestamp").toUInt64
  checkEnv (← field j "env") time
  let txs ← (← field j "transactions" : List Json).mapM readTx
  let b : Block :=
    { number := (← nat j "number").toUInt64, timestamp := time
      gasLimit := (← nat j "gas").toUInt64, baseFee := some (← nat j "baseFee").toUInt64
      mixHash := some (← word j "mix"), difficulty := ← word j "difficulty"
      beneficiary := ← address j "beneficiary", transactions := txs.map Prod.fst
      context := .empty, stateRoot := ← word j "root" }
  return ⟨b, ← word j "before", ← word j "computed", txs.flatMap Prod.snd⟩

/-- EVM/MPT calls are trace lookups. The model still chooses the fork, DB
height, previous state, empty-block branch, root checks and withdrawal slot. -/
private def ops (steps : List Step) (prev post withdraw : Word) : Ops where
  Sparse := Word
  Codes := Unit
  Bundle := Word
  init root _ := if root == prev then some root else none
  index _ := ()
  encode := encode
  otherFork _ _ := .curie
  currentRoot := id
  execute env db block := do
    let s ← steps.find? (fun s => s.block.number == block.number)
    guard (db.chainId == 2818 && db.blockNumber == s.block.number && db.live.state == s.before)
    guard (env == .mainnet (mainnetFork s.block.timestamp))
    guard (blockBytes encode [block] == blockBytes encode [s.block])
    return s.computed
  extend _ _ := ()
  applyBundle _ next := some (next, next)
  read state addr slot :=
    if state == post && addr == 0x5300000000000000000000000000000000000001 && slot == 33 then
      some withdraw
    else none

private def readBlob (j : Json) : Check (BlobInfo × Word) := do
  let b : BlobInfo := ⟨← hex (← field j "data"), ← bytes j "commitment", ← bytes j "proof"⟩
  return (b, ← word j "sha")

def batch (j : Json) : Check (String × Nat) := do
  let steps ← (← field j "blocks" : List Json).mapM readStep
  let blobs ← (← field j "blobs" : List Json).mapM readBlob
  let prev ← word j "prev"
  let post ← word j "post"
  let withdraw ← word j "withdraw"
  let data ← word j "dataHash"
  let aggregate ← word j "blobHash"
  let pi ← word j "pi"
  let dataBytes ← bytes j "dataBytes"
  let blobBytes ← bytes j "blobBytes"
  let piBytes ← bytes j "piBytes"
  let encoded ← bytes j "encoded"
  let compressed ← hex (← field j "compressed")
  let chain := (← nat j "chain").toUInt64
  check "mainnet only" (chain == 2818)
  let bs := steps.map Step.block
  let evm : EvmInput := ⟨chain, prev, bs, ⟨[], []⟩⟩
  let input : ExecutorInput := ⟨evm, blobs.map Prod.fst⟩
  let hashes := steps.flatMap Step.hashes ++ [(dataBytes, data), (blobBytes, aggregate), (piBytes, pi)]
  let p : Primitives := {
    keccak := fun x => (hashes.lookup x).getD 0
    sha256 := fun c => ((blobs.find? (fun b => b.1.commitment == c)).map Prod.snd).getD 0
    rlpMessage := rlpMessage
    verifyKzg := fun d c proof => some (blobs.any fun (b, _) =>
      b.commitment == c && b.proof == proof && b.data == d)
    decompress := fun x => if x.toByteArray == compressed then some encoded else none }
  let o := ops steps prev post withdraw
  check "block bytes" (encodeBlocks encode bs == some encoded)
  check "data preimage" (Spec.dataPreimage p (lastNumber bs) (bs.flatMap messages) == dataBytes)
  check "blob preimage" (input.blobs.flatMap (wordBytes ∘ versionedHash p) == blobBytes)
  check "PI layout" (Spec.packed prev post withdraw data aggregate == piBytes)
  check "roots" (executeRoots o evm == some ⟨post, withdraw⟩)
  let some result := verifyBatch o p input | throw "Lean rejected batch"
  check "data hash" (result.dataHash == data)
  check "blob input" (result.blobInput == aggregate)
  check "commit" (guest o p input == some (wordBytes pi))
  let first :: rest := bs | throw "no blocks"
  check "mix rejection" (!validateBatch ({first with mixHash := some 1} :: rest))
  check "root rejection" (executeRoots o {evm with blocks :=
    {first with stateRoot := first.stateRoot ^^^ 1} :: rest} |>.isNone)
  let name : String ← field j "name"
  return (s!"{name} {← field (α := String) j "pi"}", bs.length)

end Morph.Bridge.Replay
