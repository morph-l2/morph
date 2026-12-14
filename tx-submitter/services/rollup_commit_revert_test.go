package services

import (
	"errors"
	"math/big"
	"testing"

	"github.com/morph-l2/go-ethereum/eth"
	"github.com/stretchr/testify/require"
)

// The Rollup keeps per-batch data in a ring of 4096 entries: with 4095 batches
// awaiting finalization every commit reverts with "batch ring full" until a
// batch is finalized. eth_estimateGas reports that revert, and a commit that
// can only revert must not be broadcast, with or without the rough gas
// fallback: a reverting blob tx is still charged its full blob fee.
func TestRollupDoesNotSendACommitThatReverts(t *testing.T) {
	// Rollup.BATCH_RING_SIZE.
	const batchRingSize = 4096

	r, l1Mock, _, rollupContract := setupTestRollup(t)
	r.cfg.RoughEstimateGas = true
	rollupContract.SetLastFinalizedBatchIndex(big.NewInt(10))
	rollupContract.SetLastCommittedBatchIndex(big.NewInt(10 + batchRingSize - 1))
	r.batchCacheLegacy.Set(10+batchRingSize, &eth.RPCRollupBatch{
		Version:           1,
		ParentBatchHeader: headerWithBatchIndex(10 + batchRingSize - 1),
	})

	l1Mock.EstimateGasErr = errors.New("execution reverted: batch ring full")
	for i := 0; i < 3; i++ {
		require.NoError(t, r.rollup())
		require.Zero(t, r.pendingTxs.Len())
		require.Zero(t, r.pendingTxs.GetPindex())
	}

	// Once a batch is finalized the estimate succeeds and the same batch is committed.
	l1Mock.EstimateGasErr = nil
	require.NoError(t, r.rollup())
	require.Equal(t, 1, r.pendingTxs.Len())
	require.EqualValues(t, 10+batchRingSize, r.pendingTxs.GetPindex())
}
