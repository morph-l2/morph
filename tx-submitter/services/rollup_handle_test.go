package services

import (
	"context"
	"errors"
	"math/big"
	"testing"
	"time"

	"github.com/morph-l2/go-ethereum/common"
	"github.com/morph-l2/go-ethereum/core"
	ethtypes "github.com/morph-l2/go-ethereum/core/types"
	"github.com/morph-l2/go-ethereum/crypto"
	"github.com/morph-l2/go-ethereum/eth"
	"github.com/stretchr/testify/require"

	"morph-l2/bindings/bindings"
	"morph-l2/common/batch"
	"morph-l2/tx-submitter/db"
	"morph-l2/tx-submitter/iface"
	"morph-l2/tx-submitter/metrics"
	"morph-l2/tx-submitter/mock"
	"morph-l2/tx-submitter/types"
	"morph-l2/tx-submitter/utils"
)

// setupTestRollup creates a test Rollup instance with mocked dependencies
func setupTestRollup(t *testing.T) (*Rollup, *mock.L1ClientWrapper, *mock.L2ClientWrapper, *mock.MockRollup) {
	// Create mock clients
	l1Mock := mock.NewL1ClientWrapper()
	l2Mock := mock.NewL2ClientWrapper()

	// Set mock values for gas estimation
	l1Mock.BaseFee = big.NewInt(1e9) // 1 gwei
	l1Mock.TipCap = big.NewInt(1e9)  // 1 gwei

	// Create a private key for testing
	privateKey, err := crypto.GenerateKey()
	require.NoError(t, err)

	// Create mock metrics
	metrics := metrics.NewMetrics()
	t.Cleanup(func() {
		metrics.UnregisterMetrics()
	})

	submitter := mock.NewMockSubmitter()
	submitter.SetActive(crypto.PubkeyToAddress(privateKey.PublicKey), true)

	// Create rollup config
	defaultCfg := utils.Config{
		MaxTip:             10e9,
		MaxBaseFee:         100e9,
		MinTip:             1e9,
		TipFeeBump:         100,
		TxTimeout:          10 * time.Second,
		MaxBlobCount:       6, // required by batch.NewBatchCache (must be > 0)
		BatchBlockInterval: 100,
	}

	// Create mock journal
	mockJournal := mock.NewMockJournal()

	// Create mock rollup
	mockRollup := mock.NewMockRollup()

	// Get Rollup ABI
	rollupAbi, err := bindings.RollupMetaData.GetAbi()
	require.NoError(t, err)
	require.NotNil(t, rollupAbi)

	rollupAcc := NewLocalAccount("rollup", privateKey, ethtypes.LatestSignerForChainID(big.NewInt(1)), nil)

	// Create rollup instance
	rollup := NewRollup(
		context.Background(),
		metrics,
		nil,
		l1Mock,
		[]iface.L2Client{l2Mock},
		mockRollup,
		submitter,
		big.NewInt(1),
		rollupAcc,
		nil, // single-account compatibility mode
		common.Address{},
		rollupAbi,
		defaultCfg,
		nil,
		nil,
		nil,
	)

	// Initialize pending transactions
	rollup.rollupAcc.pendingTxs = NewPendingTxs(mockJournal)

	// Initialize reorg detector
	// Use the mock implementation for controlled testing
	mockReorgDetector := mock.NewMockReorgDetector()
	rollup.reorgDetector = mockReorgDetector

	return rollup, l1Mock, l2Mock, mockRollup
}

