package derivation

import (
	"morph-l2/node/db"
	"morph-l2/node/sync"
)

type Database interface {
	Reader
	Writer
	sync.Database
}

type Reader interface {
	ReadLatestDerivationL1Height() *uint64
	// ReadDerivationL1BlockRange returns saved L1 block records in [from, to]
	// inclusive. Used by SPEC-005 §4.7.6 reorg detection.
	ReadDerivationL1BlockRange(from, to uint64) []*db.DerivationL1Block
	// ReadDerivationBatches returns the retained records of recently derived
	// batches, oldest first. Used to recover from L2 block loss.
	ReadDerivationBatches() []*db.DerivationBatch
	// ReadFaultyBatches returns the persisted faulty batch commits; the second
	// result is false when fault detection has never been initialized.
	ReadFaultyBatches() ([]*db.FaultyBatch, bool)
	// ReadLocalBatchRoots returns the persisted local roots of monitored batches.
	ReadLocalBatchRoots() []*db.LocalBatchRoots
}

type Writer interface {
	WriteLatestDerivationL1Height(latest uint64)
	// WriteDerivationL1Block records a scanned L1 block's (number, hash) for
	// later reorg detection.
	WriteDerivationL1Block(block *db.DerivationL1Block)
	// DeleteDerivationL1BlocksFrom drops saved L1 block records at height >=
	// height; used after a reorg is detected to clear stale hashes.
	DeleteDerivationL1BlocksFrom(height uint64)
	// WriteDerivationProgress atomically replaces the retained batch records
	// and moves the derivation L1 cursor.
	WriteDerivationProgress(l1Height uint64, batches []*db.DerivationBatch)
	// WriteDerivationProgressWithFaults moves the derivation L1 cursor and
	// applies a fault detection update in one write. A non-nil batches also
	// replaces the retained batch records; nil leaves them untouched.
	WriteDerivationProgressWithFaults(l1Height uint64, batches []*db.DerivationBatch, update *db.FaultDetectionUpdate)
	// DeleteFaultDetectionState removes all persisted fault detection state.
	DeleteFaultDetectionState()
}
