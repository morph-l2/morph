package services

import (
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
	estimate uint64
	calls    []ethereum.CallMsg
}

func (c *commitGasClient) EstimateGas(_ context.Context, msg ethereum.CallMsg) (uint64, error) {
	c.calls = append(c.calls, msg)
	return c.estimate, nil
}

func cacheBlobBatch(t *testing.T, r *Rollup, messages uint16) common.Hash {
	t.Helper()
	sidecar, err := batch.MakeBlobTxSidecar(nil, 1)
	require.NoError(t, err)
	r.batchCacheLegacy.Set(1, &eth.RPCRollupBatch{
		Version:           1,
		ParentBatchHeader: headerWithBatchIndex(0),
		LastBlockNumber:   10,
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
			hash := cacheBlobBatch(t, r, 0)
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

func TestRebuiltCommitChecksEstimateAndFeeBeforeSigning(t *testing.T) {
	r, l1, _, rollup := setupTestRollup(t)
	rollup.SetStoredBlobHash(cacheBlobBatch(t, r, 0))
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
	cacheBlobBatch(t, r, 0)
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
	cacheBlobBatch(t, r, 0)
	require.NoError(t, r.rollup())
	acc := r.rollupAcc
	record := acc.pendingTxs.GetAll()[0]
	rollup.SetLastCommittedBatchIndex(big.NewInt(1))
	l1.EstimateGasErr = errors.New("execution reverted: batch already committed")
	require.NoError(t, r.handleDiscardedTx(acc, record, record.Tx, "commitBatch"))
	require.Equal(t, 1, acc.pendingTxs.Len())
	cancel := acc.pendingTxs.GetAll()[0].Tx
	require.Equal(t, record.Tx.Nonce(), cancel.Nonce())
	require.Equal(t, record.Tx.To(), cancel.To())
	require.Equal(t, record.Tx.Type(), cancel.Type())
	require.Empty(t, cancel.Data())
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
			cacheBlobBatch(t, r, tc.messages)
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
