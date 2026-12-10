package services

import (
	"crypto/rand"
	"crypto/rsa"
	"errors"
	"math/big"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/holiman/uint256"
	"github.com/morph-l2/go-ethereum/accounts/abi"
	"github.com/morph-l2/go-ethereum/common"
	"github.com/morph-l2/go-ethereum/core"
	ethtypes "github.com/morph-l2/go-ethereum/core/types"
	"github.com/morph-l2/go-ethereum/crypto/kzg4844"
	"github.com/morph-l2/go-ethereum/eth"
	"github.com/stretchr/testify/require"

	"morph-l2/bindings/bindings"
	"morph-l2/tx-submitter/l1checker"
	"morph-l2/tx-submitter/localpool"
	"morph-l2/tx-submitter/mock"
	"morph-l2/tx-submitter/utils"
)

// postOsaka moves the mock L1 head past the mainnet Osaka fork (chain id 1).
func postOsaka(l1Mock *mock.L1ClientWrapper) {
	l1Mock.Header.Number = big.NewInt(30_000_000)
	l1Mock.Header.Time = 1_800_000_000
}

// failingExtAccount replaces the rollup account with an external-sign account
// whose sign service always fails, and returns the sign request counter.
func failingExtAccount(t *testing.T, r *Rollup) *atomic.Int32 {
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		hits.Add(1)
		w.WriteHeader(http.StatusInternalServerError)
	}))
	t.Cleanup(srv.Close)
	rsaKey, err := rsa.GenerateKey(rand.Reader, 1024)
	require.NoError(t, err)
	acc := NewExternalAccount("rollup", r.rollupAcc.WalletAddr(),
		ExternalSignConfig{Appid: "test", RsaPriv: rsaKey, Chain: "TEST", Url: srv.URL},
		ethtypes.LatestSignerForChainID(r.chainId), nil)
	acc.pendingTxs = NewPendingTxs(mock.NewMockJournal())
	r.rollupAcc, r.finalizeAcc = acc, acc
	return &hits
}

func newBlobTestTx(nonce uint64, data []byte, sidecar *ethtypes.BlobTxSidecar) *ethtypes.Transaction {
	return ethtypes.NewTx(&ethtypes.BlobTx{
		ChainID:    uint256.NewInt(1),
		Nonce:      nonce,
		GasTipCap:  uint256.NewInt(1e9),
		GasFeeCap:  uint256.NewInt(3e9),
		Gas:        200_000,
		Data:       data,
		BlobFeeCap: uint256.NewInt(1),
		BlobHashes: sidecar.BlobHashes(),
		Sidecar:    sidecar,
	})
}

// #4: a blob commitBatch restored from the journal has no sidecar; the resend
// must rebuild it from the batch cache instead of signing an invalid blob tx.
func TestResubmitJournalRestoredBlobCommitRebuildsSidecar(t *testing.T) {
	for _, osaka := range []bool{false, true} {
		r, l1Mock, _, _ := setupTestRollup(t)
		if osaka {
			postOsaka(l1Mock)
		}
		targetABI, err := abi.JSON(strings.NewReader(submitterRollupCommitABI))
		require.NoError(t, err)
		r.abi = &targetABI

		sidecar, err := emptyBlobSidecar(ethtypes.BlobSidecarVersion0)
		require.NoError(t, err)
		batch := &eth.RPCRollupBatch{
			Version:           1,
			ParentBatchHeader: make([]byte, 9), // parent index 0 -> batch 1
			LastBlockNumber:   10,
			Sidecar:           ethtypes.BlobTxSidecar{Blobs: sidecar.Blobs, Commitments: sidecar.Commitments},
		}
		r.batchCacheLegacy.Set(1, batch)
		data, err := targetABI.Pack("commitBatch", bindings.IRollupBatchDataInput{
			Version:           1,
			ParentBatchHeader: batch.ParentBatchHeader,
			LastBlockNumber:   batch.LastBlockNumber,
		})
		require.NoError(t, err)

		signed, err := r.rollupAcc.Sign(newBlobTestTx(3, data, sidecar))
		require.NoError(t, err)
		enc, err := localpool.EncodeTx(signed)
		require.NoError(t, err)
		restored, err := localpool.ParseTx(enc)
		require.NoError(t, err)
		require.Nil(t, restored.BlobTxSidecar(), "journal decoding drops the sidecar")

		newTx, err := r.ReSubmitTx(r.rollupAcc, true, restored)
		require.NoError(t, err)
		require.Equal(t, uint8(ethtypes.BlobTxType), newTx.Type())
		require.Equal(t, restored.Nonce(), newTx.Nonce())
		require.Equal(t, restored.BlobHashes(), newTx.BlobHashes())
		sc := newTx.BlobTxSidecar()
		require.NotNil(t, sc)
		if osaka {
			require.Equal(t, ethtypes.BlobSidecarVersion1, sc.Version)
			require.Len(t, sc.Proofs, kzg4844.CellProofsPerBlob)
		} else {
			require.Equal(t, ethtypes.BlobSidecarVersion0, sc.Version)
			require.Len(t, sc.Proofs, 1)
		}
	}
}

