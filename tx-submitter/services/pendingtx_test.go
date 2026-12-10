package services

import (
	"errors"
	"math/big"
	"testing"

	"github.com/morph-l2/go-ethereum/common"
	ethtypes "github.com/morph-l2/go-ethereum/core/types"
	"github.com/stretchr/testify/require"

	"morph-l2/bindings/bindings"
	"morph-l2/tx-submitter/mock"
)

// failingJournal wraps MockJournal and can be told to fail AppendTx.
type failingJournal struct {
	*mock.MockJournal
	appendErr error
}

func (j *failingJournal) AppendTx(tx *ethtypes.Transaction) error {
	if j.appendErr != nil {
		return j.appendErr
	}
	return j.MockJournal.AppendTx(tx)
}

func newTestTx(nonce uint64) *ethtypes.Transaction {
	return ethtypes.NewTx(&ethtypes.DynamicFeeTx{
		ChainID:   big.NewInt(1),
		Nonce:     nonce,
		GasTipCap: big.NewInt(1e9),
		GasFeeCap: big.NewInt(3e9),
		Gas:       21000,
		To:        &common.Address{},
	})
}

func TestPendingTxsTrackUndoRestoresSameHashRecord(t *testing.T) {
	j := &failingJournal{MockJournal: mock.NewMockJournal()}
	pt := NewPendingTxs(j)
	tx := newTestTx(1)

	require.NoError(t, pt.Add(tx))
	orig := pt.GetTxRecord(tx.Hash())
	orig.QueryTimes = 5

	undo, err := pt.Track(tx)
	require.NoError(t, err)
	require.NotSame(t, orig, pt.GetTxRecord(tx.Hash()), "track overwrites the same-hash record")

	require.NoError(t, undo())
	require.Same(t, orig, pt.GetTxRecord(tx.Hash()))
	require.Equal(t, uint64(5), orig.QueryTimes)

	journalTxs, err := j.ParseAllTxs()
	require.NoError(t, err)
	require.Len(t, journalTxs, 1, "undo rewrites the journal without the duplicate entry")
}

// A same-hash re-track must not append the tx to the journal again: it would
// grow the file and move the old nonce to the end of the journal.
func TestPendingTxsTrackSameHashSkipsJournalAppend(t *testing.T) {
	j := &failingJournal{MockJournal: mock.NewMockJournal()}
	pt := NewPendingTxs(j)
	tx1, tx2 := newTestTx(1), newTestTx(2)
	require.NoError(t, pt.Add(tx1))
	require.NoError(t, pt.Add(tx2))

	// Even a failing journal does not matter: nothing is written.
	j.appendErr = errors.New("disk full")
	undo, err := pt.Track(tx1)
	require.NoError(t, err)
	require.NoError(t, undo())

	journalTxs, err := j.ParseAllTxs()
	require.NoError(t, err)
	require.Len(t, journalTxs, 2)
	require.Equal(t, tx2.Hash(), journalTxs[1].Hash())
}

// Recover must take the max nonce, not the nonce of the last journal entry.
func TestPendingTxsRecoverUsesMaxNonce(t *testing.T) {
	abi, err := bindings.RollupMetaData.GetAbi()
	require.NoError(t, err)
	pt := NewPendingTxs(mock.NewMockJournal())
	require.NoError(t, pt.Recover([]*ethtypes.Transaction{newTestTx(10), newTestTx(12), newTestTx(11)}, abi))
	require.Equal(t, uint64(12), pt.GetNonce())
}

func TestPendingTxsTrackUndoRemovesNewHash(t *testing.T) {
	j := &failingJournal{MockJournal: mock.NewMockJournal()}
	pt := NewPendingTxs(j)
	tx := newTestTx(1)

	undo, err := pt.Track(tx)
	require.NoError(t, err)
	require.Equal(t, 1, pt.Len())

	require.NoError(t, undo())
	require.Zero(t, pt.Len())
	journalTxs, err := j.ParseAllTxs()
	require.NoError(t, err)
	require.Empty(t, journalTxs)
}

func TestPendingTxsTrackJournalFailureKeepsSameHashRecord(t *testing.T) {
	j := &failingJournal{MockJournal: mock.NewMockJournal()}
	pt := NewPendingTxs(j)
	tx := newTestTx(1)

	require.NoError(t, pt.Add(tx))
	orig := pt.GetTxRecord(tx.Hash())

	j.appendErr = errors.New("disk full")
	// A same-hash re-track does not write the journal, so it cannot fail on it.
	undo, err := pt.Track(tx)
	require.NoError(t, err)
	require.NoError(t, undo())
	require.Same(t, orig, pt.GetTxRecord(tx.Hash()), "journal failure must not drop the tracked tx")

	other := newTestTx(2)
	require.Error(t, pt.Add(other))
	require.Nil(t, pt.GetTxRecord(other.Hash()), "journal failure on a new hash leaves nothing tracked")
	require.Equal(t, 1, pt.Len())
}

func TestPendingTxsTrackUndoSkipsWhenEntryChanged(t *testing.T) {
	j := &failingJournal{MockJournal: mock.NewMockJournal()}
	pt := NewPendingTxs(j)
	tx := newTestTx(1)

	undo, err := pt.Track(tx)
	require.NoError(t, err)

	// Someone else re-tracks the same hash before undo runs.
	require.NoError(t, pt.Add(tx))
	latest := pt.GetTxRecord(tx.Hash())

	require.NoError(t, undo())
	require.Same(t, latest, pt.GetTxRecord(tx.Hash()), "stale undo must not clobber a newer record")

	// And after a removal, undo must not resurrect anything.
	undo2, err := pt.Track(newTestTx(2))
	require.NoError(t, err)
	require.NoError(t, pt.Remove(newTestTx(2).Hash()))
	require.NoError(t, undo2())
	require.Nil(t, pt.GetTxRecord(newTestTx(2).Hash()))
}
