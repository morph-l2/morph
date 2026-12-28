import Model.Blob
import Model.Execute

namespace Morph

def l1First (b : Block) : Bool :=
  (b.transactions.dropWhile (·.message.isSome)).all (·.localTx.isSome)

def validateBatch (bs : List Block) : Bool :=
  let ms := bs.flatMap messages
  !bs.isEmpty &&
    (adjacent bs).all (fun pair => follows pair.1 pair.2) &&
    bs.all validHeader && bs.all l1First &&
    ms.all (fun m => m.queueIndex < 0xffffffffffffffff) &&
    (adjacent ms).all (fun pair => consecutive pair.1 pair.2)

def calculateDataHash (p : Primitives) (bs : List Block) : Option Word := do
  let last ← bs.getLast?
  let ms := bs.flatMap messages
  guard (fitsCount ms.length)
  let hashes := ms.map (messageHash p)
  return p.keccak (be 8 last.number.toNat ++ be 2 ms.length ++ hashes.flatMap wordBytes)

structure BatchInfo where
  chainId : UInt64
  prev : Word
  roots : Roots
  dataHash : Word

def verifyEvm (o : Ops) (p : Primitives) (input : EvmInput) : Option BatchInfo := do
  guard (validateBatch input.blocks)
  let roots ← executeRoots o input
  let data ← calculateDataHash p input.blocks
  return ⟨input.chainId, input.prevStateRoot, roots, data⟩

def BatchInfo.preimage (batch : BatchInfo) (blobInput : Word) : Bytes :=
  be 8 batch.chainId.toNat ++ wordBytes batch.prev ++ wordBytes batch.roots.post ++
  wordBytes batch.roots.withdraw ++ wordBytes 0 ++ wordBytes batch.dataHash ++ wordBytes blobInput

structure VerifiedBatch where
  publicInputHash : Word
  dataHash : Word
  blobInput : Word

def verifyBatch (o : Ops) (p : Primitives) (input : ExecutorInput) : Option VerifiedBatch := do
  guard (!input.evm.blocks.isEmpty)
  let hashes ← verifyDA p o.encode input
  let batch ← verifyEvm o p input.evm
  let blobs := p.keccak (hashes.flatMap wordBytes)
  return ⟨p.keccak (batch.preimage blobs), batch.dataHash, blobs⟩

def verify (o : Ops) (p : Primitives) (input : ExecutorInput) : Option Word :=
  (verifyBatch o p input).map VerifiedBatch.publicInputHash

/-- SP1 read is outside the decoded-input boundary. None means unwrap aborts
without a commit. Some contains exactly the bytes of the single committed B256. -/
def guest (o : Ops) (p : Primitives) (input : ExecutorInput) : Option Bytes :=
  (verify o p input).map wordBytes

end Morph
