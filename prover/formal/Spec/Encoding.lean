import Spec.Validation

namespace Morph

def be (width n : Nat) : Bytes :=
  (List.range width).map fun i => UInt8.ofNat (n >>> (8 * (width - 1 - i)))

def wordBytes (w : Word) := be 32 w.toNat

def blockContext (b : Block) : Bytes :=
  be 8 b.number.toNat ++ be 8 b.timestamp.toNat ++ be 32 (b.baseFee.getD 0).toNat ++
  be 8 b.gasLimit.toNat ++ be 2 b.transactions.length ++ be 2 (messages b).length

/-- Contexts form one contiguous region, followed by all encoded L2 transactions. -/
def blockBytes (encode : Encoder) (bs : List Block) : Bytes :=
  bs.flatMap blockContext ++ (bs.flatMap localTxs).flatMap encode

def versionedHash (p : Primitives) (info : BlobInfo) : Word :=
  BitVec.append (1 : BitVec 8) ((p.sha256 info.commitment).truncate 248)

def scalarPadding (data : ByteArray) : Bool :=
  (List.range 4096).all fun i => decide (data[32 * i]? = some 0)

def scalarBytes (info : BlobInfo) : Bytes :=
  (List.range 4096).flatMap fun i =>
    (info.data.extract (32 * i + 1) (32 * i + 32)).toList

def ValidBlob (p : Primitives) (info : BlobInfo) : Prop :=
  info.data.size = 4096 * 32 ∧ info.commitment.length = 48 ∧ info.proof.length = 48 ∧
  p.verifyKzg info.data info.commitment info.proof = some true ∧ scalarPadding info.data = true

def Available (p : Primitives) (encode : Encoder) (input : ExecutorInput) : Prop :=
  (∀ info ∈ input.blobs, ValidBlob p info) ∧
  (∀ b ∈ input.evm.blocks, b.transactions.length < 65536) ∧
  p.decompress (input.blobs.flatMap scalarBytes) = some (blockBytes encode input.evm.blocks)

/-- TxL1Msg::encode_for_signing prefixes the RLP of all six message fields. -/
def messageHash (p : Primitives) (m : Message) := p.keccak (0x7e :: p.rlpMessage m)

namespace Spec

def dataPreimage (p : Primitives) (last : UInt64) (ms : List Message) : Bytes :=
  be 8 last.toNat ++ be 2 ms.length ++ ms.flatMap (wordBytes ∘ messageHash p)

def dataHash (p : Primitives) (last : UInt64) (ms : List Message) : Word :=
  p.keccak (dataPreimage p last ms)

def blobInput (p : Primitives) (infos : List BlobInfo) : Word :=
  p.keccak (infos.flatMap (wordBytes ∘ versionedHash p))

/-- Rollup._verifyProof packed mainnet fields with the sequencer set hash fixed to zero. -/
def packed (prev post withdrawal data blobs : Word) : Bytes :=
  [0, 0, 0, 0, 0, 0, 0x0b, 0x02] ++
    [prev, post, withdrawal, 0, data, blobs].flatMap wordBytes

end Spec
end Morph
