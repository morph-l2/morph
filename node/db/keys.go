package db

import "encoding/binary"

var (
	syncedL1HeightKey      = []byte("LastSyncedL1Height")
	L1MessagePrefix        = []byte("l1")
	BatchBlockNumberPrefix = []byte("batch")

	derivationL1HeightKey = []byte("LastDerivationL1Height")
	// The hash stored under this prefix is the one L1 reports for the block.
	// Builds that hashed an L1 header without its Amsterdam fields
	// (blockAccessListHash, slotNumber) stored theirs under "derivL1Block";
	// those records are left where they are and never read here, so that they
	// are not taken for a reorg, and an older build started on this database
	// still finds them.
	derivationL1BlockPrefix = []byte("derivL1BlockHash")
	// derivationBatchesKey holds the RLP list of recently derived batches
	// (see DerivationBatch). A single key, not a prefix: the list only spans
	// --derivation.batch-retention-blocks L2 blocks, i.e. a handful of entries.
	derivationBatchesKey = []byte("DerivationBatches")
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