func setupFinalizeRetry(t *testing.T, priorPending bool) (*Rollup, *mock.L1ClientWrapper, *mock.MockRollup) {
	t.Helper()
	r := setupSplitRollup(t)
	rc := r.Rollup.(*mock.MockRollup)
	rc.SetLastCommittedBatchIndex(big.NewInt(12))
	rc.SetBatchExists(true)
	r.batchCacheLegacy.Set(11, &eth.RPCRollupBatch{ParentBatchHeader: headerWithBatchIndex(10)})
	r.batchCacheLegacy.Set(12, &eth.RPCRollupBatch{ParentBatchHeader: headerWithBatchIndex(11)})
	if priorPending {
		rc.SetLastFinalizedBatchIndex(big.NewInt(9))
		require.NoError(t, r.finalize())
	}
	rc.SetLastFinalizedBatchIndex(big.NewInt(10))
	require.NoError(t, r.finalize())
	require.True(t, r.finalizeAcc.pendingTxs.ExistedFinalizeIndex(11))
	return r, r.L1Client.(*mock.L1ClientWrapper), rc
}

type finalizeNonceClient struct {
	iface.Client
	nonce uint64
}

func (c *finalizeNonceClient) PendingNonceAt(context.Context, common.Address) (uint64, error) {
	return c.nonce, nil
}

func TestFinalizeRetryIgnoresNonceInErrorText(t *testing.T) {
	r, l1, rc := setupFinalizeRetry(t, true)
	rc.SetLastFinalizedBatchIndex(big.NewInt(11))
	r.batchCacheLegacy.Set(13, &eth.RPCRollupBatch{ParentBatchHeader: headerWithBatchIndex(12)})
	pool := r.finalizeAcc.pendingTxs
	previousNonce := pool.GetNonce()

	// A provider may include an error code before the actual nonce values.
	l1.SendTxErr = errors.New("-32000: nonce too low: next nonce 14, tx nonce 2")
	require.ErrorContains(t, r.finalize(), l1.SendTxErr.Error())
	require.Equal(t, previousNonce, pool.GetNonce())
	require.False(t, pool.ExistedFinalizeIndex(12))

	l1.SendTxErr = nil
	r.L1Client = &finalizeNonceClient{Client: l1, nonce: 15}
	require.NoError(t, r.finalize())
	require.True(t, pool.ExistedFinalizeIndex(12))
	require.Equal(t, uint64(15), pool.GetNonce())
}

func TestFinalizeRetryAfterRollback(t *testing.T) {
	for _, tc := range []struct {
		name         string
		missing      bool
		priorPending bool
	}{
		{"pending with earlier nonce", false, true},
		{"missing with earlier nonce", true, true},
		{"pending with later nonce", false, false},
		{"missing with later nonce", true, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r, l1, rc := setupFinalizeRetry(t, tc.priorPending)
			acc := r.finalizeAcc
			pending := acc.pendingTxs.GetAll()
			child := pending[len(pending)-1]
			rc.SetLastFinalizedBatchIndex(big.NewInt(9))
			l1.ClearReceipts()
			l1.MockReorg = tc.missing
			require.NoError(t, r.handleReorg(2))
			require.NoError(t, r.processSingleTx(acc, child))
			require.Same(t, child, acc.pendingTxs.GetTxRecord(child.Tx.Hash()))

			// Finalize(10) may already be queued behind finalize(11) before timeout.
			require.NoError(t, r.finalize())
			require.True(t, acc.pendingTxs.ExistedFinalizeIndex(10))
			child.SendTime = 1
			child.QueryTimes = 4
			require.NoError(t, r.processSingleTx(acc, child))
			require.Zero(t, r.rollupAcc.pendingTxs.Len())
			require.Equal(t, 2, acc.pendingTxs.Len())
			if tc.priorPending {
				require.Same(t, child, acc.pendingTxs.GetTxRecord(child.Tx.Hash()))
				return
			}
			require.False(t, acc.pendingTxs.ExistedFinalizeIndex(11))
			cancel := acc.pendingTxs.GetAll()[0].Tx
			require.Equal(t, child.Tx.Nonce(), cancel.Nonce())
			require.Empty(t, cancel.Data())
			rc.SetLastFinalizedBatchIndex(big.NewInt(10))
			require.NoError(t, r.finalize())
			require.True(t, acc.pendingTxs.ExistedFinalizeIndex(11))
		})
	}
}

