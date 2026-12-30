package derivation

import (
	"morph-l2/node/db"
)

// The L2 execution client acknowledges NewSafeL2Block before the block is
// durable: morph-reth keeps the newest blocks in memory and only flushes them
// on a threshold or a graceful shutdown. After an unclean stop it comes back
// with a head below what derivation already applied, while the L1 cursor in
// node-data has moved past the batch holding the lost blocks. In layer1 mode
// L1 is the only block source, so the next batch can never connect.
//
// To recover, derivation keeps a record of the most recently derived batches
// (committed atomically with the cursor) and, at the start of each poll,
// compares the execution client's head against them. A head below the newest
// recorded batch means blocks were lost: the cursor is rewound to the batch
// holding the first missing block, and the normal path derives it again
// (derive() skips the blocks that survived).
//
// The records are a best-effort backup, not a source of truth: they only ever
// trigger a rewind they can fully carry out. When they cannot (the loss is
// older than the retained records, or the batch lies below startHeight), the
// check logs and steps aside, and the poll proceeds exactly as it would
// without it, so an operator rewinding the L1 cursor by hand works as before.

// mergeDerivationBatches appends the batches derived in this poll to the
// retained records and trims the result to the retention window.
//
// An added batch replaces every existing record that reaches into its L2
// range, so re-deriving a batch (after a rewind, or an L1 reorg that moved its
// commit tx to another L1 block) never leaves two records for the same blocks.
// Trimming walks back from the newest record and stops at the first one that
// brings the covered block count above retentionBlocks; older ones are dropped.
func mergeDerivationBatches(existing, added []*db.DerivationBatch, retentionBlocks uint64) []*db.DerivationBatch {
	merged := existing
	for _, batch := range added {
		keep := len(merged)
		for keep > 0 && merged[keep-1].LastBlockNumber >= batch.FirstBlockNumber {
			keep--
		}
		merged = append(merged[:keep:keep], batch)
	}

	var covered uint64
	for i := len(merged) - 1; i >= 0; i-- {
		covered += merged[i].LastBlockNumber - merged[i].FirstBlockNumber + 1
		if covered > retentionBlocks {
			return merged[i:]
		}
	}
	return merged
}

// findDerivationBatch returns the record whose L2 range contains blockNumber,
// or nil when no retained record covers it.
func findDerivationBatch(batches []*db.DerivationBatch, blockNumber uint64) *db.DerivationBatch {
	for _, batch := range batches {
		if batch.FirstBlockNumber <= blockNumber && blockNumber <= batch.LastBlockNumber {
			return batch
		}
	}
	return nil
}

// commitProgress advances the L1 cursor to l1Height, recording the batches
// derived in this poll in the same write. faults, when not nil, is the fault
// detector as this poll left it: its changes go into that write too, after
// which it becomes the live detector and the gauge is updated.
func (d *Derivation) commitProgress(l1Height uint64, derived []*db.DerivationBatch, faults *FaultDetector) {
	// nil leaves the batch records as they are.
	var batches []*db.DerivationBatch
	if len(derived) > 0 {
		batches = mergeDerivationBatches(d.db.ReadDerivationBatches(), derived, d.batchRetentionBlocks)
	}
	switch {
	case faults != nil:
		d.db.WriteDerivationProgressWithFaults(l1Height, batches, faults.pendingUpdate())
		d.faultDetector = faults
		d.reportFirstFaultyBatch()
	case batches != nil:
		d.db.WriteDerivationProgress(l1Height, batches)
	default:
		d.db.WriteLatestDerivationL1Height(l1Height)
	}
}

// recoverL2BlockLoss checks whether the execution client's head fell below the
// blocks derivation already applied and, if so, rewinds the L1 cursor so the
// missing blocks are derived again. It returns true only when it rewound the
// cursor, so the current poll must stop and the next one re-derives from the
// new cursor. In every other case it returns false and leaves the poll alone.
func (d *Derivation) recoverL2BlockLoss(l2Latest uint64) bool {
	batches := d.db.ReadDerivationBatches()
	if len(batches) == 0 {
		return false
	}
	derivedHead := batches[len(batches)-1].LastBlockNumber
	if l2Latest >= derivedHead {
		return false
	}

	firstMissing := l2Latest + 1
	batch := findDerivationBatch(batches, firstMissing)
	if batch == nil {
		d.logger.Error("L2 execution client lost more blocks than the retained batch records cover; "+
			"automatic recovery skipped. Restart once with --derivation.reset-l1-height set below the L1 block of the batch "+
			"holding block l2Latest+1",
			"l2Latest", l2Latest,
			"derivedHead", derivedHead,
			"oldestRecoverableBlock", batches[0].FirstBlockNumber,
			"batchRetentionBlocks", d.batchRetentionBlocks)
		return false
	}

	// rewindAndReset never goes below startHeight, so a batch under it cannot
	// be re-derived this way; rewinding would only repeat on every poll.
	if batch.L1BlockNumber < d.startHeight {
		d.logger.Error("batch holding the first missing L2 block lies below derivation startHeight; "+
			"automatic recovery skipped",
			"l2Latest", l2Latest,
			"batchIndex", batch.BatchIndex,
			"batchL1Height", batch.L1BlockNumber,
			"startHeight", d.startHeight)
		return false
	}

	// The cursor is already at or before this batch (e.g. an operator moved it
	// back by hand): the poll re-fetches the batch without any rewind.
	if cursor := d.db.ReadLatestDerivationL1Height(); cursor == nil || *cursor < batch.L1BlockNumber {
		return false
	}

	d.logger.Error("L2 execution client head is behind the derived batches; rewinding the L1 cursor to derive the missing blocks again",
		"l2Latest", l2Latest,
		"derivedHead", derivedHead,
		"missingBlocks", derivedHead-l2Latest,
		"batchIndex", batch.BatchIndex,
		"rewindToL1Height", batch.L1BlockNumber)
	d.rewindAndReset(batch.L1BlockNumber)
	return true
}
