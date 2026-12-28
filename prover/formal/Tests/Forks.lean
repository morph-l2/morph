import Model.Execute

namespace Morph

-- Boundaries from morph-reth c25b9a3, crates/chainspec/src/morph.rs.
example : mainnetFork 0 = .curie := by decide +kernel
example : mainnetFork 1747029599 = .curie ∧ mainnetFork 1747029600 = .morph203 := by decide +kernel
example : mainnetFork 1762149599 = .morph203 ∧ mainnetFork 1762149600 = .viridian := by decide +kernel
example : mainnetFork 1767765599 = .viridian ∧ mainnetFork 1767765600 = .emerald := by decide +kernel
example : mainnetFork 1775627999 = .emerald ∧ mainnetFork 1775628000 = .jade := by decide +kernel
example : mainnetFork 1793771999 = .jade ∧ mainnetFork 1793772000 = .celadon := by decide +kernel

example (b : Block) : environment 2818 b = .mainnet (mainnetFork b.timestamp) := rfl
example (b : Block) : environment 2910 b = .hoodi := rfl
example (b : Block) : environment 53077 b = .devnet 53077 := rfl

end Morph
