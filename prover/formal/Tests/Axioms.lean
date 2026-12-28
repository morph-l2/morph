import Bridge.Rollup
import Proofs.Independence

/-! These checks track kernel axioms. Review the hypotheses in Security/Theorems and Security/Binding
separately, since parameters do not appear in the output of #print axioms. -/

/-- info: 'Morph.emptyBlock' depends on axioms: [propext, Quot.sound] -/
#guard_msgs in
#print axioms Morph.emptyBlock

/-- info: 'Morph.blockSound' depends on axioms: [propext, Quot.sound] -/
#guard_msgs in
#print axioms Morph.blockSound

/-- info: 'Morph.prefixSound' depends on axioms: [propext, Quot.sound] -/
#guard_msgs in
#print axioms Morph.prefixSound

/-- info: 'Morph.finalRoots' depends on axioms: [propext, Quot.sound] -/
#guard_msgs in
#print axioms Morph.finalRoots

/-- info: 'Morph.sameDataRoots' depends on axioms: [propext, Quot.sound] -/
#guard_msgs in
#print axioms Morph.sameDataRoots

/-- info: 'Morph.daSound' depends on axioms: [propext, Quot.sound] -/
#guard_msgs in
#print axioms Morph.daSound

/-- info: 'Morph.validateSound' depends on axioms: [propext, Quot.sound] -/
#guard_msgs in
#print axioms Morph.validateSound

/-- info: 'Morph.dataSound' depends on axioms: [propext, Quot.sound] -/
#guard_msgs in
#print axioms Morph.dataSound

/-- info: 'Morph.packedLength' depends on axioms: [propext, Quot.sound] -/
#guard_msgs in
#print axioms Morph.packedLength

/-- info: 'Morph.preimageEq' depends on axioms: [propext] -/
#guard_msgs in
#print axioms Morph.preimageEq

/-- info: 'Morph.guestSound' depends on axioms: [propext, Quot.sound] -/
#guard_msgs in
#print axioms Morph.guestSound

/-- info: 'Morph.canonicalOrder' depends on axioms: [propext] -/
#guard_msgs in
#print axioms Morph.canonicalOrder

/-- info: 'Morph.be_injective' depends on axioms: [propext, Quot.sound] -/
#guard_msgs in
#print axioms Morph.be_injective

/-- info: 'Morph.sameDataHashMessages' depends on axioms: [propext, Quot.sound] -/
#guard_msgs in
#print axioms Morph.sameDataHashMessages

/-- info: 'Morph.sameBlobInputBytes' depends on axioms: [propext, Quot.sound] -/
#guard_msgs in
#print axioms Morph.sameBlobInputBytes

/-- info: 'Morph.sameBlockContexts' depends on axioms: [propext, Quot.sound] -/
#guard_msgs in
#print axioms Morph.sameBlockContexts

/-- info: 'Morph.sameExecutionViews' depends on axioms: [propext, Quot.sound] -/
#guard_msgs in
#print axioms Morph.sameExecutionViews

/-- info: 'Morph.sameReplay' depends on axioms: [propext] -/
#guard_msgs in
#print axioms Morph.sameReplay

/-- info: 'Morph.sameCommittedReplay' depends on axioms: [propext, Quot.sound] -/
#guard_msgs in
#print axioms Morph.sameCommittedReplay

/-- info: 'Morph.witnessIndependence' depends on axioms: [propext, Quot.sound] -/
#guard_msgs in
#print axioms Morph.witnessIndependence

/-- info: 'Morph.Bridge.mainEq' depends on axioms: [propext, Quot.sound] -/
#guard_msgs in
#print axioms Morph.Bridge.mainEq

/-- info: 'Morph.Bridge.stepEq' depends on axioms: [propext, Quot.sound] -/
#guard_msgs in
#print axioms Morph.Bridge.stepEq

/-- info: 'Morph.Bridge.batchEq' depends on axioms: [propext, Quot.sound] -/
#guard_msgs in
#print axioms Morph.Bridge.batchEq

/-- info: 'Morph.Bridge.framing' depends on axioms: [propext, Quot.sound] -/
#guard_msgs in
#print axioms Morph.Bridge.framing

/-- info: 'Morph.Bridge.independence' depends on axioms: [propext, Quot.sound] -/
#guard_msgs in
#print axioms Morph.Bridge.independence

/-- info: 'Morph.Bridge.acceptedV2' depends on axioms: [propext, Quot.sound] -/
#guard_msgs in
#print axioms Morph.Bridge.acceptedV2

/-- info: 'Morph.Bridge.orderEq' depends on axioms: [propext, Quot.sound] -/
#guard_msgs in
#print axioms Morph.Bridge.orderEq

/-- info: 'Morph.Bridge.parentEq' depends on axioms: [propext, Quot.sound] -/
#guard_msgs in
#print axioms Morph.Bridge.parentEq

/-- info: 'Morph.Bridge.precheckEq' depends on axioms: [propext, Quot.sound] -/
#guard_msgs in
#print axioms Morph.Bridge.precheckEq

/-- info: 'Morph.Bridge.blobsEq' depends on axioms: [propext, Quot.sound] -/
#guard_msgs in
#print axioms Morph.Bridge.blobsEq

/-- info: 'Morph.Bridge.encodeEq' depends on axioms: [propext, Quot.sound] -/
#guard_msgs in
#print axioms Morph.Bridge.encodeEq
