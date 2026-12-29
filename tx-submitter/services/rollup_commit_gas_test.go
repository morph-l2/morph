package services

import (
	"bytes"
	"context"
	"errors"
	"math/big"
	"testing"

	"github.com/morph-l2/go-ethereum"
	"github.com/morph-l2/go-ethereum/common"
	"github.com/morph-l2/go-ethereum/core/types"
	"github.com/morph-l2/go-ethereum/eth"
	"github.com/stretchr/testify/require"

	"morph-l2/common/batch"
	"morph-l2/tx-submitter/flags"
	"morph-l2/tx-submitter/iface"
	"morph-l2/tx-submitter/utils"
)

type commitGasClient struct {
	iface.Client
	estimate      uint64
	calls         []ethereum.CallMsg
	lastCommitted *big.Int
}

func (c *commitGasClient) EstimateGas(_ context.Context, msg ethereum.CallMsg) (uint64, error) {
	c.calls = append(c.calls, msg)
	if len(msg.Data) > 0 && c.lastCommitted != nil && utils.ParseParentBatchIndex(msg.Data) != c.lastCommitted.Uint64() {
		return 0, errors.New("execution reverted: incorrect batch index")
	}
	return c.estimate, nil
}

func cacheBlobBatch(t *testing.T, r *Rollup, index uint64, messages uint16) common.Hash {
	t.Helper()
	sidecar, err := batch.MakeBlobTxSidecar(nil, 1)
	require.NoError(t, err)
	r.batchCacheLegacy.Set(index, &eth.RPCRollupBatch{
		Version:           1,
		ParentBatchHeader: headerWithBatchIndex(index - 1),
		LastBlockNumber:   index * 10,
		NumL1Messages:     messages,
		Sidecar:           *sidecar,
	})
	return sidecar.BlobHashes()[0]
}

func TestResubmitEstimatesFinalCommit(t *testing.T) {
	for _, tc := range []struct {
		name         string
		initialState bool
		finalState   bool
		resend       bool
	}{
		{"replace blob commit", false, false, false},
		{"resend commitState", true, true, true},
		{"rebuild as blob commit", true, false, false},
		{"rebuild as commitState", false, true, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r, l1, _, rollup := setupTestRollup(t)
			r.cfg.GasLimitBuffer = 20
			r.rollupAddr = common.HexToAddress("0x1234")
			hash := cacheBlobBatch(t, r, 1, 0)
			if tc.initialState {
				rollup.SetStoredBlobHash(hash)
			}
			client := &commitGasClient{Client: l1, estimate: 266_824}
			r.L1Client = client
			require.NoError(t, r.rollup())
			old := r.rollupAcc.pendingTxs.GetAll()[0].Tx
			require.EqualValues(t, 320_188, old.Gas())

			// The same batch can now require a fresh ring entry, or switch methods.
			rollup.SetStoredBlobHash(common.Hash{})
			if tc.finalState {
				rollup.SetStoredBlobHash(hash)
			}
			client.estimate = 876_268
			tx, err := r.ReSubmitTx(r.rollupAcc, tc.resend, old)
			require.NoError(t, err)
			require.Equal(t, old.Nonce(), tx.Nonce())
			require.EqualValues(t, 1_051_521, tx.Gas())
			require.Len(t, client.calls, 2)
			call := client.calls[1]
			require.Equal(t, r.rollupAcc.WalletAddr(), call.From)
			require.Equal(t, tx.To(), call.To)
			require.Equal(t, tx.Data(), call.Data)
			require.Equal(t, tx.GasFeeCap(), call.GasFeeCap)
			require.Equal(t, tx.GasTipCap(), call.GasTipCap)
			require.Equal(t, tx.BlobHashes(), call.BlobHashes)
			require.Equal(t, tx.BlobGasFeeCap(), call.BlobGasFeeCap)
			if tc.finalState {
				require.Equal(t, r.abi.Methods["commitState"].ID, tx.Data()[:4])
				require.EqualValues(t, types.DynamicFeeTxType, tx.Type())
				require.Nil(t, call.BlobGasFeeCap)
			} else {
				require.Equal(t, r.abi.Methods["commitBatch"].ID, tx.Data()[:4])
				require.Equal(t, []common.Hash{hash}, call.BlobHashes)
				require.NotNil(t, tx.BlobTxSidecar())
				require.EqualValues(t, 6, tx.BlobGasFeeCap().Uint64(), "replacement doubles the blob fee cap")
			}
		})
	}
}

