import Spec.Encoding

namespace Morph

/-- Both a KZG error and a negative verdict reject the input. -/
def verifyRaw (p : Primitives) (info : BlobInfo) : Bool :=
  decide (info.data.size = 4096 * 32) && decide (info.commitment.length = 48) &&
    decide (info.proof.length = 48) &&
    decide (p.verifyKzg info.data info.commitment info.proof = some true) &&
    scalarPadding info.data

def verifyBlobs (p : Primitives) (infos : List BlobInfo) : Option (List Word × Bytes) :=
  if infos.all (verifyRaw p) then
    some (infos.map (versionedHash p), infos.flatMap scalarBytes)
  else none

def fitsCount (n : Nat) : Bool := n < 65536

def encodeBlocks (encode : Encoder) (bs : List Block) : Option Bytes :=
  if bs.all (fun b => fitsCount b.transactions.length) then
    let contexts := (bs.map blockContext).flatten
    let payload := bs.flatMap fun b => (localTxs b).flatMap encode
    some (contexts ++ payload)
  else none

/-- Decode scalars for all blobs in order, then decompress exactly once. -/
def verifyDA (p : Primitives) (encode : Encoder) (input : ExecutorInput) :
    Option (List Word) := do
  let (hashes, compressed) ← verifyBlobs p input.blobs
  guard (hashes.length = input.blobs.length)
  let decoded ← p.decompress compressed
  let encoded ← encodeBlocks encode input.evm.blocks
  guard (decoded = encoded)
  return hashes

end Morph
