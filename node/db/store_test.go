package db

import (
	"math/big"
	"testing"

	"github.com/morph-l2/go-ethereum/common"
	eth "github.com/morph-l2/go-ethereum/core/types"
	"github.com/morph-l2/go-ethereum/rlp"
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

// A build that hashed L1 headers without their Amsterdam fields kept its
// records under "derivL1Block". They are neither read nor removed.
func TestDerivationL1BlocksOfEarlierBuildsAreLeftAlone(t *testing.T) {
	db := NewMemoryStore()
	const height = uint64(4_317_309)
	earlierKey := append([]byte("derivL1Block"), encodeEnqueueIndex(height)...)
	earlier, err := rlp.EncodeToBytes(&DerivationL1Block{Number: height, Hash: [32]byte{1}})
	require.NoError(t, err)
	require.NoError(t, db.db.Put(earlierKey, earlier))

	require.Nil(t, db.ReadDerivationL1Block(height))
	require.Empty(t, db.ReadDerivationL1BlockRange(height-64, height))

	db.WriteDerivationL1Block(&DerivationL1Block{Number: height, Hash: [32]byte{2}})
	require.Equal(t, [32]byte{2}, db.ReadDerivationL1Block(height).Hash)
	db.DeleteDerivationL1BlocksFrom(height)
	require.Nil(t, db.ReadDerivationL1Block(height))

	left, err := db.db.Get(earlierKey)
	require.NoError(t, err)
	require.Equal(t, earlier, left)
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