func TestCommitRetryUsesUpdatedBatchAtSameIndex(t *testing.T) {
	for _, tc := range []struct {
		name     string
		state    bool
		missing  bool
		blobOnly bool
	}{
		{"pending commitBatch", false, false, false},
		{"missing commitBatch", false, true, false},
		{"pending commitState", true, false, false},
		{"missing commitState", true, true, false},
		{"only blob changed", false, false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r, l1, _, rollup := setupTestRollup(t)
			rollup.SetLastCommittedBatchIndex(big.NewInt(6))
			hash := cacheBlobBatch(t, r, 7, 0)
			cached, ok := r.batchCacheLegacy.Get(7)
			require.True(t, ok)
			cached.ParentBatchHeader = append(cached.ParentBatchHeader, make([]byte, 248)...)
			if tc.state {
				rollup.SetStoredBlobHash(hash)
			}
			require.NoError(t, r.rollup())
			acc := r.rollupAcc
			record := acc.pendingTxs.GetAll()[0]
			old := record.Tx

			updated := *cached
			if tc.blobOnly {
				sidecar, err := batch.MakeBlobTxSidecar([]byte{1}, 1)
				require.NoError(t, err)
				updated.Sidecar = *sidecar
			} else {
				updated.ParentBatchHeader = bytes.Clone(cached.ParentBatchHeader)
				updated.ParentBatchHeader[152] = 1 // Last byte of the parent's post-state root.
				updated.PrevStateRoot[31] = 1
			}
			r.batchCacheLegacy.Set(7, &updated)
			data, hashes, err := r.packCommit(&updated, tc.state)
			require.NoError(t, err)
			client := &commitGasClient{Client: l1, estimate: 500_000, lastCommitted: big.NewInt(6)}
			r.L1Client = client
			l1.ClearReceipts()
			l1.MockReorg = tc.missing
			record.SendTime = 1
			record.QueryTimes = 4
			require.NoError(t, r.processSingleTx(acc, record))

			require.Len(t, client.calls, 1)
			require.Equal(t, data, client.calls[0].Data)
			require.Equal(t, hashes, client.calls[0].BlobHashes)
			require.Equal(t, 1, acc.pendingTxs.Len())
			tx := acc.pendingTxs.GetAll()[0].Tx
			require.NotEqual(t, old.Hash(), tx.Hash())
			require.Equal(t, old.Nonce(), tx.Nonce())
			require.Equal(t, old.Type(), tx.Type())
			require.Equal(t, data, tx.Data())
			require.Equal(t, hashes, tx.BlobHashes())
			if !tc.state {
				require.Equal(t, hashes, tx.BlobTxSidecar().BlobHashes())
			}
		})
	}
}