type finalizeRetrySigner struct {
	ethtypes.Signer
	signed []*ethtypes.Transaction
}

func (s *finalizeRetrySigner) Hash(tx *ethtypes.Transaction) common.Hash {
	s.signed = append(s.signed, tx)
	return s.Signer.Hash(tx)
}

func TestObsoleteFinalizeCancelsOnce(t *testing.T) {
	for _, state := range []string{"pending", "missing"} {
		t.Run(state, func(t *testing.T) {
			r, l1, rc := setupFinalizeRetry(t, false)
			acc := r.finalizeAcc
			record := acc.pendingTxs.GetAll()[0]
			signer := &finalizeRetrySigner{Signer: acc.signer}
			acc.signer = signer
			rc.SetLastFinalizedBatchIndex(big.NewInt(11))
			l1.ClearReceipts()
			l1.MockReorg = state == "missing"
			l1.SendTxErr = errors.New("replacement transaction underpriced")
			if l1.MockReorg {
				for i := 0; i < 4; i++ {
					require.NoError(t, r.processSingleTx(acc, record))
				}
				require.Empty(t, signer.signed)
			}
			require.ErrorContains(t, r.processSingleTx(acc, record), "underpriced")
			require.Len(t, signer.signed, 1)
			require.Empty(t, signer.signed[0].Data())
			require.Zero(t, record.QueryTimes)
			require.Same(t, record, acc.pendingTxs.GetTxRecord(record.Tx.Hash()))
			l1.SendTxErr = core.ErrNonceTooLow
			record.QueryTimes = 4
			require.NoError(t, r.processSingleTx(acc, record))
			require.Zero(t, acc.pendingTxs.Len())
		})
	}
}

func TestFinalizeCleanupAfterConfirmations(t *testing.T) {
	for _, tc := range []struct {
		name               string
		seal, failed, late bool
	}{
		{"sealed reorg", true, false, false},
		{"sealed failed", true, true, false},
		{"sealed late receipt", true, false, true},
		{"legacy reorg", false, false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r, l1, _ := setupFinalizeRetry(t, false)
			acc := r.finalizeAcc
			record := acc.pendingTxs.GetAll()[0]
			ldb, err := db.New(t.TempDir())
			require.NoError(t, err)
			t.Cleanup(func() { require.NoError(t, ldb.Close()) })
			r.ldb = ldb
			r.cfg.SealBatch = tc.seal
			storage := batch.NewBatchStorage(ldb)
			if tc.seal {
				r.batchCache = batch.NewBatchCache(nil, nil, 6, 0, 100, 0, l1,
					&iface.L2Clients{Clients: r.L2Clients}, r.Rollup, nil, ldb)
				for i := uint64(9); i <= 11; i++ {
					header := batch.BatchHeaderBytes(headerWithBatchIndex(i))
					require.NoError(t, storage.StoreSealedBatchAndHeader(i, &eth.RPCRollupBatch{}, &header))
				}
			} else {
				r.batchCacheLegacy = types.NewBatchCacheLegacy(nil)
				r.batchCacheLegacy.Set(10, &eth.RPCRollupBatch{})
				r.batchCacheLegacy.Set(11, &eth.RPCRollupBatch{})
			}
			checkCache := func(cleaned bool) {
				t.Helper()
				if tc.seal {
					for i := uint64(9); i <= 11; i++ {
						_, err := storage.LoadSealedBatchHeader(i)
						if cleaned && i < 11 {
							require.ErrorIs(t, err, batch.ErrKeyNotFound)
						} else {
							require.NoError(t, err)
						}
					}
				} else {
					_, ok := r.batchCacheLegacy.Get(10)
					require.Equal(t, !cleaned, ok)
					_, ok = r.batchCacheLegacy.Get(11)
					require.True(t, ok)
				}
			}
			receipt := &ethtypes.Receipt{TxHash: record.Tx.Hash(), BlockNumber: big.NewInt(100), Status: ethtypes.ReceiptStatusSuccessful}
			if tc.failed {
				receipt.Status = ethtypes.ReceiptStatusFailed
			}
			if !tc.late {
				l1.AddReceipt(receipt)
				l1.Block = ethtypes.NewBlockWithHeader(&ethtypes.Header{Number: big.NewInt(105)})
				require.NoError(t, r.processSingleTx(acc, record))
				checkCache(false)
				l1.SimulateReorg()
				require.NoError(t, r.handleReorg(6))
				require.NoError(t, r.processSingleTx(acc, record))
				checkCache(false)
			}
			l1.AddReceipt(receipt)
			l1.Block = ethtypes.NewBlockWithHeader(&ethtypes.Header{Number: big.NewInt(106)})
			require.NoError(t, r.processSingleTx(acc, record))
			checkCache(!tc.failed)
			require.Zero(t, acc.pendingTxs.Len())
		})
	}
}

