package derivation

import (
	"context"
	"testing"

	"github.com/stretchr/testify/require"
	tmlog "github.com/tendermint/tendermint/libs/log"

	nodedb "morph-l2/node/db"
)

func testBatch(l1Block, index, first, last uint64) *nodedb.DerivationBatch {
	return &nodedb.DerivationBatch{L1BlockNumber: l1Block, BatchIndex: index, FirstBlockNumber: first, LastBlockNumber: last}
}

func TestMergeDerivationBatches(t *testing.T) {
	t.Run("keeps batches until the covered blocks exceed retention", func(t *testing.T) {
		existing := []*nodedb.DerivationBatch{
			testBatch(10, 1, 1, 50),
			testBatch(20, 2, 51, 100),
			testBatch(30, 3, 101, 150),
		}
		added := []*nodedb.DerivationBatch{testBatch(40, 4, 151, 200)}

		// 50 (batch 4) + 50 (batch 3) = 100 is not above 128; batch 2 brings it
		// to 150 and is the last one kept.
		got := mergeDerivationBatches(existing, added, 128)
		require.Equal(t, []*nodedb.DerivationBatch{existing[1], existing[2], added[0]}, got)
	})

	t.Run("a single batch larger than retention is kept alone", func(t *testing.T) {
		existing := []*nodedb.DerivationBatch{testBatch(10, 1, 1, 100)}
		added := []*nodedb.DerivationBatch{testBatch(20, 2, 101, 413)}

		got := mergeDerivationBatches(existing, added, 128)
		require.Equal(t, added, got)
	})

	t.Run("a re-derived batch replaces the records reaching into its range", func(t *testing.T) {
		existing := []*nodedb.DerivationBatch{
			testBatch(10, 1, 1, 50),
			testBatch(20, 2, 51, 100),
			testBatch(30, 3, 101, 150),
		}
		// Batch 2 re-included at another L1 block after an L1 reorg.
		added := []*nodedb.DerivationBatch{testBatch(25, 2, 51, 100)}

		got := mergeDerivationBatches(existing, added, 1000)
		require.Equal(t, []*nodedb.DerivationBatch{existing[0], added[0]}, got)
	})

	t.Run("does not modify the existing slice", func(t *testing.T) {
		existing := []*nodedb.DerivationBatch{testBatch(10, 1, 1, 50), testBatch(20, 2, 51, 100)}
		snapshot := append([]*nodedb.DerivationBatch(nil), existing...)

		mergeDerivationBatches(existing, []*nodedb.DerivationBatch{testBatch(25, 2, 51, 90)}, 1000)
		require.Equal(t, snapshot, existing)
	})
}

func newBlockLossTestDerivation(db *selectorCursorTestDB) *Derivation {
	return &Derivation{
		db:                   db,
		logger:               tmlog.NewNopLogger(),
		metrics:              newDiscardMetrics(),
		batchRetentionBlocks: DefaultBatchRetentionBlocks,
	}
}

// Numbers from morph-l2/morph#1097: the batch at L1 4,078,921 covers L2
// 183,891..184,203, the cursor moved on to 4,078,941, and the execution client
// restarted at 184,198.
func TestRecoverL2BlockLoss(t *testing.T) {
	const (
		batchL1Block = uint64(4_078_921)
		cursor       = uint64(4_078_941)
		derivedHead  = uint64(184_203)
	)
	newDB := func() *selectorCursorTestDB {
		db := newSelectorCursorTestDB()
		db.WriteDerivationProgress(cursor, []*nodedb.DerivationBatch{
			testBatch(4_078_800, 99, 183_578, 183_890),
			testBatch(batchL1Block, 100, 183_891, derivedHead),
		})
		for h := batchL1Block - 2; h <= cursor; h++ {
			db.WriteDerivationL1Block(&nodedb.DerivationL1Block{Number: h})
		}
		return db
	}

	t.Run("no records", func(t *testing.T) {
		db := newSelectorCursorTestDB()
		require.False(t, newBlockLossTestDerivation(db).recoverL2BlockLoss(0))
		require.Nil(t, db.ReadLatestDerivationL1Height())
	})

	t.Run("head at or above the derived head", func(t *testing.T) {
		for _, head := range []uint64{derivedHead, derivedHead + 7} {
			db := newDB()
			require.False(t, newBlockLossTestDerivation(db).recoverL2BlockLoss(head))
			require.Equal(t, cursor, *db.ReadLatestDerivationL1Height())
			require.Len(t, db.batches, 2)
		}
	})

	t.Run("lost tail rewinds the cursor to the batch holding the first missing block", func(t *testing.T) {
		db := newDB()
		require.True(t, newBlockLossTestDerivation(db).recoverL2BlockLoss(184_198))

		require.Equal(t, batchL1Block-1, *db.ReadLatestDerivationL1Height())
		require.Equal(t, []*nodedb.DerivationBatch{testBatch(4_078_800, 99, 183_578, 183_890)}, db.batches,
			"the rewound batch's record is dropped until it is derived again")
		require.Contains(t, db.derivationBlocks, batchL1Block-1)
		require.NotContains(t, db.derivationBlocks, batchL1Block)

		// The rewound state is consistent: nothing further to recover.
		require.False(t, newBlockLossTestDerivation(db).recoverL2BlockLoss(184_198))
	})

	t.Run("loss spanning several batches rewinds to the earliest affected one", func(t *testing.T) {
		db := newDB()
		require.True(t, newBlockLossTestDerivation(db).recoverL2BlockLoss(183_800))

		require.Equal(t, uint64(4_078_799), *db.ReadLatestDerivationL1Height())
		require.Empty(t, db.batches)
	})

	t.Run("loss beyond the retained records leaves the poll and the cursor alone", func(t *testing.T) {
		db := newDB()
		require.False(t, newBlockLossTestDerivation(db).recoverL2BlockLoss(183_000))

		require.Equal(t, cursor, *db.ReadLatestDerivationL1Height())
		require.Len(t, db.batches, 2)
	})

	t.Run("manual cursor rewind after a loss beyond the records is not blocked", func(t *testing.T) {
		db := newDB()
		db.WriteLatestDerivationL1Height(4_000_000)
		require.False(t, newBlockLossTestDerivation(db).recoverL2BlockLoss(183_000))

		require.Equal(t, uint64(4_000_000), *db.ReadLatestDerivationL1Height())
	})

	t.Run("batch below startHeight is not rewound", func(t *testing.T) {
		db := newDB()
		d := newBlockLossTestDerivation(db)
		d.startHeight = batchL1Block + 1
		for i := 0; i < 2; i++ {
			require.False(t, d.recoverL2BlockLoss(184_198))
			require.Equal(t, cursor, *db.ReadLatestDerivationL1Height())
			require.Len(t, db.batches, 2)
		}
	})

	t.Run("cursor already before the batch is left alone", func(t *testing.T) {
		db := newDB()
		db.WriteLatestDerivationL1Height(4_000_000)
		require.False(t, newBlockLossTestDerivation(db).recoverL2BlockLoss(184_198))

		require.Equal(t, uint64(4_000_000), *db.ReadLatestDerivationL1Height())
	})
}

