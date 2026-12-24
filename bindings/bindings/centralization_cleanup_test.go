package bindings

import (
	"encoding/hex"
	"strings"
	"testing"
)

func TestCurrentRollupBindingShape(t *testing.T) {
	current, err := RollupMetaData.GetAbi()
	if err != nil || current == nil {
		t.Fatalf("parse generated Rollup ABI: %v", err)
	}
	if strings.Contains(RollupMetaData.ABI, "BatchSignatureInput") {
		t.Fatal("generated Rollup binding still contains BatchSignatureInput")
	}

	expected := map[string]struct {
		selector string
		inputs   int
	}{
		"commitBatch":          {selector: "41f756da", inputs: 1},
		"commitState":          {selector: "67caa37a", inputs: 1},
		"commitBatchWithProof": {selector: "1544ba3a", inputs: 3},
		"initialize4":          {selector: "843bc9a1", inputs: 2},
		"initialize5":          {selector: "7ae64261", inputs: 0},
		// The per-batch getters keep the selectors of the public mappings they replaced.
		"batchDataStore":           {selector: "5ef7a94a", inputs: 1},
		"committedStateRoots":      {selector: "68589dfa", inputs: 1},
		"batchBlobVersionedHashes": {selector: "2a213ba1", inputs: 1},
		// The hard capacity stays a constant. The active size is read separately.
		"BATCH_RING_SIZE": {selector: "8da53b43", inputs: 0},
		"currentRingSize": {selector: "964f962f", inputs: 0},
	}
	for name, want := range expected {
		method, ok := current.Methods[name]
		if !ok {
			t.Fatalf("generated Rollup ABI is missing %s", name)
		}
		if got := hex.EncodeToString(method.ID); got != want.selector {
			t.Fatalf("%s selector = %s, want %s", name, got, want.selector)
		}
		if got := len(method.Inputs); got != want.inputs {
			t.Fatalf("%s input count = %d, want %d", name, got, want.inputs)
		}
	}

	batchDataStore, ok := current.Methods["batchDataStore"]
	if !ok {
		t.Fatal("generated Rollup ABI is missing batchDataStore")
	}
	if len(batchDataStore.Outputs) != 4 || batchDataStore.Outputs[2].Name != "blockNumber" ||
		batchDataStore.Outputs[2].Type.String() != "uint256" || batchDataStore.Outputs[3].Type.String() != "address" {
		t.Fatalf("batchDataStore must expose the original height and submitter fields: %v", batchDataStore.Outputs)
	}
	if _, ok := current.Methods["pendingBatchCount"]; ok {
		t.Fatal("generated Rollup binding must not contain pendingBatchCount")
	}
	if method, ok := current.Methods["legacyCutoverBatchIndex"]; !ok ||
		len(method.Outputs) != 1 || method.Outputs[0].Type.String() != "uint256" {
		t.Fatalf("generated Rollup binding has invalid legacyCutoverBatchIndex getter: %v", method)
	}
	for _, name := range []string{"batchRingStartIndex", "highestRevertedBatchIndex"} {
		if method, ok := current.Methods[name]; !ok ||
			len(method.Outputs) != 1 || method.Outputs[0].Type.String() != "uint64" {
			t.Fatalf("generated Rollup binding has invalid %s getter: %v", name, method)
		}
	}
	if method := current.Methods["BATCH_RING_SIZE"]; len(method.Outputs) != 1 ||
		method.Outputs[0].Type.String() != "uint256" {
		t.Fatalf("generated Rollup binding has invalid BATCH_RING_SIZE getter: %v", method)
	}
	if method := current.Methods["currentRingSize"]; len(method.Outputs) != 1 ||
		method.Outputs[0].Type.String() != "uint16" {
		t.Fatalf("generated Rollup binding has invalid currentRingSize getter: %v", method)
	}
	ringEvent, ok := current.Events["BatchRingStarted"]
	if !ok || len(ringEvent.Inputs) != 1 ||
		!ringEvent.Inputs[0].Indexed || ringEvent.Inputs[0].Type.String() != "uint256" {
		t.Fatalf("BatchRingStarted must index the start batch: %v", ringEvent)
	}
	expandedEvent, ok := current.Events["BatchRingExpanded"]
	if !ok {
		t.Fatal("generated Rollup ABI is missing BatchRingExpanded")
	}
	if expandedEvent.Sig != "BatchRingExpanded(uint256,uint256,uint256)" ||
		expandedEvent.Inputs[0].Indexed || expandedEvent.Inputs[1].Indexed || !expandedEvent.Inputs[2].Indexed {
		t.Fatalf("BatchRingExpanded must index only the triggering batch: %v", expandedEvent)
	}
	cutoverEvent, ok := current.Events["SubmitterContractUpdated"]
	if !ok || len(cutoverEvent.Inputs) != 3 ||
		!cutoverEvent.Inputs[2].Indexed || cutoverEvent.Inputs[2].Type.String() != "uint256" {
		t.Fatalf("SubmitterContractUpdated must index the cutover batch: %v", cutoverEvent)
	}
}

func TestRollupDeployedBytecodeFitsContractSizeLimit(t *testing.T) {
	deployed, err := hex.DecodeString(strings.TrimPrefix(RollupDeployedBin, "0x"))
	if err != nil {
		t.Fatalf("decode generated Rollup deployed bytecode: %v", err)
	}
	// EIP-170.
	if len(deployed) == 0 || len(deployed) > 24576 {
		t.Fatalf("Rollup deployed bytecode is %d bytes, want 1..24576", len(deployed))
	}
}