func TestPreCheckUsesSubmitterActivity(t *testing.T) {
	r, _, _, _ := setupTestRollup(t)
	submitter := r.Submitter.(*mock.MockSubmitter)

	require.NoError(t, r.PreCheck())
	submitter.SetActive(r.rollupAcc.WalletAddr(), false)
	require.ErrorContains(t, r.PreCheck(), "not an active submitter")

	submitter.SetError(errors.New("rpc unavailable"))
	require.ErrorContains(t, r.PreCheck(), "check Submitter activity")
}

func TestSealBatchRollupCannotSubmitWhileCacheRebuildFails(t *testing.T) {
	r, _, _, rollupContract := setupTestRollup(t)
	r.cfg.SealBatch = true
	rollupContract.SetLastFinalizedBatchIndex(big.NewInt(10))
	rollupContract.SetLastCommittedBatchIndex(big.NewInt(12))
	rollupContract.SetLegacyCutoverBatchIndex(big.NewInt(12))

	initErr := r.batchCache.Init()
	require.Error(t, initErr)
	require.NotErrorIs(t, initErr, batch.ErrLegacyTransitionCacheRequired)
	cachedBatch, getErr := r.batchCache.Get(13)
	require.ErrorIs(t, getErr, batch.ErrBatchCacheNotInitialized)
	require.Nil(t, cachedBatch)
	cachedHeader, ok := r.batchCache.GetSealedBatchHeader(13)
	require.False(t, ok)
	require.Nil(t, cachedHeader)

	// Even a direct call (defense in depth beyond Start's loop gate) cannot
	// create or enqueue a commit while cache validation remains unsuccessful.
	require.NoError(t, r.rollup())
	require.Zero(t, r.rollupAcc.pendingTxs.Len())
	require.Zero(t, r.rollupAcc.pendingTxs.GetPindex())
}

// TestHandleDiscardedTx tests the handling of discarded transactions
func TestHandleDiscardedTx(t *testing.T) {
	r, l1Mock, _, _ := setupTestRollup(t)

	// Create a test transaction
	tx := ethtypes.NewTx(&ethtypes.DynamicFeeTx{
		ChainID:   big.NewInt(1),
		Nonce:     1,
		GasTipCap: big.NewInt(1e9),
		GasFeeCap: big.NewInt(2e9),
		Gas:       21000,
		To:        &common.Address{},
	})

	txRecord := &types.TxRecord{
		Tx:         tx,
		SendTime:   uint64(time.Now().Unix()),
		QueryTimes: 5, // Set high enough to trigger discard handling
	}

	// Test case 1: Transaction was confirmed in a reorg
	l1Mock.SendTxErr = core.ErrNonceTooLow
	err := r.handleDiscardedTx(r.rollupAcc, txRecord, tx, "commitBatch")
	require.NoError(t, err)
	require.Equal(t, 0, len(r.rollupAcc.pendingTxs.GetAll()), "Transaction should be removed from pending pool")

	// Test case 2: Successful resubmission
	l1Mock.SendTxErr = nil
	tx = ethtypes.NewTx(&ethtypes.DynamicFeeTx{
		ChainID:   big.NewInt(1),
		Nonce:     2,
		GasTipCap: big.NewInt(1e9),
		GasFeeCap: big.NewInt(2e9),
		Gas:       21000,
		To:        &common.Address{},
	})
	txRecord.Tx = tx

	err = r.handleDiscardedTx(r.rollupAcc, txRecord, tx, "commitBatch")
	require.NoError(t, err)
	require.Equal(t, 1, len(r.rollupAcc.pendingTxs.GetAll()), "New transaction should be added to pending pool")
}

