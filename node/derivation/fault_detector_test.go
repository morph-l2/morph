package derivation

import (
	"sort"
	"testing"

	"github.com/morph-l2/go-ethereum/common"
	"github.com/stretchr/testify/require"

	nodedb "morph-l2/node/db"
)

func testFaultyBatch(batchIndex, l1BlockNumber uint64) *nodedb.FaultyBatch {
	return &nodedb.FaultyBatch{
		BatchIndex:    batchIndex,
		BatchHash:     common.BigToHash(common.Big1),
		L1BlockNumber: l1BlockNumber,
	}
}

func testLocalRoots(batchIndex uint64) *nodedb.LocalBatchRoots {
	return &nodedb.LocalBatchRoots{
		BatchIndex:      batchIndex,
		LastBlockNumber: batchIndex * 10,
		StateRoot:       common.HexToHash("0x01"),
		WithdrawalRoot:  common.HexToHash("0x02"),
	}
}

func faultyIndexes(f *FaultDetector) []uint64 {
	indexes := make([]uint64, 0, len(f.faultyBatches))
	for _, b := range f.faultyBatches {
		indexes = append(indexes, b.BatchIndex)
	}
	return indexes
}

func firstFaultyIndex(f *FaultDetector) uint64 {
	if first := f.first(); first != nil {
		return first.BatchIndex
	}
	return 0
}

// The sequence from the design's alerting example: Rollup is finalized up to
// 98 and batches 99..103 are monitored.
func TestFaultDetectorEventSequence(t *testing.T) {
	f := newFaultDetector(nil, nil)

	// 99, 100 fine; 101 has a wrong withdrawal root; 102 fine; 103 has a
	// wrong state root.
	f.commit(99, nil)
	f.commit(100, nil)
	f.commit(101, testFaultyBatch(101, 1))
	f.commit(102, nil)
	f.commit(103, testFaultyBatch(103, 1))
	require.Equal(t, []uint64{101, 103}, faultyIndexes(f))
	require.Equal(t, uint64(101), firstFaultyIndex(f))

	// Revert 103: the alert for 101 stays.
	f.revert(103)
	require.Equal(t, []uint64{101}, faultyIndexes(f))
	require.Equal(t, uint64(101), firstFaultyIndex(f))

	// Revert from 99. Rollup emits one event per reverted batch in ascending
	// order; the first one already truncates, the rest change nothing. The
	// revert start itself (99) was not faulty.
	for index := uint64(99); index <= 102; index++ {
		f.revert(index)
	}
	require.Empty(t, faultyIndexes(f))
	require.Equal(t, uint64(0), firstFaultyIndex(f))

	// 99 recommitted with a different state root: a batch that was fine
	// becomes faulty.
	f.commit(99, testFaultyBatch(99, 2))
	require.Equal(t, []uint64{99}, faultyIndexes(f))
	require.Equal(t, uint64(99), firstFaultyIndex(f))

	// 100 recommitted fine, 101 recommitted still faulty.
	f.commit(100, nil)
	f.commit(101, testFaultyBatch(101, 2))
	require.Equal(t, []uint64{99, 101}, faultyIndexes(f))
	require.Equal(t, uint64(99), firstFaultyIndex(f))
}

func TestFaultDetectorCommitKeepsOneRecordPerIndex(t *testing.T) {
	f := newFaultDetector(nil, []*nodedb.FaultyBatch{testFaultyBatch(5, 1), testFaultyBatch(7, 1)})

	// A commit of 5 means everything from 5 on was reverted, even if the
	// RevertBatch events were not seen.
	recommit := testFaultyBatch(5, 2)
	f.commit(5, recommit)
	require.Equal(t, []*nodedb.FaultyBatch{recommit}, f.faultyBatches)

	f.commit(5, nil)
	require.Empty(t, f.faultyBatches)
}

