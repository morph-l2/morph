import Bridge.Rollup
import Bridge.Wire

namespace Morph.Bridge

-- Sizes include the type and version prefix. A truncated length field
-- fails immediately, a truncated payload fails the size equality check.
example : envelopeSize [0xc0] = some 1 := by decide +kernel
example : envelopeSize [1, 0xc0] = some 2 := by decide +kernel
example : envelopeSize [2, 0xf8, 56] = some 59 := by decide +kernel
example : envelopeSize [4, 0xf9, 1, 0] = some 260 := by decide +kernel
example : envelopeSize [0x7f, 0xc0] = some 2 := by decide +kernel
example : envelopeSize [0x7f, 1, 0xc0] = some 3 := by decide +kernel
example : envelopeSize [0x7f, 2, 0xf8, 56] = some 60 := by decide +kernel
example : envelopeSize [0x7f, 3, 0xc0] = none := by decide +kernel
example : envelopeSize [0x7e, 0xc0] = none := by decide +kernel
example : envelopeSize [4, 0xf9, 1] = none := by decide +kernel
example : envelopeSize [2, 0xf8, 56] ≠ some 3 := by decide +kernel

-- Integer zero uses the empty string, while the single data byte 0 stays literal.
example : rlpMessage ⟨0, 128, 0, 0, 0, [0]⟩ =
    [0xef, 0x80, 0x81, 0x80, 0x94] ++ List.replicate 20 0 ++ [0x80, 0, 0x94] ++
    List.replicate 20 0 := by decide +kernel

end Morph.Bridge