// A blob tx without sidecar that cannot be rebuilt is never signed.
func TestResubmitBlobTxWithoutSidecarIsNotSigned(t *testing.T) {
	r, _, _, _ := setupTestRollup(t)
	hits := failingExtAccount(t, r)
	tx := ethtypes.NewTx(&ethtypes.BlobTx{
		ChainID: uint256.NewInt(1), Nonce: 1, GasTipCap: uint256.NewInt(1), GasFeeCap: uint256.NewInt(1),
		Gas: 21000, BlobFeeCap: uint256.NewInt(1), BlobHashes: []common.Hash{{1}},
	})
	_, err := r.ReSubmitTx(r.rollupAcc, true, tx)
	require.ErrorContains(t, err, "no sidecar")
	require.Zero(t, hits.Load())
}

// A cancel blob tx restored from the journal gets its empty-blob sidecar back.
func TestResubmitJournalRestoredCancelBlobTx(t *testing.T) {
	r, l1Mock, _, _ := setupTestRollup(t)
	postOsaka(l1Mock)
	sidecar, err := emptyBlobSidecar(ethtypes.BlobSidecarVersion0)
	require.NoError(t, err)
	restored := newBlobTestTx(3, nil, sidecar).WithoutBlobTxSidecar()

	newTx, err := r.ReSubmitTx(r.rollupAcc, false, restored)
	require.NoError(t, err)
	sc := newTx.BlobTxSidecar()
	require.NotNil(t, sc)
	require.Equal(t, ethtypes.BlobSidecarVersion1, sc.Version)
	require.NoError(t, kzg4844.VerifyCellProofs(sc.Blobs, sc.Commitments, sc.Proofs))
}

// #3: after Osaka the cancel blob tx must carry a v1 sidecar with valid cell
// proofs. Both cancel types keep the original target (sign whitelist), carry
// no value and use the estimated small gas limit, not the original one.
func TestCancelTxSidecarVersionAndTarget(t *testing.T) {
	for _, osaka := range []bool{false, true} {
		r, l1Mock, _, _ := setupTestRollup(t)
		if osaka {
			postOsaka(l1Mock)
		}
		rollupAddr := common.HexToAddress("0x1234")

		sidecar, err := emptyBlobSidecar(ethtypes.BlobSidecarVersion0)
		require.NoError(t, err)
		blobTx := ethtypes.NewTx(&ethtypes.BlobTx{
			ChainID: uint256.NewInt(1), Nonce: 2, GasTipCap: uint256.NewInt(2e9), GasFeeCap: uint256.NewInt(10e9),
			Gas: 200_000, To: rollupAddr, Data: []byte{1, 2, 3, 4}, BlobFeeCap: uint256.NewInt(5e9),
			BlobHashes: sidecar.BlobHashes(), Sidecar: sidecar,
		})
		cancel, err := r.CancelTx(r.rollupAcc, blobTx)
		require.NoError(t, err)
		require.Equal(t, rollupAddr, *cancel.To())
		require.Zero(t, cancel.Value().Sign())
		require.Empty(t, cancel.Data())
		require.Equal(t, uint64(21000), cancel.Gas(), "mock estimate, not the original 200k")
		sc := cancel.BlobTxSidecar()
		require.NoError(t, sc.ValidateBlobCommitmentHashes(cancel.BlobHashes()))
		if osaka {
			require.Equal(t, ethtypes.BlobSidecarVersion1, sc.Version)
			require.NoError(t, kzg4844.VerifyCellProofs(sc.Blobs, sc.Commitments, sc.Proofs))
		} else {
			require.Equal(t, ethtypes.BlobSidecarVersion0, sc.Version)
			require.NoError(t, kzg4844.VerifyBlobProof(&sc.Blobs[0], sc.Commitments[0], sc.Proofs[0]))
		}

		dynTx := ethtypes.NewTx(&ethtypes.DynamicFeeTx{
			ChainID: big.NewInt(1), Nonce: 1, GasTipCap: big.NewInt(2e9), GasFeeCap: big.NewInt(10e9),
			Gas: 100_000, To: &rollupAddr, Value: big.NewInt(5), Data: []byte{1, 2, 3, 4},
		})
		cancel, err = r.CancelTx(r.rollupAcc, dynTx)
		require.NoError(t, err)
		require.Equal(t, rollupAddr, *cancel.To())
		require.Zero(t, cancel.Value().Sign())
	}
}