func TestCurrentSubmitterBindingShape(t *testing.T) {
	current, err := SubmitterMetaData.GetAbi()
	if err != nil || current == nil {
		t.Fatalf("parse generated Submitter ABI: %v", err)
	}
	for _, name := range []string{
		"addSubmitter",
		"challengeDeposit",
		"claimSlashRemaining",
		"claimWithdrawal",
		"initialize",
		"isActive",
		"removeSubmitter",
		"slash",
		"stake",
		"withdraw",
		"withdrawalBatchIndex",
	} {
		if _, ok := current.Methods[name]; !ok {
			t.Fatalf("generated Submitter ABI is missing %s", name)
		}
	}

	method := current.Methods["withdrawalBatchIndex"]
	if got := hex.EncodeToString(method.ID); got != "3bf1944b" {
		t.Fatalf("withdrawalBatchIndex selector = %s, want 3bf1944b", got)
	}
	if len(method.Inputs) != 1 || method.Inputs[0].Type.String() != "address" {
		t.Fatalf("withdrawalBatchIndex input must be address: %v", method.Inputs)
	}
	if len(method.Outputs) != 1 || method.Outputs[0].Type.String() != "uint256" {
		t.Fatalf("withdrawalBatchIndex output must be uint256: %v", method.Outputs)
	}

	stake := current.Methods["stake"]
	if got := hex.EncodeToString(stake.ID); got != "26476204" {
		t.Fatalf("stake selector = %s, want 26476204", got)
	}
	if len(stake.Inputs) != 1 || stake.Inputs[0].Type.String() != "address" {
		t.Fatalf("stake input must identify the credited submitter: %v", stake.Inputs)
	}
}

func TestCurrentStorageLayoutsAreGenerated(t *testing.T) {
	// The per-batch mappings keep their slots under their legacy names. The batch ring is appended.
	wantRollupSlots := map[string]uint{
		"submitterContract":               151,
		"_legacyBatchDataStore":           162,
		"_legacyCommittedStateRoots":      171,
		"_legacyBatchBlobVersionedHashes": 173,
		"legacyCutoverBatchIndex":         174,
		"batchRingStartIndex":             175,
		"highestRevertedBatchIndex":       175,
		"currentRingSize":                 175,
		"_ringPhases":                     175,
		"_batchRing":                      176,
		"_cumulativeChallengeDelay":       177,
	}

	// Capacity and growth phases must fit in previously unused bytes of slot 175.
	packed := map[string]struct {
		offset uint
		typ    string
	}{
		"batchRingStartIndex":       {0, "uint64"},
		"highestRevertedBatchIndex": {8, "uint64"},
		"currentRingSize":           {16, "uint16"},
		"_ringPhases":               {18, "uint64"},
	}
	for _, entry := range RollupStorageLayout.Storage {
		if entry.Label == "pendingBatchCount" {
			t.Fatal("Rollup storage layout must not contain pendingBatchCount")
		}
		if entry.Label == "_legacyBatchDataStore" {
			mapping := RollupStorageLayout.Types[entry.Type]
			if size := RollupStorageLayout.Types[mapping.Value].NumberOfBytes; size != 4*32 {
				t.Fatalf("Rollup BatchData occupies %d bytes, want four slots", size)
			}
		}
		if entry.Label == "_batchRing" {
			mapping := RollupStorageLayout.Types[entry.Type]
			if size := RollupStorageLayout.Types[mapping.Value].NumberOfBytes; size != 6*32 {
				t.Fatalf("Rollup BatchRingEntry occupies %d bytes, want six slots", size)
			}
		}
		if want, ok := wantRollupSlots[entry.Label]; ok {
			if entry.Slot != want {
				t.Fatalf("Rollup %s slot = %d, want %d", entry.Label, entry.Slot, want)
			}
			if field, packedField := packed[entry.Label]; packedField {
				if entry.Offset != field.offset || RollupStorageLayout.Types[entry.Type].Label != field.typ {
					t.Fatalf("unexpected Rollup packed field: %+v", entry)
				}
			}
			delete(wantRollupSlots, entry.Label)
		}
	}
	if len(wantRollupSlots) != 0 {
		t.Fatalf("Rollup storage layout is missing entries: %v", wantRollupSlots)
	}

	wantSubmitterSlots := map[string]uint{
		"withdrawing":          158,
		"withdrawalBatchIndex": 159,
	}
	foundFinalGap := false
	for _, entry := range SubmitterStorageLayout.Storage {
		if want, ok := wantSubmitterSlots[entry.Label]; ok {
			if entry.Slot != want {
				t.Fatalf("Submitter %s slot = %d, want %d", entry.Label, entry.Slot, want)
			}
			delete(wantSubmitterSlots, entry.Label)
		}
		if entry.Label == "__gap" && entry.Slot == 160 {
			layoutType := SubmitterStorageLayout.Types[entry.Type]
			if layoutType.Label != "uint256[49]" {
				t.Fatalf("Submitter final gap type = %s, want uint256[49]", layoutType.Label)
			}
			foundFinalGap = true
		}
	}
	if len(wantSubmitterSlots) != 0 {
		t.Fatalf("Submitter storage layout is missing entries: %v", wantSubmitterSlots)
	}
	if !foundFinalGap {
		t.Fatal("Submitter storage layout is missing the final gap at slot 160")
	}
}