func TestFaultDetectorFinalize(t *testing.T) {
	f := newFaultDetector(
		[]*nodedb.LocalBatchRoots{testLocalRoots(3), testLocalRoots(4), testLocalRoots(5), testLocalRoots(6)},
		[]*nodedb.FaultyBatch{testFaultyBatch(4, 1), testFaultyBatch(6, 1)},
	)

	// Nothing at or below 3 is faulty; only the local roots go.
	require.Empty(t, f.finalize(3))
	require.Equal(t, []uint64{4, 6}, faultyIndexes(f))
	require.Nil(t, f.cachedRoots(3))
	require.NotNil(t, f.cachedRoots(4))

	// 4 is finalized while faulty: it is returned and dropped, with the
	// local roots up to 5.
	finalized := f.finalize(5)
	require.Len(t, finalized, 1)
	require.Equal(t, uint64(4), finalized[0].BatchIndex)
	require.Equal(t, []uint64{6}, faultyIndexes(f))
	require.Nil(t, f.cachedRoots(5))
	require.NotNil(t, f.cachedRoots(6))

	update := f.pendingUpdate()
	sort.Slice(update.PrunedLocalRoots, func(i, j int) bool { return update.PrunedLocalRoots[i] < update.PrunedLocalRoots[j] })
	require.Equal(t, []uint64{3, 4, 5}, update.PrunedLocalRoots)
	require.Empty(t, update.LocalRoots)
	require.Len(t, update.FaultyBatches, 1)
}

func TestFaultDetectorRevertKeepsLocalRoots(t *testing.T) {
	f := newFaultDetector([]*nodedb.LocalBatchRoots{testLocalRoots(9)}, []*nodedb.FaultyBatch{testFaultyBatch(9, 1)})
	f.revert(9)
	require.Empty(t, f.faultyBatches)
	require.NotNil(t, f.cachedRoots(9), "a blobless recommit is judged against the saved roots")
}

func TestFaultDetectorDropAfterL1(t *testing.T) {
	f := newFaultDetector(
		[]*nodedb.LocalBatchRoots{testLocalRoots(1), testLocalRoots(2), testLocalRoots(3)},
		[]*nodedb.FaultyBatch{testFaultyBatch(1, 100), testFaultyBatch(2, 150), testFaultyBatch(3, 151)},
	)

	// Cursor moved back to 150: the commit at 151 will be replayed.
	f.dropAfterL1(150)
	require.Equal(t, []uint64{1, 2}, faultyIndexes(f))
	require.NotNil(t, f.cachedRoots(3), "local roots are kept and overwritten on replay")

	f.dropAfterL1(99)
	require.Empty(t, f.faultyBatches)
}

func TestFaultDetectorCloneIsIndependent(t *testing.T) {
	live := newFaultDetector([]*nodedb.LocalBatchRoots{testLocalRoots(1)}, []*nodedb.FaultyBatch{testFaultyBatch(1, 100)})

	work := live.clone()
	work.revert(1)
	work.commit(2, testFaultyBatch(2, 101))
	work.cacheRoots(testLocalRoots(2))
	work.finalize(1)

	// An aborted poll throws its copy away; the live detector is untouched.
	require.Equal(t, []uint64{1}, faultyIndexes(live))
	require.NotNil(t, live.cachedRoots(1))
	require.Nil(t, live.cachedRoots(2))
	update := live.pendingUpdate()
	require.Empty(t, update.LocalRoots)
	require.Empty(t, update.PrunedLocalRoots)
}

func TestFaultDetectorPendingUpdate(t *testing.T) {
	f := newFaultDetector([]*nodedb.LocalBatchRoots{testLocalRoots(1)}, nil)

	roots2 := testLocalRoots(2)
	f.cacheRoots(roots2)
	f.commit(2, testFaultyBatch(2, 100))
	update := f.pendingUpdate()
	require.Equal(t, []*nodedb.LocalBatchRoots{roots2}, update.LocalRoots)
	require.Empty(t, update.PrunedLocalRoots)
	require.Equal(t, []uint64{2}, []uint64{update.FaultyBatches[0].BatchIndex})

	// Changes are handed out once; the faulty list is always the full list.
	update = f.pendingUpdate()
	require.Empty(t, update.LocalRoots)
	require.Len(t, update.FaultyBatches, 1)

	// Roots cached and finalized within one poll end up deleted.
	f.cacheRoots(testLocalRoots(3))
	f.finalize(3)
	update = f.pendingUpdate()
	require.Empty(t, update.LocalRoots)
	sort.Slice(update.PrunedLocalRoots, func(i, j int) bool { return update.PrunedLocalRoots[i] < update.PrunedLocalRoots[j] })
	require.Equal(t, []uint64{1, 2, 3}, update.PrunedLocalRoots)
	require.Empty(t, update.FaultyBatches)
}
