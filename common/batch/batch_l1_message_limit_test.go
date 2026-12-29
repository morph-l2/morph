package batch

import (
	"math"
	"math/big"
	"testing"

	"github.com/morph-l2/go-ethereum/common"
	ethtypes "github.com/morph-l2/go-ethereum/core/types"
	"github.com/stretchr/testify/require"
	"github.com/syndtr/goleveldb/leveldb"
)

func newL1MessageCache(kv SealedBatchKV, limit uint64, counts ...int) *BatchCache {
	blocks := make(map[uint64]*ethtypes.Block)
	var queueIndex uint64
	for i, count := range counts {
		n := uint64(i + 1)
		txs := make([]*ethtypes.Transaction, count)
		for j := range txs {
			txs[j] = ethtypes.NewTx(&ethtypes.L1MessageTx{QueueIndex: queueIndex, To: &common.Address{}})
			queueIndex++
		}
		header := &ethtypes.Header{Number: new(big.Int).SetUint64(n), Time: n}
		blocks[n] = ethtypes.NewBlockWithHeader(header).WithBody(txs, nil)
	}
	cache := NewBatchCache(nil, func(uint64) bool { return true }, 6, limit, 0, 60, nil,
		&transitionReplayL2Client{blocks: blocks}, nil, &transitionReplayL2Gov{}, kv)
	parent := makeTestHeader(0)
	cache.parentBatchHeader = &parent
	cache.setInitialized()
	return cache
}

func TestL1MessageLimitSealsBeforeOverflowAndRetries(t *testing.T) {
	kv := &failingWriteBatchKV{SealedBatchKV: openTestKV(t), fail: true, err: errWriteBatchUnavailable}
	cache := newL1MessageCache(kv, 256, 100, 100, 55, 1, 0, 1, 40)

	// Reaching 256 and then adding a zero-message block must not trigger a seal.
	require.ErrorIs(t, cache.AssembleCurrentBatchHeader(), errWriteBatchUnavailable)
	require.Empty(t, cache.sealedBatches)
	require.Equal(t, uint64(5), cache.lastPackedBlockHeight)
	require.Equal(t, uint64(256), cache.totalL1MessagePopped)
	require.Equal(t, uint64(6), cache.currentBlockNumber)

	kv.fail = false
	require.NoError(t, cache.AssembleCurrentBatchHeader())
	require.Len(t, cache.sealedBatches, 1)
	sealed, ok := cache.GetSealedBatch(1)
	require.True(t, ok)
	require.Equal(t, uint64(5), sealed.LastBlockNumber)
	require.Equal(t, uint16(256), sealed.NumL1Messages)
	popped, err := cache.parentBatchHeader.L1MessagePopped()
	require.NoError(t, err)
	require.Equal(t, uint64(sealed.NumL1Messages), popped)
	total, err := cache.parentBatchHeader.TotalL1MessagePopped()
	require.NoError(t, err)
	require.Equal(t, uint64(256), total)
	require.Equal(t, uint64(7), cache.lastPackedBlockHeight)
	require.Equal(t, uint16(2), cache.batchData.BlockNum())
	require.Equal(t, uint16(41), cache.batchData.l1TxNum)
	require.Len(t, cache.batchData.l1TxHashes, 41*common.HashLength)
	require.Equal(t, uint64(297), cache.totalL1MessagePopped)
}

func TestL1MessageLimitSimultaneousTriggers(t *testing.T) {
	cache := newL1MessageCache(openTestKV(t), 256, 100, 100, 30, 40)
	cache.batchTimeOut = 3
	cache.blockInterval = 4
	require.NoError(t, cache.AssembleCurrentBatchHeader())
	require.Len(t, cache.sealedBatches, 1)
	require.Equal(t, uint16(230), cache.sealedBatches[1].NumL1Messages)
	require.Equal(t, uint16(40), cache.batchData.l1TxNum)
	require.Equal(t, uint16(1), cache.batchData.BlockNum())
}

func TestL1MessageLimitRejectsOversizedBlock(t *testing.T) {
	cache := newL1MessageCache(openTestKV(t), 256, 1, 257)
	for range 2 {
		require.ErrorContains(t, cache.AssembleCurrentBatchHeader(), "block 2 contains 257 L1 messages, exceeding batch limit 256")
		require.Empty(t, cache.sealedBatches)
		require.Equal(t, uint64(1), cache.lastPackedBlockHeight)
		require.Equal(t, uint64(1), cache.totalL1MessagePopped)
	}
}

func TestL1MessageLimitPreservesCommittedBatch(t *testing.T) {
	original := newL1MessageCache(openTestKV(t), 0, 100, 100, 100)
	require.NoError(t, original.AssembleCurrentBatchHeader())
	require.Empty(t, original.sealedBatches)
	index, header, _, err := original.SealBatch(3, nil)
	require.NoError(t, err)
	hash, err := header.Hash()
	require.NoError(t, err)

	replay := newL1MessageCache(openTestKV(t), 256, 100, 100, 100)
	replay.rollupContract = &transitionRollupReader{committedHash: map[uint64][32]byte{index: hash}}
	rebuilt, err := replay.assembleBatchHeaderFromL2Blocks(1, 3, &index)
	require.NoError(t, err)
	require.Equal(t, header, *rebuilt)
	require.Equal(t, uint16(300), replay.sealedBatches[index].NumL1Messages)
}