// TestHandleDiscardedTxSameHashKeepsRecord covers a resend whose re-signed tx is
// byte-identical to the original (same nonce and unchanged market fees), so the
// new tx has the same hash. The record must stay tracked instead of being
// removed together with the "old" tx.
func TestHandleDiscardedTxSameHashKeepsRecord(t *testing.T) {
	r, l1Mock, _, _ := setupTestRollup(t)
	acc := r.rollupAcc

	// Same fee as a resend computes from the mock market:
	// tip = TipCap * TipFeeBump / 100, feeCap = tip + 2 * BaseFee.
	tip := new(big.Int).Set(l1Mock.TipCap)
	feeCap := new(big.Int).Add(tip, new(big.Int).Mul(l1Mock.Header.BaseFee, big.NewInt(2)))
	unsigned := ethtypes.NewTx(&ethtypes.DynamicFeeTx{
		ChainID:   big.NewInt(1),
		Nonce:     7,
		GasTipCap: tip,
		GasFeeCap: feeCap,
		Gas:       21000,
		To:        &common.Address{},
	})
	tx, err := acc.Sign(unsigned)
	require.NoError(t, err)
	require.NoError(t, acc.pendingTxs.Add(tx))

	txRecord := acc.pendingTxs.GetTxRecord(tx.Hash())
	require.NotNil(t, txRecord)
	txRecord.QueryTimes = 5
	txRecord.SendTime = 1

	l1Mock.SendTxErr = nil
	require.NoError(t, r.handleDiscardedTx(acc, txRecord, tx, "commitBatch"))

	require.Equal(t, 1, acc.pendingTxs.Len(), "resent tx with identical hash must stay tracked")
	record := acc.pendingTxs.GetTxRecord(tx.Hash())
	require.NotNil(t, record)
	require.Equal(t, uint64(0), record.QueryTimes, "resent tx should restart missing-query counting")
	require.Greater(t, record.SendTime, uint64(1), "resent tx should have a fresh send time")
}

