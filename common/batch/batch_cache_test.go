package batch

import (
	"context"
	"math/big"
	"math/rand"
	"os"
	"os/signal"
	"sync"
	"testing"
	"time"

	"morph-l2/bindings/bindings"
	"morph-l2/common/blob"

	"github.com/morph-l2/go-ethereum/common"
	ethtypes "github.com/morph-l2/go-ethereum/core/types"
	"github.com/morph-l2/go-ethereum/log"
	"github.com/stretchr/testify/require"
)

func init() {
	var err error
	rollupContract, err = bindings.NewRollup(rollupAddr, l1Client)
	if err != nil {
		panic(err)
	}
	l2Gov, err = NewL2Gov(l2Client)
	if err != nil {
		panic(err)
	}
}

type retryL2Client struct {
	*transitionReplayL2Client
	blockTwoReads int
}

func (c *retryL2Client) BlockByNumber(ctx context.Context, number *big.Int) (*ethtypes.Block, error) {
	if number.Uint64() == 2 {
		c.blockTwoReads++
		// Fail the timestamp lookup after the capacity check has staged block 2.
		if c.blockTwoReads == 2 {
			return nil, context.DeadlineExceeded
		}
	}
	return c.transitionReplayL2Client.BlockByNumber(ctx, number)
}

func TestAssembleCurrentBatchHeaderRetriesUnpackedBlock(t *testing.T) {
	blocks := make(map[uint64]*ethtypes.Block)
	for n := uint64(1); n <= 3; n++ {
		blocks[n] = ethtypes.NewBlockWithHeader(&ethtypes.Header{Number: new(big.Int).SetUint64(n), Time: n})
	}
	parent := makeTestHeader(0)
	cache := newTransitionBatchCache(openTestKV(t), nil)
	cache.parentBatchHeader = &parent
	cache.l2Clients = &retryL2Client{transitionReplayL2Client: &transitionReplayL2Client{blocks: blocks}}
	cache.l2Gov = &transitionReplayL2Gov{}
	cache.setInitialized()

	require.ErrorIs(t, cache.AssembleCurrentBatchHeader(), context.DeadlineExceeded)
	require.Equal(t, uint64(1), cache.lastPackedBlockHeight)
	require.Equal(t, uint64(2), cache.currentBlockNumber)

	require.NoError(t, cache.AssembleCurrentBatchHeader())
	require.Equal(t, uint64(3), cache.lastPackedBlockHeight)
	require.Equal(t, uint16(3), cache.batchData.BlockNum())
}

func TestAssembleCurrentBatchRetriesUnpackedBlock(t *testing.T) {
	kv := &failingWriteBatchKV{SealedBatchKV: openTestKV(t), err: errWriteBatchUnavailable}
	rollup, _ := storeTransitionWindow(t, kv, transitionCutover, common.Hash{})
	cache := newTransitionBatchCache(kv, rollup)
	require.NoError(t, cache.InitAndSyncFromDatabase())
	start := cache.lastPackedBlockHeight + 1
	blocks := make(map[uint64]*ethtypes.Block)
	for n := start; n <= start+3; n++ {
		blocks[n] = ethtypes.NewBlockWithHeader(&ethtypes.Header{Number: new(big.Int).SetUint64(n), Time: n})
	}
	cache.l2Clients = &transitionReplayL2Client{blocks: blocks}
	cache.l2Gov = &transitionReplayL2Gov{}
	cache.blockInterval = 3

	// The third block triggers sealing of the first two before it can be packed.
	kv.fail = true
	for range 2 {
		require.ErrorIs(t, cache.AssembleCurrentBatchHeader(), errWriteBatchUnavailable)
		require.Equal(t, start+1, cache.lastPackedBlockHeight)
		require.Equal(t, uint16(2), cache.batchData.BlockNum())
	}

	kv.fail = false
	require.NoError(t, cache.AssembleCurrentBatchHeader())
	sealed, ok := cache.GetSealedBatch(transitionCutover + 1)
	require.True(t, ok)
	require.Equal(t, start+1, sealed.LastBlockNumber)
	require.Equal(t, start+3, cache.lastPackedBlockHeight)
	require.Equal(t, uint16(2), cache.batchData.BlockNum())
	first, err := HeightFromBlockContextBytes(cache.batchData.blockContexts[:60])
	require.NoError(t, err)
	require.Equal(t, start+2, first)
}

