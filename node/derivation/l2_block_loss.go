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
// derived in this poll in the same write.
func (d *Derivation) commitProgress(l1Height uint64, derived []*db.DerivationBatch) {
	if len(derived) == 0 {
		d.db.WriteLatestDerivationL1Height(l1Height)
		return
	}
	batches := mergeDerivationBatches(d.db.ReadDerivationBatches(), derived, d.batchRetentionBlocks)
	d.db.WriteDerivationProgress(l1Height, batches)
}

// recoverL2BlockLoss checks whether the execution client's head fell below the
// blocks derivation already applied and, if so, rewinds the L1 cursor so the
// missing blocks are derived again. It returns true when the current poll must
// stop: either the cursor was rewound, or the loss reaches further back than
// the retained records and cannot be recovered automatically.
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
			"derivation cannot recover by itself and is stopped. Restore the execution client to at least "+
			"oldestRecoverableBlock-1, or rewind the derivation L1 cursor manually",
			"l2Latest", l2Latest,
			"derivedHead", derivedHead,
			"oldestRecoverableBlock", batches[0].FirstBlockNumber,
			"batchRetentionBlocks", d.batchRetentionBlocks)
		return true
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
