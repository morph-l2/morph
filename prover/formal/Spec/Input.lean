namespace Morph

abbrev Word := BitVec 256
abbrev Address := BitVec 160
abbrev Bytes := List UInt8

structure Message where
  queueIndex : UInt64
  gasLimit : UInt64
  to : Address
  value : Word
  sender : Address
  input : Bytes

/-- Fields read by TxMorph::validate, plus the rest of the signed transaction.
The codec encodes the entire object, including the fields checked here. -/
structure MorphTx where
  version : UInt8
  feeTokenId : UInt16
  feeLimit : Word
  maxFee : BitVec 128
  priorityFee : BitVec 128
  reference : Option Word
  memo : Option Bytes
  authorizations : List Bytes
  create : Bool
  remaining : Bytes

inductive L2Tx where
  | ordinary (signed : Bytes)
  | morph (tx : MorphTx)

inductive Tx where
  | l1 (msg : Message)
  | l2 (tx : L2Tx)

def Tx.message : Tx → Option Message
  | .l1 m => some m
  | .l2 _ => none

def Tx.localTx : Tx → Option L2Tx
  | .l1 _ => none
  | .l2 t => some t

/-- The remaining context retains fields outside the guest checks. Equality
of DA commitments alone does not establish equality of this context. -/
structure BlockData where
  number : UInt64
  timestamp : UInt64
  baseFee : Option UInt64
  gasLimit : UInt64
  mixHash : Option Word
  difficulty : Word
  beneficiary : Address
  transactions : List Tx
  context : ByteArray

structure Block extends BlockData where
  stateRoot : Word

structure StateWitness where
  stateNodes : List ByteArray
  codes : List ByteArray

structure EvmInput where
  chainId : UInt64
  prevStateRoot : Word
  blocks : List Block
  witness : StateWitness

structure BlobInfo where
  data : ByteArray
  commitment : Bytes
  proof : Bytes

structure ExecutorInput where
  evm : EvmInput
  blobs : List BlobInfo

/-- The EIP-2718 encoder and signing RLP are functions of decoded transactions.
The input never supplies independent hashes or lengths for them. -/
abbrev Encoder := L2Tx → Bytes

structure Primitives where
  keccak : Bytes → Word
  sha256 : Bytes → Word
  rlpMessage : Message → Bytes
  verifyKzg : ByteArray → Bytes → Bytes → Option Bool
  decompress : Bytes → Option Bytes

end Morph
