package batch

import (
	"context"
	"math/big"
	"os"
	"os/signal"
	"sync"
	"testing"
	"time"

	"morph-l2/bindings/bindings"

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