// TestHandleDiscardedTxSameHashSendFailureKeepsOriginal covers a same-hash
// resend whose broadcast fails (and the transfer fallback fails too): the
// rollback of the failed resend must restore the original record instead of
// deleting the hash, otherwise the in-flight nonce is no longer tracked.
func TestHandleDiscardedTxSameHashSendFailureKeepsOriginal(t *testing.T) {
	r, l1Mock, _, _ := setupTestRollup(t)
	acc := r.rollupAcc
	journal := acc.pendingTxs.journal

	tip := new(big.Int).Set(l1Mock.TipCap)
	feeCap := new(big.Int).Add(tip, new(big.Int).Mul(l1Mock.Header.BaseFee, big.NewInt(2)))
	tx, err := acc.Sign(ethtypes.NewTx(&ethtypes.DynamicFeeTx{
		ChainID:   big.NewInt(1),
		Nonce:     7,
		GasTipCap: tip,
		GasFeeCap: feeCap,
		Gas:       21000,
		To:        &common.Address{},
	}))
	require.NoError(t, err)
	require.NoError(t, acc.pendingTxs.Add(tx))

	txRecord := acc.pendingTxs.GetTxRecord(tx.Hash())
	require.NotNil(t, txRecord)
	txRecord.QueryTimes = 5
	txRecord.SendTime = 1

	l1Mock.SendTxErr = errors.New("connection refused")
	require.Error(t, r.handleDiscardedTx(acc, txRecord, tx, "commitBatch"))

	require.Equal(t, 1, acc.pendingTxs.Len(), "original tx must stay tracked")
	record := acc.pendingTxs.GetTxRecord(tx.Hash())
	require.Same(t, txRecord, record, "original record must be restored, not replaced")
	require.Equal(t, uint64(0), record.QueryTimes, "transient failure restarts the missing-query count")
	require.Equal(t, uint64(1), record.SendTime)
	require.Equal(t, uint64(7), record.Tx.Nonce())
	require.Equal(t, tx.Hash(), record.Tx.Hash(), "no transfer replacement on a transport error")

	journalTxs, err := journal.ParseAllTxs()
	require.NoError(t, err)
	require.Len(t, journalTxs, 1, "journal must hold the original tx exactly once")
	require.Equal(t, tx.Hash(), journalTxs[0].Hash())

	// Once L1 recovers, the next pass resends and the record is refreshed.
	l1Mock.SendTxErr = nil
	require.NoError(t, r.handleDiscardedTx(acc, record, tx, "commitBatch"))
	require.Equal(t, 1, acc.pendingTxs.Len())
	require.Equal(t, uint64(0), acc.pendingTxs.GetTxRecord(tx.Hash()).QueryTimes)
}

// TestHandleDiscardedTxNonceOccupied covers a "discarded" tx whose resend is
// rejected because the nonce is still held in a node's pool (e.g. a blob tx
// that one RPC cannot see). It must stay tracked without a transfer fallback,
// restart its missing-query count (no retry on every tick), and only be
// replaced with a fee bump once TxTimeout has passed.
func TestHandleDiscardedTxNonceOccupied(t *testing.T) {
	for _, sendErr := range []string{
		"replacement transaction underpriced: new tx blob gas fee cap 2 <= 1 queued + 100% replacement penalty",
		"address already reserved",
	} {
		r, l1Mock, _, _ := setupTestRollup(t)
		acc := r.rollupAcc
		journal := acc.pendingTxs.journal

		tx, err := acc.Sign(newTestTx(7))
		require.NoError(t, err)
		require.NoError(t, acc.pendingTxs.Add(tx))
		txRecord := acc.pendingTxs.GetTxRecord(tx.Hash())
		txRecord.QueryTimes = 5

		l1Mock.SendTxErr = errors.New(sendErr)

		// Not timed out yet: keep waiting, nothing replaced.
		require.NoError(t, r.handleDiscardedTx(acc, txRecord, tx, "transfer"), sendErr)
		require.Equal(t, 1, acc.pendingTxs.Len(), "no transfer replacement may be tracked")
		require.Same(t, txRecord, acc.pendingTxs.GetTxRecord(tx.Hash()))
		require.Zero(t, txRecord.QueryTimes, "missing-query count must restart")
		journalTxs, err := journal.ParseAllTxs()
		require.NoError(t, err)
		require.Len(t, journalTxs, 1)

		// Timed out: a bumped replacement is attempted (and fails here),
		// the original stays tracked.
		txRecord.QueryTimes = 5
		txRecord.SendTime = 1
		require.ErrorContains(t, r.handleDiscardedTx(acc, txRecord, tx, "transfer"), "resubmit tx error")
		require.Equal(t, 1, acc.pendingTxs.Len())
		require.Same(t, txRecord, acc.pendingTxs.GetTxRecord(tx.Hash()))
		require.Zero(t, txRecord.QueryTimes)
	}
}