func TestL1MessageLimitPreservesSealedBatchAfterRestart(t *testing.T) {
	dir := t.TempDir()
	db, err := leveldb.OpenFile(dir, nil)
	require.NoError(t, err)
	original := newL1MessageCache(&testLevelDB{db: db}, 0, 100, 100, 100, 100, 100, 100)
	anchor := original.parentBatchHeader
	original.blockInterval = 4 // Seal blocks 1-3, leaving the next three blocks unsealed.
	err = original.AssembleCurrentBatchHeader()
	require.NoError(t, db.Close())
	require.NoError(t, err)
	sealed, ok := original.GetSealedBatch(1)
	require.True(t, ok)
	require.Equal(t, uint16(300), sealed.NumL1Messages)

	// Only genesis is committed. Batch 1 must come from disk, not L1 replay.
	db, err = leveldb.OpenFile(dir, nil)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, db.Close()) })
	anchorHash, err := anchor.Hash()
	require.NoError(t, err)
	rollup := &transitionRollupReader{committedHash: map[uint64][32]byte{0: anchorHash}}
	restarted := NewBatchCache(nil, original.isBatchV2Upgraded, 6, 256, 0, 60, nil,
		original.l2Clients, rollup, original.l2Gov, &testLevelDB{db: db})
	restarted.finalizedBatchHeaderLoader = func(uint64) (*BatchHeaderBytes, error) { return anchor, nil }
	require.NoError(t, restarted.InitAndSyncFromDatabase())
	restored, ok := restarted.GetSealedBatch(1)
	require.True(t, ok)
	require.Equal(t, original.parentBatchHeader, restarted.parentBatchHeader)
	require.Equal(t, sealed.Hash, restored.Hash)
	require.Equal(t, sealed.Sidecar.BlobHashes(), restored.Sidecar.BlobHashes())
	require.Equal(t, uint16(300), restored.NumL1Messages)
	require.Equal(t, uint64(300), restarted.totalL1MessagePopped)

	require.NoError(t, restarted.AssembleCurrentBatchHeader())
	next, ok := restarted.GetSealedBatch(2)
	require.True(t, ok)
	require.Equal(t, uint64(5), next.LastBlockNumber)
	require.Equal(t, uint16(200), next.NumL1Messages)
	require.Equal(t, uint16(100), restarted.batchData.l1TxNum)
	require.Equal(t, uint64(600), restarted.totalL1MessagePopped)
}

func TestSealBatchRejectsInconsistentL1MessageCount(t *testing.T) {
	for _, tc := range []struct {
		name   string
		mutate func(*BatchCache)
	}{
		{"queue delta", func(c *BatchCache) { c.totalL1MessagePopped++ }},
		{"packed count", func(c *BatchCache) { c.batchData.l1TxNum++ }},
		{"partial hash", func(c *BatchCache) { c.batchData.l1TxHashes = append(c.batchData.l1TxHashes, 0) }},
		{"queue underflow", func(c *BatchCache) {
			parent := BatchHeaderV0{TotalL1MessagePopped: math.MaxUint64}.Bytes()
			c.parentBatchHeader = &parent
			c.totalL1MessagePopped = 0 // Unsigned subtraction alone would give the expected count of one.
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cache := newL1MessageCache(openTestKV(t), 256, 1)
			require.NoError(t, cache.AssembleCurrentBatchHeader())
			tc.mutate(cache)
			_, _, _, err := cache.SealBatch(1, nil)
			require.ErrorContains(t, err, "inconsistent L1 message count")
			require.Empty(t, cache.sealedBatches)
			require.Empty(t, cache.sealedBatchHeaders)
			require.Equal(t, uint16(1), cache.batchData.BlockNum())
			_, err = cache.batchStorage.LoadSealedBatch(1)
			require.ErrorIs(t, err, ErrKeyNotFound)
		})
	}

	cache := newL1MessageCache(openTestKV(t), 256, 1)
	require.NoError(t, cache.AssembleCurrentBatchHeader())
	cache.parentBatchHeader = &BatchHeaderBytes{BatchHeaderVersion1}
	_, _, _, err := cache.SealBatch(1, nil)
	require.ErrorIs(t, err, ErrInvalidBatchHeaderLength)
}

func TestL1MessageLimitEncodingBounds(t *testing.T) {
	cache := newL1MessageCache(openTestKV(t), 0, 1)
	_, err := cache.CalculateCapWithProposalBlock(1, common.Hash{})
	require.NoError(t, err)
	cache.batchData.l1TxNum = math.MaxUint16 - 1
	exceeded, err := cache.checkL1MessageCapacity()
	require.NoError(t, err)
	require.False(t, exceeded)
	cache.batchData.l1TxNum = math.MaxUint16
	for _, limit := range []uint64{0, math.MaxUint16 + 1} {
		cache.maxL1MessagesPerBatch = limit
		exceeded, err = cache.checkL1MessageCapacity()
		require.NoError(t, err)
		require.True(t, exceeded)
	}
	require.ErrorContains(t, cache.PackCurrentBlock(1), "exceeds uint16 capacity")
	require.Equal(t, uint16(math.MaxUint16), cache.batchData.l1TxNum)
	require.Zero(t, cache.lastPackedBlockHeight)

	cache = newL1MessageCache(openTestKV(t), 0, math.MaxUint16+1)
	require.ErrorContains(t, cache.AssembleCurrentBatchHeader(), "transaction count 65536 exceeds uint16 capacity")
	require.True(t, cache.IsCurrentEmpty())
}
