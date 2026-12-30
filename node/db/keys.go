package db

import "encoding/binary"

var (
	syncedL1HeightKey      = []byte("LastSyncedL1Height")
	L1MessagePrefix        = []byte("l1")
	BatchBlockNumberPrefix = []byte("batch")

	derivationL1HeightKey   = []byte("LastDerivationL1Height")
	derivationL1BlockPrefix = []byte("derivL1Block")
	// derivationBatchesKey holds the RLP list of recently derived batches
	// (see DerivationBatch). A single key, not a prefix: the list only spans
	// --derivation.batch-retention-blocks L2 blocks, i.e. a handful of entries.
	derivationBatchesKey = []byte("DerivationBatches")

	// faultyBatchesKey holds the RLP list of faulty batch commits (see
	// FaultyBatch). The key exists, possibly with an empty list, once fault
	// detection has been initialized.
	faultyBatchesKey = []byte("DerivationFaultyBatches")
	// localBatchRootsPrefix + batchIndex holds the locally executed roots of
	// one monitored batch (see LocalBatchRoots).
	localBatchRootsPrefix = []byte("derivLocalRoots")
)

// encodeBlockNumber encodes an L1 enqueue index as big endian uint64
func encodeEnqueueIndex(index uint64) []byte {
	enc := make([]byte, 8)
	binary.BigEndian.PutUint64(enc, index)
	return enc
}

// L1MessageKey = L1MessagePrefix + enqueueIndex (uint64 big endian)
func L1MessageKey(enqueueIndex uint64) []byte {
	return append(L1MessagePrefix, encodeEnqueueIndex(enqueueIndex)...)
}

// BatchBlockNumberKey = BatchBlockNumberKeyPrefix + batchIndex (uint64 big endian)
func BatchBlockNumberKey(batchIndex uint64) []byte {
	return append(BatchBlockNumberPrefix, encodeEnqueueIndex(batchIndex)...)
}

// DerivationL1BlockKey = derivationL1BlockPrefix + l1Height (uint64 big endian).
// Used by SPEC-005 §4.7.6 L1 reorg detection: derivation records the hash of
// each L1 block it has scanned for commit batch logs so a later poll can
// detect a divergence and rewind the cursor.
func DerivationL1BlockKey(l1Height uint64) []byte {
	return append(derivationL1BlockPrefix, encodeEnqueueIndex(l1Height)...)
}

// LocalBatchRootsKey = localBatchRootsPrefix + batchIndex (uint64 big endian).
func LocalBatchRootsKey(batchIndex uint64) []byte {
	return append(localBatchRootsPrefix, encodeEnqueueIndex(batchIndex)...)
}
