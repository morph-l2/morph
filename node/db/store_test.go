package db

import (
	"math/big"
	"testing"

	"github.com/morph-l2/go-ethereum/common"
	eth "github.com/morph-l2/go-ethereum/core/types"
	"github.com/stretchr/testify/require"

	"morph-l2/node/types"
)

func TestLatestSyncedL1Height(t *testing.T) {
	db := NewMemoryStore()
	db.WriteLatestSyncedL1Height(100)
	require.EqualValues(t, 100, *db.ReadLatestSyncedL1Height())
	db.WriteLatestSyncedL1Height(101)
	require.EqualValues(t, 101, *db.ReadLatestSyncedL1Height())
}

func TestSyncedL1Messages(t *testing.T) {
	db := NewMemoryStore()

	to := common.BigToAddress(big.NewInt(101))
	msgs := make([]types.L1Message, 0)
	for i := 0; i < 200; i++ {
		msg := types.L1Message{
			L1MessageTx: eth.L1MessageTx{
				QueueIndex: uint64(i),
				Gas:        500000 + uint64(i),
				To:         &to,
				Value:      big.NewInt(3e9),
				Data:       []byte("0x1a2b3c"),
				Sender:     common.BigToAddress(big.NewInt(202)),
			},
			L1TxHash: common.BigToHash(big.NewInt(1111)),
		}
		msgs = append(msgs, msg)
	}
	err := db.WriteSyncedL1Messages(msgs, 20000)
	require.NoError(t, err)

	rangeMsgs := db.ReadL1MessagesInRange(100, 150)
	for i, msg := range rangeMsgs {
		require.EqualValues(t, uint64(i+100), msg.QueueIndex)
	}
	require.EqualValues(t, 51, len(rangeMsgs))
	require.EqualValues(t, 20000, *db.ReadLatestSyncedL1Height())

	msg := db.ReadL1MessageByIndex(190)
	require.EqualValues(t, 190, msg.QueueIndex)

	msg = db.ReadL1MessageByIndex(200)
	require.Nil(t, msg)
}

func TestDerivationProgress(t *testing.T) {
	db := NewMemoryStore()
	require.Nil(t, db.ReadDerivationBatches())

	batches := []*DerivationBatch{
		{L1BlockNumber: 10, BatchIndex: 1, FirstBlockNumber: 1, LastBlockNumber: 50},
		{L1BlockNumber: 20, BatchIndex: 2, FirstBlockNumber: 51, LastBlockNumber: 100},
	}
	db.WriteDerivationProgress(25, batches)
	require.EqualValues(t, 25, *db.ReadLatestDerivationL1Height())
	require.Equal(t, batches, db.ReadDerivationBatches())

	// The records are replaced, not appended, and an empty list round-trips.
	db.WriteDerivationProgress(9, nil)
	require.EqualValues(t, 9, *db.ReadLatestDerivationL1Height())
	require.Empty(t, db.ReadDerivationBatches())

	// Moving the cursor alone leaves the records in place.
	db.WriteDerivationProgress(25, batches[:1])
	db.WriteLatestDerivationL1Height(30)
	require.Equal(t, batches[:1], db.ReadDerivationBatches())
}

func TestFaultDetectionState(t *testing.T) {
	db := NewMemoryStore()

	faulty, initialized := db.ReadFaultyBatches()
	require.False(t, initialized)
	require.Empty(t, faulty)
	require.Empty(t, db.ReadLocalBatchRoots())

	roots := func(batchIndex uint64) *LocalBatchRoots {
		return &LocalBatchRoots{
			BatchIndex:      batchIndex,
			LastBlockNumber: batchIndex * 100,
			StateRoot:       common.BigToHash(big.NewInt(int64(batchIndex))),
			WithdrawalRoot:  common.BigToHash(big.NewInt(int64(batchIndex + 1000))),
		}
	}
	faultyBatch := &FaultyBatch{
		BatchIndex:       6,
		BatchHash:        common.HexToHash("0x06"),
		L1BlockNumber:    150,
		TxHash:           common.HexToHash("0x66"),
		L1StateRoot:      common.HexToHash("0xa6"),
		L1WithdrawalRoot: common.HexToHash("0xb6"),
	}

	// An empty list still marks the state as initialized.
	db.WriteDerivationProgressWithFaults(100, nil, &FaultDetectionUpdate{})
	faulty, initialized = db.ReadFaultyBatches()
	require.True(t, initialized)
	require.Empty(t, faulty)
	require.EqualValues(t, 100, *db.ReadLatestDerivationL1Height())
	require.Nil(t, db.ReadDerivationBatches(), "nil batches leave the batch records untouched")

	// Cursor, batch records, faulty list and local roots move in one write.
	batches := []*DerivationBatch{{L1BlockNumber: 150, BatchIndex: 6, FirstBlockNumber: 501, LastBlockNumber: 600}}
	db.WriteDerivationProgressWithFaults(200, batches, &FaultDetectionUpdate{
		FaultyBatches: []*FaultyBatch{faultyBatch},
		LocalRoots:    []*LocalBatchRoots{roots(5), roots(6), roots(300)},
	})
	faulty, initialized = db.ReadFaultyBatches()
	require.True(t, initialized)
	require.Equal(t, []*FaultyBatch{faultyBatch}, faulty)
	require.Equal(t, []*LocalBatchRoots{roots(5), roots(6), roots(300)}, db.ReadLocalBatchRoots())
	require.Equal(t, batches, db.ReadDerivationBatches())
	require.EqualValues(t, 200, *db.ReadLatestDerivationL1Height())

	// Local roots are replaced and pruned per batch index; the faulty list is
	// replaced as a whole; the batch records stay when batches is nil.
	replaced := roots(6)
	replaced.StateRoot = common.HexToHash("0xfeed")
	db.WriteDerivationProgressWithFaults(300, nil, &FaultDetectionUpdate{
		LocalRoots:       []*LocalBatchRoots{replaced},
		PrunedLocalRoots: []uint64{5},
	})
	faulty, initialized = db.ReadFaultyBatches()
	require.True(t, initialized)
	require.Empty(t, faulty)
	require.Equal(t, []*LocalBatchRoots{replaced, roots(300)}, db.ReadLocalBatchRoots())
	require.Equal(t, batches, db.ReadDerivationBatches())

	// Deleting returns to the never-initialized state and leaves the rest of
	// the derivation progress alone.
	db.DeleteFaultDetectionState()
	faulty, initialized = db.ReadFaultyBatches()
	require.False(t, initialized)
	require.Empty(t, faulty)
	require.Empty(t, db.ReadLocalBatchRoots())
	require.EqualValues(t, 300, *db.ReadLatestDerivationL1Height())
	require.Equal(t, batches, db.ReadDerivationBatches())
}