func TestResetDerivationCursor(t *testing.T) {
	db := newSelectorCursorTestDB()
	records := []*nodedb.DerivationBatch{testBatch(4_078_921, 100, 183_891, 184_203)}
	db.WriteDerivationProgress(4_078_941, records)

	// Zero means the flag is not set: nothing is written.
	resetDerivationCursor(db, tmlog.NewNopLogger(), 0)
	require.Equal(t, uint64(4_078_941), *db.ReadLatestDerivationL1Height())

	// Only the cursor moves; the batch records are left as they are.
	resetTo := uint64(4_000_000)
	resetDerivationCursor(db, tmlog.NewNopLogger(), resetTo)
	require.Equal(t, resetTo, *db.ReadLatestDerivationL1Height())
	require.Equal(t, records, db.batches)

	// With the cursor reset, a loss older than the records does not hold up the poll.
	require.False(t, newBlockLossTestDerivation(db).recoverL2BlockLoss(183_000))
	require.Equal(t, resetTo, *db.ReadLatestDerivationL1Height())
}

func TestCommitProgress(t *testing.T) {
	db := newSelectorCursorTestDB()
	d := newBlockLossTestDerivation(db)

	d.commitProgress(100, nil, nil)
	require.Equal(t, uint64(100), *db.ReadLatestDerivationL1Height())
	require.Empty(t, db.batches)

	d.commitProgress(200, []*nodedb.DerivationBatch{testBatch(150, 1, 1, 100)}, nil)
	d.commitProgress(300, []*nodedb.DerivationBatch{testBatch(250, 2, 101, 300)}, nil)
	require.Equal(t, uint64(300), *db.ReadLatestDerivationL1Height())
	require.Equal(t, []*nodedb.DerivationBatch{testBatch(250, 2, 101, 300)}, db.batches,
		"batch 2 alone covers more than the retention window")

	// A poll without batches moves the cursor and keeps the records.
	d.commitProgress(400, nil, nil)
	require.Equal(t, uint64(400), *db.ReadLatestDerivationL1Height())
	require.Len(t, db.batches, 1)
}

// derivationBlock must run the loss check in layer1 mode only: local mode has
// P2P backfill for missing blocks and keeps scanning L1.
func TestDerivationBlockRecoversL2BlockLossInLayer1Only(t *testing.T) {
	// The fixture's L2 head is selectorCursorTestL1Height (42); the retained
	// batch says blocks up to 100 were already derived.
	const batchL1Block = uint64(30)
	cursor := selectorCursorTestL1Height - 1

	for _, test := range []struct {
		verifyMode string
		wantCursor uint64
	}{
		{verifyMode: VerifyModeLayer1, wantCursor: batchL1Block - 1},
		{verifyMode: VerifyModeLocal, wantCursor: selectorCursorTestL1Height},
	} {
		t.Run(test.verifyMode, func(t *testing.T) {
			d, db := newSelectorCursorTestDerivation(t, test.verifyMode, []byte{0xde, 0xad, 0xbe, 0xef})
			d.startHeight = 1
			d.batchRetentionBlocks = DefaultBatchRetentionBlocks
			db.WriteDerivationProgress(cursor, []*nodedb.DerivationBatch{testBatch(batchL1Block, 7, 1, 100)})

			d.derivationBlock(context.Background())

			require.Equal(t, test.wantCursor, *db.ReadLatestDerivationL1Height())
		})
	}
}