func TestDiscardedCommitWithInvalidOrMissingCache(t *testing.T) {
	r, _, l2, rollup := setupTestRollup(t)
	hash := cacheBlobBatch(t, r, 1, 0)
	require.NoError(t, r.rollup())
	acc := r.rollupAcc
	record := acc.pendingTxs.GetAll()[0]
	tx := record.Tx
	for _, header := range [][]byte{nil, headerWithBatchIndex(1)} {
		r.batchCacheLegacy.Set(1, &eth.RPCRollupBatch{ParentBatchHeader: header})
		require.ErrorContains(t, r.handleDiscardedTx(acc, record, tx, "commitBatch"), "does not target batch 1")
		require.Same(t, record, acc.pendingTxs.GetTxRecord(tx.Hash()))
	}
	r.batchCacheLegacy.Delete(1)
	l2.RollupBatchErr = errors.New("L2 unavailable")

	// A required method switch cannot be reconstructed. Do not send a transfer.
	rollup.SetStoredBlobHash(hash)
	record.QueryTimes = 5
	require.ErrorIs(t, r.handleDiscardedTx(acc, record, tx, "commitBatch"), errCommitRebuild)
	require.Zero(t, record.QueryTimes)
	require.Same(t, record, acc.pendingTxs.GetTxRecord(tx.Hash()))

	// When the original method and sidecar are valid, a cache miss need not block retry.
	rollup.SetStoredBlobHash(common.Hash{})
	require.NoError(t, r.handleDiscardedTx(acc, record, tx, "commitBatch"))
	require.Equal(t, 1, acc.pendingTxs.Len())
	require.Equal(t, tx.Hash(), acc.pendingTxs.GetAll()[0].Tx.Hash())
}

func TestRebuildEstimatesWithJournalAccount(t *testing.T) {
	r := setupSplitRollup(t)
	cacheBlobBatch(t, r, 1, 0)
	require.NoError(t, r.rollup())
	old := r.rollupAcc.pendingTxs.GetAll()[0].Tx.WithoutBlobTxSidecar()
	// The old account still owns the commit nonce after switching rollup signers.
	r.rollupAcc, r.finalizeAcc = r.finalizeAcc, r.rollupAcc
	client := &commitGasClient{Client: r.L1Client, estimate: 876_268}
	r.L1Client = client
	tx, err := r.ReSubmitTx(r.finalizeAcc, true, old)
	require.NoError(t, err)
	require.Len(t, client.calls, 1)
	sender, err := types.Sender(r.finalizeAcc.signer, tx)
	require.NoError(t, err)
	require.Equal(t, sender, client.calls[0].From)
}

func TestRebuiltCommitChecksEstimateAndFeeBeforeSigning(t *testing.T) {
	r, l1, _, rollup := setupTestRollup(t)
	rollup.SetStoredBlobHash(cacheBlobBatch(t, r, 1, 0))
	require.NoError(t, r.rollup())
	old := r.rollupAcc.pendingTxs.GetAll()[0].Tx

	// A reorg forces the type-2 commitState to be rebuilt with a blob.
	rollup.SetStoredBlobHash(common.Hash{})
	hits := failingExtAccount(t, r)
	r.cfg.RoughEstimateGas = true
	l1.EstimateGasErr = errors.New("RPC unavailable")
	_, err := r.ReSubmitTx(r.rollupAcc, false, old)
	require.ErrorIs(t, err, l1.EstimateGasErr)
	require.Zero(t, hits.Load())

	// The original limit would pass this cap, but the fresh estimate must not.
	r.cfg.TxFeeLimit = 1_000_000_000_000_000
	r.L1Client = &commitGasClient{Client: l1, estimate: 876_268}
	_, err = r.ReSubmitTx(r.rollupAcc, false, old)
	require.ErrorIs(t, err, utils.ErrExceedFeeLimit)
	require.Zero(t, hits.Load())
}

func TestDiscardedCommitWaitsForEstimate(t *testing.T) {
	r, l1, _, _ := setupTestRollup(t)
	cacheBlobBatch(t, r, 1, 0)
	require.NoError(t, r.rollup())
	acc := r.rollupAcc
	record := acc.pendingTxs.GetAll()[0]
	tx := record.Tx
	for _, msg := range []string{"execution reverted: batch ring full", "RPC unavailable"} {
		record.QueryTimes = 5
		l1.EstimateGasErr = errors.New(msg)
		require.ErrorContains(t, r.handleDiscardedTx(acc, record, tx, "commitBatch"), msg)
		require.Zero(t, record.QueryTimes)
		require.Equal(t, 1, acc.pendingTxs.Len())
		require.Same(t, record, acc.pendingTxs.GetTxRecord(tx.Hash()), "no replacement transfer")
	}
	l1.EstimateGasErr = nil
	require.NoError(t, r.handleDiscardedTx(acc, record, tx, "commitBatch"))
	require.True(t, acc.pendingTxs.ExistedIndex(1))
}

