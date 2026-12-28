import Spec.Guest

namespace Morph

/-- Only inputs to replay. The V2 aggregate covers the ordered blob hashes. -/
structure Commitments where
  prev : Word
  data : Word
  blobs : Word

/-- The default is unreachable for a successful guest. -/
def lastNumber (bs : List Block) : UInt64 :=
  (bs.getLast?.map (fun b => b.number)).getD 0

def commitments (p : Primitives) (i : ExecutorInput) : Commitments :=
  let bs := i.evm.blocks
  ⟨i.evm.prevStateRoot, Spec.dataHash p (lastNumber bs) (bs.flatMap messages),
    Spec.blobInput p i.blobs⟩

/-- Preserve the transaction kind and each signed L2 envelope's boundary.
Representation details such as the spelling of an empty memo can differ. -/
inductive TxView where
  | l1 (m : Message)
  | l2 (signed : Bytes)

def txView (encode : Encoder) : Tx → TxView
  | .l1 m => .l1 m
  | .l2 t => .l2 (encode t)

/-- Mainnet EVM inputs. The chain, fee vault, blob gas configuration and
BLOCKHASH rule are fixed by the protocol. The fork is a function of timestamp. -/
structure ExecutionView where
  number : UInt64
  timestamp : UInt64
  baseFee : UInt64
  gasLimit : UInt64
  prevrandao : Word
  difficulty : Word
  transactions : List TxView

def executionView (encode : Encoder) (b : Block) : ExecutionView :=
  ⟨b.number, b.timestamp, b.baseFee.getD 0, b.gasLimit, b.mixHash.getD 0,
    b.difficulty, b.transactions.map (txView encode)⟩

end Morph
