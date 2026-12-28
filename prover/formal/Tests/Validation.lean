import Tests.Examples
import Model.Guest

namespace Morph.Example

def msg (n : UInt64) : Tx := .l1 ⟨n, 100, 0, 0, 0, []⟩
def ordinary : Tx := .l2 (.ordinary [0xc0])
def txBlock (ts : List Tx) : Block := { first with transactions := ts }

example : validateBatch [first, empty] = true := by decide +kernel
example : validateBatch [{ first with mixHash := none }] = true := by decide +kernel
example : validateBatch [{ first with mixHash := some 1 }] = false := by decide +kernel
example : validateBatch [{ first with difficulty := 1 }] = false := by decide +kernel
example : validateBatch [{ first with baseFee := none }] = false := by decide +kernel
example : validateBatch [{ first with baseFee := some 10000000001 }] = false := by decide +kernel
example : validateBatch [{ first with gasLimit := 4999 }] = false := by decide +kernel
example : validateBatch [{ first with gasLimit := 0x8000000000000000 }] = false := by decide +kernel
example : validateBatch [first, { empty with timestamp := first.timestamp }] = true := by decide +kernel
example : validateBatch [first, { empty with timestamp := 1 }] = false := by decide +kernel
example : validateBatch [first, { empty with number := 3 }] = false := by decide +kernel
example : validateBatch [{ first with number := 0xffffffffffffffff }, { empty with number := 0 }] =
    false := by decide +kernel
example : validateBatch [{ first with gasLimit := 10240 }, { empty with gasLimit := 10249 }] =
    true := by decide +kernel
example : validateBatch [{ first with gasLimit := 10240 }, { empty with gasLimit := 10230 }] =
    false := by decide +kernel

-- The L1 section resets at each block, the queue counter does not.
example : validateBatch [txBlock [msg 5, ordinary], { second with transactions := [msg 6] }] =
    true := by decide +kernel
example : validateBatch [txBlock [msg 5, ordinary], { second with transactions := [msg 7] }] =
    false := by decide +kernel
example : validateBatch [txBlock [ordinary, msg 5]] = false := by decide +kernel
example : validateBatch [txBlock [msg 0xffffffffffffffff]] = false := by decide +kernel

def morph : MorphTx := ⟨0, 1, 0, 2, 1, none, none, [], false, []⟩

example : validMorph .viridian morph = false := by decide +kernel
example : validMorph .emerald { morph with reference := some 0, memo := some [] } = true := by
  decide +kernel
example : validMorph .emerald { morph with feeTokenId := 0 } = false := by decide +kernel
example : validMorph .emerald { morph with reference := some 1 } = false := by decide +kernel
example : validMorph .emerald { morph with version := 1 } = false := by decide +kernel
example : validMorph .jade { morph with version := 1, feeTokenId := 0 } = true := by decide +kernel
example : validMorph .jade { morph with version := 1, feeTokenId := 0, feeLimit := 1 } = false :=
  by decide +kernel
example : validMorph .jade { morph with version := 1, memo := some (List.replicate 65 0) } =
    false := by decide +kernel
example : validMorph .jade { morph with version := 1, authorizations := [[]] } = false :=
  by decide +kernel
example : validMorph .jade { morph with version := 2 } = false := by decide +kernel
example : validMorph .celadon { morph with version := 2, authorizations := [[]] } = true :=
  by decide +kernel
example : validMorph .celadon { morph with version := 2, authorizations := [[]], create := true } =
    false := by decide +kernel
example : validMorph .celadon { morph with priorityFee := 3 } = false := by decide +kernel
example : validMorph .celadon { morph with version := 3 } = false := by decide +kernel
example : executeRoots ops (input [txBlock [.l2 (.morph { morph with version := 2 })]]) =
    none := by decide +kernel

end Morph.Example