func TestAssembleCurrentBatchSplitsBeforeCompressionOverflow(t *testing.T) {
	kv := openTestKV(t)
	rollup, _ := storeTransitionWindow(t, kv, transitionCutover, common.Hash{})
	cache := newTransitionBatchCache(kv, rollup)
	require.NoError(t, cache.InitAndSyncFromDatabase())
	cache.isBatchV2Upgraded = func(uint64) bool { return true }
	cache.maxBlobCount = 6
	start := cache.lastPackedBlockHeight + 1
	limit := cache.maxBlobCount * blob.MaxBlobBytesSize

	// Size the two blocks together just below the raw limit, with incompressible data.
	rng := rand.New(rand.NewSource(1))
	blocks := make(map[uint64]*ethtypes.Block)
	combined := NewBatchData()
	firstSize := limit*96/100 + 1
	for i, size := range []int{firstSize, limit - firstSize - 12} {
		n := start + uint64(i)
		header := &ethtypes.Header{Number: new(big.Int).SetUint64(n), Time: n}
		ctx := BuildBlockContext(header, 1, 0)
		data := make([]byte, size-len(ctx))
		_, err := rng.Read(data)
		require.NoError(t, err)
		tx := ethtypes.NewTx(&ethtypes.LegacyTx{Data: data})
		overhead := int(tx.Size()) - len(data)
		tx = ethtypes.NewTx(&ethtypes.LegacyTx{Data: data[:len(data)-overhead]})
		blocks[n] = ethtypes.NewBlockWithHeader(header).WithBody([]*ethtypes.Transaction{tx}, nil)
		payload, err := tx.MarshalBinary()
		require.NoError(t, err)
		combined.Append(ctx, payload, nil)
	}
	raw := combined.TxsPayloadV2()
	require.Len(t, raw, limit-12)
	compressed, err := blob.CompressBatchBytes(raw)
	require.NoError(t, err)
	t.Logf("raw=%d compressed=%d limit=%d", len(raw), len(compressed), limit)
	require.Greater(t, len(compressed), limit)

	cache.l2Clients = &transitionReplayL2Client{blocks: blocks}
	cache.l2Gov = &transitionReplayL2Gov{}
	require.NoError(t, cache.AssembleCurrentBatchHeader())
	sealed, ok := cache.GetSealedBatch(transitionCutover + 1)
	require.True(t, ok)
	require.Equal(t, start, sealed.LastBlockNumber)
	require.Len(t, sealed.Sidecar.Blobs, 6)
	require.Equal(t, start+1, cache.lastPackedBlockHeight)
	require.Equal(t, uint16(1), cache.batchData.BlockNum())
	require.Equal(t, combined.TxsPayload()[firstSize-60:], cache.batchData.TxsPayload())
}

func TestBatchCapacityUsesCompressedSizeNearLimit(t *testing.T) {
	batch := NewBatchData()
	payload := make([]byte, blob.MaxBlobBytesSize)
	exceeded, err := batch.WillExceedCompressedSizeLimit(make([]byte, 60), payload[:len(payload)-60], 1)
	require.NoError(t, err)
	require.False(t, exceeded)
	exceeded, err = batch.EstimateCompressedSizeWithNewPayload(payload, 1)
	require.NoError(t, err)
	require.False(t, exceeded)

	_, err = rand.New(rand.NewSource(1)).Read(payload)
	require.NoError(t, err)
	exceeded, err = batch.EstimateCompressedSizeWithNewPayload(payload, 1)
	require.NoError(t, err)
	require.True(t, exceeded)
}

func TestBatchCacheInitServer(t *testing.T) {
	testDB := openTestKV(t)
	cache := NewBatchCache(nil, nil, 2, 0, globalBlockIntervalForTest, globalBatchTimeoutForTest, l1Client, &SingleL2Client{C: l2Client}, rollupContract, l2Gov, testDB)

	var batchCacheSyncMu sync.Mutex

	go func() {
		batchCacheSyncMu.Lock()
		defer batchCacheSyncMu.Unlock()
		for {
			if err := cache.InitAndSyncFromDatabase(); err != nil {
				log.Error("init and sync from database failed, wait for the next try", "error", err)
				time.Sleep(5 * time.Second)
				continue
			}
			break
		}
	}()

	go testLoop(cache.ctx, 5*time.Second, func() {
		batchCacheSyncMu.Lock()
		defer batchCacheSyncMu.Unlock()
		err := cache.AssembleCurrentBatchHeader()
		if err != nil {
			log.Error("Assemble current batch failed, wait for the next try", "error", err)
		}
	})

	interrupt := make(chan os.Signal, 1)
	signal.Notify(interrupt, os.Interrupt)
	<-interrupt
}

func TestBatchCacheInit(t *testing.T) {
	testDB := openTestKV(t)
	cache := NewBatchCache(nil, nil, 2, 0, globalBlockIntervalForTest, globalBatchTimeoutForTest, l1Client, &SingleL2Client{C: l2Client}, rollupContract, l2Gov, testDB)
	err := cache.InitAndSyncFromRollup()
	require.NoError(t, err)
}

func TestBatchCacheInitByBlockRange(t *testing.T) {
	testDB := openTestKV(t)
	cache := NewBatchCache(nil, nil, 2, 0, globalBlockIntervalForTest, globalBatchTimeoutForTest, l1Client, &SingleL2Client{C: l2Client}, rollupContract, l2Gov, testDB)
	err := cache.InitFromRollupByRange()
	require.NoError(t, err)
}