func TestCancelTxGas(t *testing.T) {
	r, l1Mock, _, _ := setupTestRollup(t)
	acc, to := r.rollupAcc, common.HexToAddress("0x1234")
	one := big.NewInt(1)

	require.Equal(t, uint64(21000), r.cancelTxGas(acc, to, 1_000_000, one, one), "estimate")
	r.cfg.GasLimitBuffer = 20
	require.Equal(t, uint64(25200), r.cancelTxGas(acc, to, 1_000_000, one, one), "estimate + buffer")
	require.Equal(t, uint64(22000), r.cancelTxGas(acc, to, 22000, one, one), "capped at original")

	l1Mock.EstimateGasErr = errors.New("connection refused")
	require.Equal(t, uint64(cancelTxFallbackGas), r.cancelTxGas(acc, to, 1_000_000, one, one), "fallback")
	require.Equal(t, uint64(50_000), r.cancelTxGas(acc, to, 50_000, one, one), "fallback capped at original")
}

// #2a: locally rejected txs must not reach the external sign service.
func TestPreSendCheckRunsBeforeSign(t *testing.T) {
	tx := newTestTx(1)

	r, _, _, _ := setupTestRollup(t)
	hits := failingExtAccount(t, r)
	r.cfg.TxFeeLimit = 1
	_, err := r.ReSubmitTx(r.rollupAcc, false, tx)
	require.ErrorIs(t, err, utils.ErrExceedFeeLimit)
	_, err = r.CancelTx(r.rollupAcc, tx)
	require.ErrorIs(t, err, utils.ErrExceedFeeLimit)
	_, err = r.createReplacementTransferTx(r.rollupAcc, tx)
	require.ErrorIs(t, err, utils.ErrExceedFeeLimit)
	require.Zero(t, hits.Load())

	r, _, _, _ = setupTestRollup(t)
	hits = failingExtAccount(t, r)
	r.bm = l1checker.NewBlockMonitor(5, nil) // no block seen yet -> not growing
	_, err = r.ReSubmitTx(r.rollupAcc, false, tx)
	require.ErrorIs(t, err, ErrBlockNotGrowth)
	require.Zero(t, hits.Load())
}

// #2b: transient resend failures keep the original tx (no transfer fallback),
// restart the missing-query count, and do not bypass the sign backoff.
func TestHandleDiscardedTxTransientErrorNoTransfer(t *testing.T) {
	t.Run("fee limit", func(t *testing.T) {
		r, _, _, _ := setupTestRollup(t)
		acc := r.rollupAcc
		tx, err := acc.Sign(newTestTx(7))
		require.NoError(t, err)
		require.NoError(t, acc.pendingTxs.Add(tx))
		record := acc.pendingTxs.GetTxRecord(tx.Hash())
		record.QueryTimes = 5
		r.cfg.TxFeeLimit = 1

		err = r.handleDiscardedTx(acc, record, tx, "commitBatch")
		require.ErrorIs(t, err, utils.ErrExceedFeeLimit)
		require.Equal(t, 1, acc.pendingTxs.Len(), "no transfer replacement may be tracked")
		require.Same(t, record, acc.pendingTxs.GetTxRecord(tx.Hash()))
		require.Zero(t, record.QueryTimes)
	})

	t.Run("sign failure", func(t *testing.T) {
		r, _, _, _ := setupTestRollup(t)
		hits := failingExtAccount(t, r)
		acc := r.rollupAcc
		tx := newTestTx(7)
		require.NoError(t, acc.pendingTxs.Add(tx))
		record := acc.pendingTxs.GetTxRecord(tx.Hash())
		record.QueryTimes = 5

		err := r.handleDiscardedTx(acc, record, tx, "commitBatch")
		require.ErrorIs(t, err, ErrExternalSign)
		require.EqualValues(t, 1, hits.Load(), "no immediate second sign request for a transfer")
		require.Same(t, record, acc.pendingTxs.GetTxRecord(tx.Hash()))
		require.Zero(t, record.QueryTimes)

		record.QueryTimes = 5
		err = r.handleDiscardedTx(acc, record, tx, "commitBatch")
		require.ErrorIs(t, err, ErrSignBackoff)
		require.EqualValues(t, 1, hits.Load())
	})
}

func TestIsTransientResendErr(t *testing.T) {
	for _, err := range []error{
		ErrExternalSign, ErrBlockNotGrowth, utils.ErrExceedFeeLimit,
		errors.New("dial tcp: connection refused"),
		errors.New("context deadline exceeded (Client.Timeout exceeded while awaiting headers)"),
		core.ErrInsufficientFunds, core.ErrTxPoolOverflow,
	} {
		require.True(t, isTransientResendErr(errors.Join(errors.New("send tx error"), err)), err.Error())
	}
	for _, err := range []error{
		errors.New("cannot rebuild rollup commit tx: batch 3 not in cache"),
		errors.New("nonce too high"),
		errors.New("blob tx 0x01 has no sidecar and cannot be rebuilt"),
	} {
		require.False(t, isTransientResendErr(err), err.Error())
	}
}
