import Bridge.Framing

namespace Morph.Bridge

private def minimal (n : Nat) : Bytes :=
  (be 32 n).dropWhile (· == 0)

private def wrap (base : Nat) (payload : Bytes) : Bytes :=
  if payload.length ≤ 55 then UInt8.ofNat (base + payload.length) :: payload
  else
    let len := minimal payload.length
    UInt8.ofNat (base + 55 + len.length) :: (len ++ payload)

private def rlpBytes (bs : Bytes) : Bytes :=
  match bs with
  | [x] => if x < 128 then [x] else wrap 128 bs
  | _ => wrap 128 bs

/-- Independently encode the six fields of TxL1Msg in signing order. -/
def rlpMessage (m : Message) : Bytes :=
  wrap 192 (rlpBytes (minimal m.queueIndex.toNat) ++ rlpBytes (minimal m.gasLimit.toNat) ++
    rlpBytes (be 20 m.to.toNat) ++ rlpBytes (minimal m.value.toNat) ++
    rlpBytes m.input ++ rlpBytes (be 20 m.sender.toNat))

end Morph.Bridge
