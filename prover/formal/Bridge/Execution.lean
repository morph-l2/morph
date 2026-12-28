import Bridge.Framing
import Proofs.Independence

namespace Morph.Bridge

def feeVault : Address := 0x530000000000000000000000000000000000000a

/-- Mainnet inputs consumed by the pinned MorphEvmConfig and WitnessDb.
The block number also supplies the current height for BLOCKHASH. -/
structure Args where
  chain : UInt64
  fork : Fork
  number : UInt64
  timestamp : UInt64
  gasLimit : UInt64
  txGasCap : UInt64
  baseFee : UInt64
  beneficiary : Address
  difficulty : Word
  randao : Word
  excessBlobGas : UInt64
  blobGasPrice : UInt64
  slot : UInt64
  disableEip7623 : Bool
  txs : List TxView

def args (encode : Encoder) (b : BlockData) : Args :=
  ⟨2818, mainnetFork b.timestamp, b.number, b.timestamp, b.gasLimit, b.gasLimit,
    b.baseFee.getD 0, (some feeVault).getD b.beneficiary, b.difficulty,
    b.mixHash.getD 0, 0, 1, 0, true, b.transactions.map (txView encode)⟩

theorem sameArgs {enc : Encoder} {a b : Block}
    (h : executionView enc a = executionView enc b) :
    args enc a.toBlockData = args enc b.toBlockData := by
  simp only [executionView, ExecutionView.mk.injEq] at h
  obtain ⟨n, t, f, g, m, d, tx⟩ := h
  simp only [args, Option.getD_some, n, t, f, g, m, d, tx]

/-- Remaining implementation obligation. The transition factors through a
deterministic executor of these arguments, including recovery from wire bytes. -/
def ImplementsArgs (r : Rules) (enc : Encoder) (run : r.State → Args → r.State) : Prop :=
  ∀ (s : r.State) (b : Block), validHeader b = true →
    preExecution enc (mainnetFork b.timestamp) b = true →
    r.step s b.toBlockData = run s (args enc b.toBlockData)

theorem congruent {r : Rules} {enc : Encoder} {run : r.State → Args → r.State}
    (impl : ImplementsArgs r enc run) : ExecutionCongruent r enc := by
  intro s a b ha hb pa pb view
  rw [impl s a ha pa, impl s b hb pb, sameArgs view]

end Morph.Bridge
