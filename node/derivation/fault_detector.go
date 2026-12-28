package derivation

import (
	"morph-l2/node/db"
)

// FaultDetector tracks batch commits on L1 whose declared state root or
// withdrawal root differs from the local execution result.
//
// It holds two things:
//
//   - localRoots: the local roots of every monitored batch, by batch index,
//     including batches that checked out. A blobless recommit is judged
//     against them without executing the blocks again.
//   - faultyBatches: the faulty commits that are neither reverted nor
//     finalized, in ascending batch index order, at most one per index. The
//     head is the batch reported by the metric.
//
// The detector is driven by the Rollup events in L1 log order: a CommitBatch
// adds, a RevertBatch truncates the tail, a FinalizeBatch clears the head. It
// knows nothing about verify modes or RPCs; fault_detection.go feeds it.
//
// Not safe for concurrent use: only the derivation loop touches it.
type FaultDetector struct {
	localRoots    map[uint64]*db.LocalBatchRoots
	faultyBatches []*db.FaultyBatch

	// rootChanges marks the localRoots entries changed since the last
	// pendingUpdate: true for written, false for deleted.
	rootChanges map[uint64]bool
}

func newFaultDetector(roots []*db.LocalBatchRoots, faulty []*db.FaultyBatch) *FaultDetector {
	f := &FaultDetector{
		localRoots:    make(map[uint64]*db.LocalBatchRoots, len(roots)),
		faultyBatches: append([]*db.FaultyBatch(nil), faulty...),
		rootChanges:   make(map[uint64]bool),
	}
	for _, r := range roots {
		f.localRoots[r.BatchIndex] = r
	}
	return f
}

// clone returns an independent copy without pending changes. A poll works on
// a clone and swaps it in only after its changes are persisted, so an aborted
// poll leaves no trace.
func (f *FaultDetector) clone() *FaultDetector {
	c := &FaultDetector{
		localRoots:    make(map[uint64]*db.LocalBatchRoots, len(f.localRoots)),
		faultyBatches: append([]*db.FaultyBatch(nil), f.faultyBatches...),
		rootChanges:   make(map[uint64]bool),
	}
	for index, r := range f.localRoots {
		c.localRoots[index] = r
	}
	return c
}

// cachedRoots returns the local roots saved for a batch, or nil.
func (f *FaultDetector) cachedRoots(batchIndex uint64) *db.LocalBatchRoots {
	return f.localRoots[batchIndex]
}

// cacheRoots saves the local roots of a batch, replacing any earlier entry.
func (f *FaultDetector) cacheRoots(roots *db.LocalBatchRoots) {
	f.localRoots[roots.BatchIndex] = roots
	f.rootChanges[roots.BatchIndex] = true
}

// commit records the verdict on a commit of batchIndex; faulty is nil when
// the commit is not faulty. Rollup only accepts the batch after the last
// committed one, so no commit at or above batchIndex is still standing: those
// records are dropped first, which also keeps the list ordered and unique.
func (f *FaultDetector) commit(batchIndex uint64, faulty *db.FaultyBatch) {
	f.revert(batchIndex)
	if faulty != nil {
		f.faultyBatches = append(f.faultyBatches, faulty)
	}
}

// revert drops the faulty records with batch index >= batchIndex. Rollup
// reverts always reach the last committed batch, so every later record goes
// too, whether or not the revert start itself was faulty.
func (f *FaultDetector) revert(batchIndex uint64) {
	keep := len(f.faultyBatches)
	for keep > 0 && f.faultyBatches[keep-1].BatchIndex >= batchIndex {
		keep--
	}
	f.faultyBatches = f.faultyBatches[:keep]
}

// finalize drops the faulty records and local roots with batch index <=
// batchIndex, and returns the dropped faulty records: those batches were
// finalized on L1 while still differing from the local result.
func (f *FaultDetector) finalize(batchIndex uint64) []*db.FaultyBatch {
	drop := 0
	for drop < len(f.faultyBatches) && f.faultyBatches[drop].BatchIndex <= batchIndex {
		drop++
	}
	finalized := f.faultyBatches[:drop]
	f.faultyBatches = f.faultyBatches[drop:]

	for index := range f.localRoots {
		if index <= batchIndex {
			delete(f.localRoots, index)
			f.rootChanges[index] = false
		}
	}
	return finalized
}

// dropAfterL1 drops the faulty records of commits above the given L1 height.
// Used when the L1 cursor is moved back: those commits are judged again when
// the range is replayed. Local roots stay and are overwritten on replay.
func (f *FaultDetector) dropAfterL1(l1Height uint64) {
	f.faultyBatches = faultyBatchesUpToL1(f.faultyBatches, l1Height)
}

// faultyBatchesUpToL1 returns the records whose commit is at or below the
// given L1 height.
func faultyBatchesUpToL1(batches []*db.FaultyBatch, l1Height uint64) []*db.FaultyBatch {
	kept := make([]*db.FaultyBatch, 0, len(batches))
	for _, b := range batches {
		if b.L1BlockNumber <= l1Height {
			kept = append(kept, b)
		}
	}
	return kept
}

// first returns the faulty batch with the lowest index, or nil when there is
// none.
func (f *FaultDetector) first() *db.FaultyBatch {
	if len(f.faultyBatches) == 0 {
		return nil
	}
	return f.faultyBatches[0]
}

// pendingUpdate returns the changes since the previous call, for the caller
// to persist together with the L1 cursor.
func (f *FaultDetector) pendingUpdate() *db.FaultDetectionUpdate {
	update := &db.FaultDetectionUpdate{
		FaultyBatches: append([]*db.FaultyBatch(nil), f.faultyBatches...),
	}
	for index, written := range f.rootChanges {
		if written {
			update.LocalRoots = append(update.LocalRoots, f.localRoots[index])
		} else {
			update.PrunedLocalRoots = append(update.PrunedLocalRoots, index)
		}
	}
	f.rootChanges = make(map[uint64]bool)
	return update
}