func TestDiscardedCommitAlreadyOnChainCanStillCancel(t *testing.T) {
	r, l1, _, rollup := setupTestRollup(t)
	hash := cacheBlobBatch(t, r, 1, 0)
	require.NoError(t, r.rollup())
	acc := r.rollupAcc
	record := acc.pendingTxs.GetAll()[0]
	rollup.SetLastCommittedBatchIndex(big.NewInt(1))
	rollup.SetStoredBlobHash(hash)
	l1.EstimateGasErr = errors.New("execution reverted: batch already committed")
	require.NoError(t, r.handleDiscardedTx(acc, record, record.Tx, "commitBatch"))
	require.Equal(t, 1, acc.pendingTxs.Len())
	cancel := acc.pendingTxs.GetAll()[0].Tx
	require.Equal(t, record.Tx.Nonce(), cancel.Nonce())
	require.Equal(t, record.Tx.To(), cancel.To())
	require.Equal(t, record.Tx.Type(), cancel.Type())
	require.Empty(t, cancel.Data())
}

func TestCommitAfterParentRollback(t *testing.T) {
	for _, tc := range []struct {
		name        string
		missing     bool
		queueParent bool
	}{
		{"pending", false, false},
		{"missing", true, false},
		{"pending with parent at higher nonce", false, true},
		{"missing with parent at higher nonce", true, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r, l1, _, rollup := setupTestRollup(t)
			r.cfg.MaxTxsInPendingPool = 12
			acc := r.rollupAcc
			cacheBlobBatch(t, r, 6, 0)
			cacheBlobBatch(t, r, 7, 0)
			cacheBlobBatch(t, r, 8, 0)
			rollup.SetLastCommittedBatchIndex(big.NewInt(6))
			require.NoError(t, r.rollup())
			require.EqualValues(t, 7, acc.pendingTxs.GetPindex())
			record := acc.pendingTxs.GetAll()[0]

			// Batch 6 rolled back. Batch 7 is either still in the mempool or missing.
			l1.ClearReceipts()
			l1.MockReorg = tc.missing
			client := &commitGasClient{Client: l1, estimate: 876_268, lastCommitted: big.NewInt(5)}
			r.L1Client = client
			rollup.SetLastCommittedBatchIndex(client.lastCommitted)
			require.NoError(t, r.processSingleTx(acc, record))
			require.Empty(t, client.calls, "do not cancel before the retry threshold")
			if tc.queueParent {
				require.NoError(t, r.rollup())
				require.True(t, acc.pendingTxs.ExistedIndex(6))
			}

			if tc.missing {
				record.QueryTimes = 4
			} else {
				record.SendTime = 1
			}
			l1.SendTxErr = errors.New("connection refused")
			require.ErrorContains(t, r.processSingleTx(acc, record), "connection refused")
			require.Same(t, record, acc.pendingTxs.GetTxRecord(record.Tx.Hash()))
			require.Zero(t, record.QueryTimes)

			l1.SendTxErr = nil
			if tc.missing {
				record.QueryTimes = 4
			}
			require.NoError(t, r.processSingleTx(acc, record))
			require.False(t, acc.pendingTxs.ExistedIndex(7))
			cancel := acc.pendingTxs.GetAll()[0].Tx
			require.Equal(t, record.Tx.Nonce(), cancel.Nonce())
			require.Equal(t, record.Tx.Type(), cancel.Type())
			require.Empty(t, cancel.Data())
			require.Positive(t, cancel.BlobGasFeeCap().Cmp(record.Tx.BlobGasFeeCap()))

			require.NoError(t, r.rollup())
			require.NoError(t, r.rollup())
			require.True(t, acc.pendingTxs.ExistedIndex(6))
			require.Equal(t, 2, acc.pendingTxs.Len(), "only the cancel and batch 6 should be tracked")
			require.Equal(t, cancel.Nonce()+1, acc.pendingTxs.GetAll()[1].Tx.Nonce())
			require.Len(t, client.calls, 3, "two cancel attempts and one submission of batch 6")
			journal, err := acc.pendingTxs.journal.ParseAllTxs()
			require.NoError(t, err)
			require.Len(t, journal, 2)
			require.Equal(t, cancel.Hash(), journal[0].Hash())

			client.lastCommitted = big.NewInt(6)
			rollup.SetLastCommittedBatchIndex(client.lastCommitted)
			require.NoError(t, r.rollup())
			require.True(t, acc.pendingTxs.ExistedIndex(7), "the next submission must not skip batch 7")
		})
	}
}

