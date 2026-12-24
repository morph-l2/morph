package services

import (
	"errors"
	"math/big"
	"strconv"
	"testing"

	"github.com/morph-l2/go-ethereum/core/types"
	"github.com/morph-l2/go-ethereum/eth"
	"github.com/stretchr/testify/require"

	"morph-l2/common/batch"
)

// Intermediate ring sizes grow on commit. Only the hard limit can require a
// finalization before retrying. Never broadcast a blob tx whose estimate reverts.
func TestRollupDoesNotSendACommitThatReverts(t *testing.T) {
	const maxRingSize = 16384
	const finalized = 10
	const next = finalized + maxRingSize
	for _, rough := range []bool{false, true} {
		t.Run("rough="+strconv.FormatBool(rough), func(t *testing.T) {
			r, l1Mock, _, rollupContract := setupTestRollup(t)
			r.cfg.RoughEstimateGas = rough
			rollupContract.SetLastFinalizedBatchIndex(big.NewInt(finalized))
			rollupContract.SetLastCommittedBatchIndex(big.NewInt(next - 1))
			sidecar, err := batch.MakeBlobTxSidecar(nil, 1)
			require.NoError(t, err)
			r.batchCacheLegacy.Set(next, &eth.RPCRollupBatch{
				Version:           1,
				ParentBatchHeader: headerWithBatchIndex(next - 1),
				Sidecar:           *sidecar,
			})

			l1Mock.EstimateGasErr = errors.New("execution reverted: batch ring full")
			for i := 0; i < 3; i++ {
				require.NoError(t, r.rollup())
				require.Zero(t, r.rollupAcc.pendingTxs.Len())
				require.Zero(t, r.rollupAcc.pendingTxs.GetPindex())
			}

			rollupContract.SetLastFinalizedBatchIndex(big.NewInt(finalized + 1))
			l1Mock.EstimateGasErr = nil
			require.NoError(t, r.rollup())
			require.Equal(t, 1, r.rollupAcc.pendingTxs.Len())
			require.EqualValues(t, next, r.rollupAcc.pendingTxs.GetPindex())
			require.EqualValues(t, types.BlobTxType, r.rollupAcc.pendingTxs.GetAll()[0].Tx.Type())
		})
	}
}