// TestSendTxFailureNewHashUntracks checks that a failed broadcast of a tx with
// a new hash is removed from the pool and journal without touching other txs.
func TestSendTxFailureNewHashUntracks(t *testing.T) {
	r, l1Mock, _, _ := setupTestRollup(t)
	acc := r.rollupAcc
	journal := acc.pendingTxs.journal

	sign := func(nonce uint64) *ethtypes.Transaction {
		tx, err := acc.Sign(ethtypes.NewTx(&ethtypes.DynamicFeeTx{
			ChainID:   big.NewInt(1),
			Nonce:     nonce,
			GasTipCap: big.NewInt(1e9),
			GasFeeCap: big.NewInt(3e9),
			Gas:       21000,
			To:        &common.Address{},
		}))
		require.NoError(t, err)
		return tx
	}
	existing := sign(1)
	require.NoError(t, acc.pendingTxs.Add(existing))

	l1Mock.SendTxErr = errors.New("connection refused")
	fresh := sign(2)
	require.Error(t, r.SendTx(acc, fresh))

	require.Equal(t, 1, acc.pendingTxs.Len())
	require.Nil(t, acc.pendingTxs.GetTxRecord(fresh.Hash()), "failed new tx must be untracked")
	require.NotNil(t, acc.pendingTxs.GetTxRecord(existing.Hash()))

	journalTxs, err := journal.ParseAllTxs()
	require.NoError(t, err)
	require.Len(t, journalTxs, 1)
	require.Equal(t, existing.Hash(), journalTxs[0].Hash())
}

// TestHandleReorg tests the handling of chain reorganizations
func TestHandleReorg(t *testing.T) {
	r, _, _, _ := setupTestRollup(t)

	// Test reorg handling
	depth := uint64(2)
	err := r.handleReorg(depth)
	require.NoError(t, err)

	// Verify metrics
	require.Equal(t, float64(depth), r.metrics.GetReorgDepth())
	require.Equal(t, float64(1), r.metrics.GetReorgCount())

}

// TestHandleMissingTx tests the handling of missing transactions
func TestHandleMissingTx(t *testing.T) {
	r, l1Mock, _, _ := setupTestRollup(t)

	// Create a test transaction
	tx := ethtypes.NewTx(&ethtypes.DynamicFeeTx{
		ChainID:   big.NewInt(1),
		Nonce:     1,
		GasTipCap: big.NewInt(1e9),
		GasFeeCap: big.NewInt(2e9),
		Gas:       21000,
		To:        &common.Address{},
	})

	// Test case 1: Transaction with low query times
	txRecord := &types.TxRecord{
		Tx:         tx,
		SendTime:   uint64(time.Now().Unix()),
		QueryTimes: 2,
	}

	// add record to localpool
	r.rollupAcc.pendingTxs.txinfos[tx.Hash()] = txRecord

	err := r.handleMissingTx(r.rollupAcc, txRecord, tx, "commitBatch")
	require.NoError(t, err)
	record := r.rollupAcc.pendingTxs.GetTxRecord(tx.Hash())
	require.NotNil(t, record, "Transaction record should exist")
	require.Equal(t, uint64(3), record.QueryTimes)

	// Test case 2: Transaction with high query times
	oldHash := tx.Hash()
	txRecord.QueryTimes = 5
	// Set up mock for successful resubmission
	l1Mock.SendTxErr = nil
	err = r.handleMissingTx(r.rollupAcc, txRecord, tx, "commitBatch")
	require.NoError(t, err)

	// The old transaction should be removed
	record = r.rollupAcc.pendingTxs.GetTxRecord(oldHash)
	require.Nil(t, record, "Old transaction should be removed")

	// Find the new transaction by checking all pending transactions
	found := false
	for _, txRecord := range r.rollupAcc.pendingTxs.GetAll() {
		if txRecord.Tx.Nonce() == tx.Nonce() {
			found = true
			require.Equal(t, uint64(0), txRecord.QueryTimes, "New transaction should have reset query times")
			break
		}
	}
	require.True(t, found, "New transaction should exist in pending pool")
}