func TestCommitWaitsForParentAtLowerNonce(t *testing.T) {
	for _, state := range []string{"pending", "missing"} {
		t.Run(state, func(t *testing.T) {
			r, l1, _, rollup := setupTestRollup(t)
			r.cfg.MaxTxsInPendingPool = 12
			acc := r.rollupAcc
			for _, index := range []uint64{6, 7} {
				cacheBlobBatch(t, r, index, 0)
				rollup.SetLastCommittedBatchIndex(new(big.Int).SetUint64(index - 1))
				require.NoError(t, r.rollup())
			}
			l1.ClearReceipts()
			l1.MockReorg = state == "missing"
			client := &commitGasClient{Client: l1, lastCommitted: big.NewInt(5)}
			r.L1Client = client
			rollup.SetLastCommittedBatchIndex(client.lastCommitted)
			child := acc.pendingTxs.GetAll()[1]
			child.SendTime = 1
			child.QueryTimes = 4
			require.NoError(t, r.processSingleTx(acc, child))
			require.NoError(t, r.rollup())
			require.Empty(t, client.calls, "no retry, cancellation or duplicate parent")
			require.Same(t, child, acc.pendingTxs.GetTxRecord(child.Tx.Hash()))
			require.True(t, acc.pendingTxs.ExistedIndex(6))
		})
	}
}

func TestRoughCommitGasCoversRingGrowth(t *testing.T) {
	// Amsterdam ring growth used ~867k gas before accounting for L1 messages.
	require.GreaterOrEqual(t, flags.RollupTxGasBase.Value, uint64(900_000))
	for _, tc := range []struct {
		name     string
		base     uint64
		messages uint16
		want     uint64
	}{
		{"no messages", flags.RollupTxGasBase.Value, 0, 1_080_000},
		{"old base override", 530_000, 2, 1_090_080},
		{"higher base override", 1_000_000, 2, 1_210_080},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r, l1, _, _ := setupTestRollup(t)
			r.cfg.RollupTxGasBase = tc.base
			r.cfg.RollupTxGasPerL1Msg = flags.RollupTxGasPerL1Msg.Value
			r.cfg.GasLimitBuffer = flags.GasLimitBuffer.Value
			cacheBlobBatch(t, r, 1, tc.messages)
			l1.EstimateGasErr = errors.New("connection refused")
			require.NoError(t, r.rollup())
			require.Zero(t, r.rollupAcc.pendingTxs.Len(), "rough estimate is opt-in")

			r.cfg.RoughEstimateGas = true
			require.NoError(t, r.rollup())
			require.Equal(t, 1, r.rollupAcc.pendingTxs.Len())
			tx := r.rollupAcc.pendingTxs.GetAll()[0].Tx
			require.EqualValues(t, types.BlobTxType, tx.Type())
			require.Equal(t, tc.want, tx.Gas())
		})
	}
}
