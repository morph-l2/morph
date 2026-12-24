package services

import (
	"context"
	"errors"
	"fmt"
	"io"
	"math/big"
	"net"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/holiman/uint256"
	"github.com/morph-l2/go-ethereum"
	"github.com/morph-l2/go-ethereum/accounts/abi"
	"github.com/morph-l2/go-ethereum/common"
	"github.com/morph-l2/go-ethereum/consensus/misc/eip4844"
	"github.com/morph-l2/go-ethereum/core"
	ethtypes "github.com/morph-l2/go-ethereum/core/types"
	"github.com/morph-l2/go-ethereum/eth"
	"github.com/morph-l2/go-ethereum/log"
	"github.com/morph-l2/go-ethereum/params"
	"github.com/morph-l2/go-ethereum/rpc"

	"morph-l2/bindings/bindings"
	"morph-l2/common/batch"
	"morph-l2/common/blob"
	"morph-l2/tx-submitter/constants"
	"morph-l2/tx-submitter/db"
	"morph-l2/tx-submitter/iface"
	"morph-l2/tx-submitter/l1checker"
	"morph-l2/tx-submitter/metrics"
	"morph-l2/tx-submitter/types"
	"morph-l2/tx-submitter/utils"
)

const (
	txSlotSize           = 32 * 1024
	txMaxSize            = 4 * txSlotSize // 128KB
	rollupSumKey         = "rollup_sum"
	finalizeSumKey       = "finalize_sum"
	collectedL1FeeSumKey = "collected_l1_fee_sum"
)

type Rollup struct {
	ctx         context.Context
	metrics     *metrics.Metrics
	l1RpcClient *rpc.Client
	L1Client    iface.Client
	L2Clients   []iface.L2Client
	Rollup      iface.IRollup
	Submitter   iface.ISubmitter
	chainId     *big.Int
	rollupAddr  common.Address
	abi         *abi.ABI
	// rollupAcc sends commitBatch / commitState; finalizeAcc sends finalizeBatch.
	// They point to the same instance in single-account compatibility mode.
	rollupAcc   *Account
	finalizeAcc *Account
	// sharedAcctMu serializes rollup() and finalize() only in single-account
	// mode, where both share one nonce sequence.
	sharedAcctMu sync.Mutex
	// cfg
	cfg utils.Config
	// leveldb
	ldb *db.Db
	// rollupFeeSum
	rollupFeeSum float64
	// finalizeFeeSum
	finalizeFeeSum float64
	// collectedL1FeeSum
	collectedL1FeeSum float64
	// batchcache
	batchCache       *batch.BatchCache
	batchCacheLegacy *types.BatchCacheLegacy
	bm               *l1checker.BlockMonitor
	reorgDetector    iface.IReorgDetector

	ChainConfigMap blob.ChainBlobConfigs
}

func NewRollup(
	ctx context.Context,
	metrics *metrics.Metrics,
	l1RpcClient *rpc.Client,
	l1 iface.Client,
	l2Clients []iface.L2Client,
	rollup iface.IRollup,
	submitter iface.ISubmitter,
	chainId *big.Int,
	rollupAcc *Account,
	finalizeAcc *Account,
	rollupAddr common.Address,
	abi *abi.ABI,
	cfg utils.Config,
	ldb *db.Db,
	bm *l1checker.BlockMonitor,
	l2Caller *types.L2Caller,
) *Rollup {
	reorgDetector := NewReorgDetector(l1)
	if finalizeAcc == nil {
		finalizeAcc = rollupAcc
	}
	r := &Rollup{
		ctx:         ctx,
		metrics:     metrics,
		l1RpcClient: l1RpcClient,
		L1Client:    l1,
		Rollup:      rollup,
		Submitter:   submitter,
		L2Clients:   l2Clients,
		rollupAcc:   rollupAcc,
		finalizeAcc: finalizeAcc,
		chainId:     chainId,
		rollupAddr:  rollupAddr,
		abi:         abi,
		cfg:         cfg,
		batchCache: batch.NewBatchCache(
			nil,
			func(blockTimestamp uint64) bool {
				return cfg.BatchV2UpgradeTime > 0 && blockTimestamp >= cfg.BatchV2UpgradeTime
			},
			cfg.MaxBlobCount,
			cfg.BatchBlockInterval,
			cfg.BatchTimeout,
			l1,
			&iface.L2Clients{Clients: l2Clients},
			rollup,
			l2Caller,
			ldb,
		),
		ldb:            ldb,
		bm:             bm,
		reorgDetector:  reorgDetector,
		ChainConfigMap: blob.ChainConfigMap,
	}
	if !cfg.SealBatch {
		fetcher := NewBatchFetcher(l2Clients)
		r.batchCacheLegacy = types.NewBatchCacheLegacy(fetcher)
	}
	return r
}

func (r *Rollup) Start() error {

	// init rollup service
	if err := r.PreCheck(); err != nil {
		return err
	}

	// journal + pending pool per account
	for _, acc := range r.accounts() {
		if err := acc.initPending(r.abi); err != nil {
			log.Crit("init account failed", "account", acc.name, "error", err)
		}
	}
	if !r.splitAccounts() {
		log.Warn("finalize account not configured, running in single-account compatibility mode")
	}

	// init fee metrics sum
	err := r.InitFeeMetricsSum()
	if err != nil {
		return fmt.Errorf("init fee metrics sum failed: %w", err)
	}

	/// start services
	// start l1 monitor
	go r.bm.StartMonitoring()

	// metrics
	go utils.Loop(r.ctx, 10*time.Second, func() {
		// get balance of every distinct wallet
		for i, acc := range r.accounts() {
			balance, err := r.L1Client.BalanceAt(context.Background(), acc.WalletAddr(), nil)
			if err != nil {
				log.Error("get wallet balance error", "account", acc.name, "error", err)
				if utils.IsRpcErr(err) {
					r.metrics.IncRpcErrors()
				}
				return
			}
			// balance to eth
			balanceEth := new(big.Rat).SetFrac(balance, big.NewInt(params.Ether))

			// parse float64 from string
			balanceEthFloat, err := strconv.ParseFloat(balanceEth.FloatString(18), 64)
			if err != nil {
				log.Warn("parse balance to float error", "error", err)
				return
			}
			if i == 0 {
				r.metrics.SetWalletBalance(balanceEthFloat)
			} else {
				r.metrics.SetFinalizeWalletBalance(balanceEthFloat)
			}
		}
		// last committed batch
		lastCommittedBatch, err := r.Rollup.LastCommittedBatchIndex(nil)
		if err != nil {
			log.Warn("get last committed batch error", "error", err)
			return
		}
		r.metrics.SetLastCommittedBatch(lastCommittedBatch.Uint64())
		// last finalized batch
		lastFinalizedBatch, err := r.Rollup.LastFinalizedBatchIndex(nil)
		if err != nil {
			log.Warn("get last finalized batch error", "error", err)
			return
		}
		r.metrics.SetLastFinalizedBatch(lastFinalizedBatch.Uint64())

		// has pending finalize batch (outside challenge window)
		hasPendingFinalizeBatch := false
		if lastCommittedBatch.Uint64() > lastFinalizedBatch.Uint64() {
			// Check if the next batch to finalize is outside challenge window
			nextToFinalize := new(big.Int).Add(lastFinalizedBatch, big.NewInt(1))
			inWindow, err := r.Rollup.BatchInsideChallengeWindow(nil, nextToFinalize)
			if err != nil {
				log.Warn("check challenge window error", "error", err, "batch_index", nextToFinalize.Uint64())
			} else if !inWindow {
				// Batch is outside challenge window and ready to finalize
				hasPendingFinalizeBatch = true
			}
		}
		r.metrics.SetHasPendingFinalizeBatch(hasPendingFinalizeBatch)
	})

	if r.cfg.Finalize {
		go utils.Loop(r.ctx, r.cfg.FinalizeInterval, func() {
			defer r.lockIfShared()()

			if err := r.finalize(); err != nil {
				if errors.Is(err, ErrSignBackoff) {
					log.Debug("finalize skipped", "reason", err)
					return
				}
				log.Error("finalize failed", "error", err)
				if utils.IsRpcErr(err) {
					r.metrics.IncRpcErrors()
				}

			}
		})
	}

	var processtxMu sync.Mutex
	go utils.Loop(r.ctx, r.cfg.TxProcessInterval, func() {
		processtxMu.Lock()
		defer processtxMu.Unlock()
		if err := r.ProcessTx(); err != nil {
			if errors.Is(err, ErrSignBackoff) {
				log.Debug("process tx skipped", "reason", err)
				return
			}
			log.Error("process tx err", "error", err)
			if utils.IsRpcErr(err) {
				r.metrics.IncRpcErrors()
			}
		}
	})

	if r.cfg.SealBatch {
		batchCacheReady := make(chan struct{})

		go func() {
			for {
				if initErr := r.batchCache.InitAndSyncFromDatabase(); initErr != nil {
					log.Error("init and sync from database failed, wait for the next try", "error", initErr)
					retry := time.NewTimer(5 * time.Second)
					select {
					case <-r.ctx.Done():
						retry.Stop()
						return
					case <-retry.C:
					}
					continue
				}

				// In SealBatch mode the commit loop must not exist before the
				// migrated cache has passed transition validation. Finalization
				// and pending-transaction processing are started independently
				// above and remain available while initialization is retried.
				close(batchCacheReady)
				r.startRollupLoop()
				return
			}
		}()

		go func() {
			select {
			case <-r.ctx.Done():
				return
			case <-batchCacheReady:
			}
			utils.Loop(r.ctx, r.cfg.TxProcessInterval, func() {
				if assembleErr := r.batchCache.AssembleCurrentBatchHeader(); assembleErr != nil {
					log.Error("assemble current batch failed, wait for the next try", "error", assembleErr)
					return
				}
				if index, err := r.batchCache.LatestBatchIndex(); err != nil {
					log.Error("cannot get the latest batch index from batch cache", "error", err)
					return
				} else {
					r.metrics.SetLastCacheBatchIndex(index)
				}
			})
		}()
	} else {
		r.startRollupLoop()
	}

	return nil
}

func (r *Rollup) startRollupLoop() {
	go utils.Loop(r.ctx, r.cfg.RollupInterval, func() {
		defer r.lockIfShared()()
		if err := r.rollup(); err != nil {
			if errors.Is(err, ErrSignBackoff) {
				log.Debug("rollup skipped", "reason", err)
				return
			}
			if utils.IsRpcErr(err) {
				r.metrics.IncRpcErrors()
			}
			log.Error("rollup failed,wait for the next try", "error", err)
		}
	})
}

// splitAccounts reports whether rollup and finalize use distinct accounts.
func (r *Rollup) splitAccounts() bool {
	return r.finalizeAcc != r.rollupAcc
}

// accounts returns the distinct accounts (one in single-account mode).
func (r *Rollup) accounts() []*Account {
	if r.splitAccounts() {
		return []*Account{r.rollupAcc, r.finalizeAcc}
	}
	return []*Account{r.rollupAcc}
}

// lockIfShared locks sharedAcctMu in single-account mode (shared nonce) and
// returns the unlock func; in split mode it is a no-op so rollup and finalize
// run in parallel.
func (r *Rollup) lockIfShared() func() {
	if r.splitAccounts() {
		return func() {}
	}
	r.sharedAcctMu.Lock()
	return r.sharedAcctMu.Unlock
}

func (r *Rollup) ProcessTx() error {
	// Check for reorgs first with exponential backoff retry
	hasReorg, depth, err := r.detectReorgWithRetry()
	if err != nil {
		log.Warn("Failed to check for reorgs", "error", err)
	}
	if hasReorg {
		if err := r.handleReorg(depth); err != nil {
			log.Warn("Post-reorg handling failed", "error", err)
		}
	}

	// Each account is processed independently so one stuck account cannot
	// block the other; the first error is returned after all were attempted.
	// A real error takes precedence over a sign-backoff skip so it is still
	// logged and counted by the caller.
	var firstErr error
	for _, acc := range r.accounts() {
		err := r.processAccountTxs(acc)
		if err == nil {
			continue
		}
		if firstErr == nil || (errors.Is(firstErr, ErrSignBackoff) && !errors.Is(err, ErrSignBackoff)) {
			firstErr = err
		}
	}
	return firstErr
}

func (r *Rollup) processAccountTxs(acc *Account) error {
	txRecords := acc.pendingTxs.GetAll()
	if len(txRecords) == 0 {
		return nil
	}

	var backoffErr error
	for _, txRecord := range txRecords {
		if err := r.processSingleTx(acc, txRecord); err != nil {
			if errors.Is(err, ErrSignBackoff) {
				// Nothing was signed or sent for this tx; keep processing the
				// rest so confirmations/removals are not held up by the backoff.
				if backoffErr == nil {
					backoffErr = err
				}
				continue
			}
			log.Error("Transaction processing failed",
				"account", acc.name,
				"tx_hash", txRecord.Tx.Hash().String(),
				"error", err)
			return fmt.Errorf("transaction processing failed: %w", err)
		}
	}
	return backoffErr
}

// Helper function to detect reorgs with retry
func (r *Rollup) detectReorgWithRetry() (bool, uint64, error) {
	var lastErr error
	for i := 0; i < 3; i++ { // Try up to 3 times
		hasReorg, depth, err := r.reorgDetector.DetectReorg(r.ctx)
		if err == nil {
			return hasReorg, depth, nil
		}
		lastErr = err
		time.Sleep(time.Duration(i+1) * time.Second) // Exponential backoff
	}
	return false, 0, lastErr
}

// Handle chain reorganization (metrics + pending pool; DetectReorg only detects and updates block history).
func (r *Rollup) handleReorg(depth uint64) error {
	r.metrics.SetReorgDepth(float64(depth))
	r.metrics.IncReorgs()
	for _, acc := range r.accounts() {
		if acc.pendingTxs != nil {
			acc.pendingTxs.ClearConfirmedTxs()
		}
	}
	return nil
}

// Process a single transaction
func (r *Rollup) processSingleTx(acc *Account, txRecord *types.TxRecord) error {
	rtx := txRecord.Tx
	method := utils.ParseMethod(rtx, r.abi)

	log.Info("Processing transaction",
		"hash", rtx.Hash().String(),
		"nonce", rtx.Nonce(),
		"method", method,
		"query_times", txRecord.QueryTimes)

	// Check transaction status
	status, err := r.getTxStatus(rtx)
	if err != nil {
		return fmt.Errorf("get tx status error: %w", err)
	}

	switch status.state {
	case txStatusPending:
		return r.handlePendingTx(acc, txRecord, rtx, method)
	case txStatusConfirmed:
		// Get current block number
		currentBlock, err := r.L1Client.BlockNumber(context.Background())
		if err != nil {
			return fmt.Errorf("get current block number error: %v", err)
		}

		// Check confirmation depth
		if status.receipt != nil && currentBlock >= status.receipt.BlockNumber.Uint64()+6 {
			// Update fee metrics before removing the transaction
			if err := r.updateFeeMetrics(rtx, status.receipt, method); err != nil {
				log.Error("Failed to update fee metrics",
					"error", err,
					"tx_hash", rtx.Hash().String())
			}

			// Transaction has 6 confirmations, remove it from tracking
			log.Info("Removing confirmed tx from tracking after 6 blocks",
				"tx_hash", rtx.Hash().String(),
				"block_number", status.receipt.BlockNumber.Uint64(),
				"current_block", currentBlock,
				"gas_used", status.receipt.GasUsed,
				"effective_gas_price", status.receipt.EffectiveGasPrice,
				"method", method)
			if err := acc.pendingTxs.Remove(rtx.Hash()); err != nil {
				log.Error("failed to remove transaction", "hash", rtx.Hash().String(), "error", err)
			}
			r.metrics.IncTxConfirmed(method)
			return nil
		}
		return r.handleConfirmedTx(acc, txRecord, rtx, status, currentBlock)
	case txStatusMissing:
		return r.handleMissingTx(acc, txRecord, rtx, method)
	default:
		return fmt.Errorf("unknown transaction status: %v", status.state)
	}
}

// updateFeeMetrics updates all fee-related metrics for a confirmed transaction
func (r *Rollup) updateFeeMetrics(tx *ethtypes.Transaction, receipt *ethtypes.Receipt, method string) error {
	txFeeEth := calcFee(tx, receipt)
	txFeeFloat, _ := txFeeEth.Float64()

	// Update metrics based on transaction type
	if constants.IsCommitLikeMethod(method) {
		r.rollupFeeSum += txFeeFloat
		r.metrics.RollupCostSum.Add(txFeeFloat)
		r.metrics.RollupCost.Set(txFeeFloat)
		// Update leveldb
		err := r.ldb.PutFloat(rollupSumKey, r.rollupFeeSum)
		if err != nil {
			return fmt.Errorf("failed to update rollup fee sum in leveldb: %w", err)
		}
	} else if method == constants.MethodFinalizeBatch {
		r.finalizeFeeSum += txFeeFloat
		r.metrics.FinalizeCostSum.Add(txFeeFloat)
		r.metrics.FinalizeCost.Set(txFeeFloat)
		// Update leveldb
		err := r.ldb.PutFloat(finalizeSumKey, r.finalizeFeeSum)
		if err != nil {
			return fmt.Errorf("failed to update finalize fee sum in leveldb: %w", err)
		}
	}

	return nil
}

type txStatus struct {
	state   int
	receipt *ethtypes.Receipt
}

const (
	txStatusPending = iota
	txStatusConfirmed
	txStatusMissing
)

func (r *Rollup) getTxStatus(tx *ethtypes.Transaction) (*txStatus, error) {
	receipt, err := r.L1Client.TransactionReceipt(context.Background(), tx.Hash())
	if err == nil {
		return &txStatus{state: txStatusConfirmed, receipt: receipt}, nil
	}

	if !utils.ErrStringMatch(err, ethereum.NotFound) {
		return nil, fmt.Errorf("query tx receipt error: %w", err)
	}

	// Check mempool
	_, isPending, err := r.L1Client.TransactionByHash(context.Background(), tx.Hash())
	if err != nil {
		if !utils.ErrStringMatch(err, ethereum.NotFound) {
			return nil, fmt.Errorf("query tx error: %w", err)
		}
		return &txStatus{state: txStatusMissing}, nil
	}

	if isPending {
		return &txStatus{state: txStatusPending}, nil
	}

	return &txStatus{state: txStatusMissing}, nil
}

func (r *Rollup) handlePendingTx(acc *Account, txRecord *types.TxRecord, tx *ethtypes.Transaction, method string) error {
	// Obsolete / doomed txs: cancel before timeout handling so we do not resubmit a tx that will revert.
	if constants.IsCommitLikeMethod(method) {
		batchIndex := utils.ParseParentBatchIndex(tx.Data()) + 1
		lastCommitted, err := r.Rollup.LastCommittedBatchIndex(nil)
		if err != nil {
			return fmt.Errorf("get last committed batch index error: %w", err)
		}

		if batchIndex <= lastCommitted.Uint64() {
			log.Info("Batch already committed by another submitter, trying to cancel transaction",
				"batch_index", batchIndex,
				"last_committed", lastCommitted.Uint64(),
				"tx_hash", tx.Hash().String())

			cancelTx, err := r.CancelTx(acc, tx)
			if err != nil {
				if errors.Is(err, ErrSignBackoff) {
					return err
				}
				log.Error("Failed to cancel commit batch transaction",
					"error", err,
					"tx", tx.Hash().Hex(),
					"nonce", tx.Nonce(),
					"gas", tx.Gas(),
					"gas_tip_cap", tx.GasTipCap().String(),
					"gas_fee_cap", tx.GasFeeCap().String(),
					"blob_fee_cap", tx.BlobGasFeeCap().String(),
					"batch_index", batchIndex,
					"last_committed", lastCommitted.Uint64())
				return fmt.Errorf("cancel commit batch transaction failed: %w", err)
			}

			log.Info("Successfully sent cancel transaction for commit batch",
				"old_tx", tx.Hash().Hex(),
				"new_tx", cancelTx.Hash().String(),
				"nonce", tx.Nonce())
			if err := acc.pendingTxs.Remove(tx.Hash()); err != nil {
				log.Error("failed to remove transaction", "hash", tx.Hash().String(), "error", err)
			}
			// CancelTx -> SendTx already adds the cancel tx to the pool
			return nil
		}
	} else if method == constants.MethodFinalizeBatch {
		batchIndex := utils.ParseFBatchIndex(tx.Data())
		lastFinalized, err := r.Rollup.LastFinalizedBatchIndex(nil)
		if err != nil {
			return fmt.Errorf("get last finalized batch index error: %w", err)
		}

		if batchIndex <= lastFinalized.Uint64() {
			log.Info("Batch already finalized by another submitter, trying to cancel transaction",
				"batch_index", batchIndex,
				"last_finalized", lastFinalized.Uint64(),
				"tx_hash", tx.Hash().String())

			cancelTx, err := r.CancelTx(acc, tx)
			if err != nil {
				if errors.Is(err, ErrSignBackoff) {
					return err
				}
				log.Error("Failed to cancel finalize batch transaction",
					"error", err,
					"tx", tx.Hash().Hex(),
					"nonce", tx.Nonce(),
					"gas", tx.Gas(),
					"gas_tip_cap", tx.GasTipCap().String(),
					"gas_fee_cap", tx.GasFeeCap().String(),
					"blob_fee_cap", tx.BlobGasFeeCap().String(),
					"batch_index", batchIndex,
					"last_finalized", lastFinalized.Uint64())
				return fmt.Errorf("cancel finalize batch transaction failed: %w", err)
			}

			log.Info("Successfully sent cancel transaction for finalize batch",
				"old_tx", tx.Hash().Hex(),
				"new_tx", cancelTx.Hash().String(),
				"nonce", tx.Nonce())
			if err := acc.pendingTxs.Remove(tx.Hash()); err != nil {
				log.Error("failed to remove transaction", "hash", tx.Hash().String(), "error", err)
			}
			// CancelTx -> SendTx already adds the cancel tx to the pool
			return nil
		}
	}

	if txRecord.SendTime+uint64(r.cfg.TxTimeout.Seconds()) < uint64(time.Now().Unix()) {
		log.Info("Transaction timed out",
			"tx", tx.Hash().Hex(),
			"nonce", tx.Nonce(),
			"method", method)
		return r.replaceTimedOutTx(acc, tx)
	}

	return nil
}

func (r *Rollup) replaceTimedOutTx(acc *Account, tx *ethtypes.Transaction) error {
	newTx, err := r.ReSubmitTx(acc, false, tx)
	if err != nil {
		if errors.Is(err, ErrSignBackoff) {
			return err
		}
		log.Error("Failed to resubmit transaction",
			"error", err,
			"tx", tx.Hash().Hex(),
			"nonce", tx.Nonce())
		return fmt.Errorf("resubmit tx error: %w", err)
	}

	log.Info("Successfully replaced transaction",
		"old_tx", tx.Hash().Hex(),
		"new_tx", newTx.Hash().String(),
		"nonce", tx.Nonce())

	if err := acc.pendingTxs.Remove(tx.Hash()); err != nil {
		log.Error("failed to remove transaction", "hash", tx.Hash().String(), "error", err)
	}
	// ReSubmitTx -> SendTx already adds newTx to the pool
	return nil
}

func (r *Rollup) handleMissingTx(acc *Account, txRecord *types.TxRecord, tx *ethtypes.Transaction, method string) error {
	acc.pendingTxs.IncQueryTimes(tx.Hash())

	// Mark transaction as unconfirmed since it's missing
	txRecord.Confirmed = false

	// Only resubmit after several retries
	if txRecord.QueryTimes >= 5 {
		return r.handleDiscardedTx(acc, txRecord, tx, method)
	}

	log.Info("Transaction not found in mempool or chain",
		"hash", tx.Hash().String(),
		"nonce", tx.Nonce(),
		"query_times", txRecord.QueryTimes)

	return nil
}

func (r *Rollup) handleDiscardedTx(acc *Account, txRecord *types.TxRecord, tx *ethtypes.Transaction, method string) error {
	log.Warn("Transaction discarded",
		"hash", tx.Hash().String(),
		"nonce", tx.Nonce(),
		"query_times", txRecord.QueryTimes)

	replacedTx, err := r.ReSubmitTx(acc, true, tx)
	estimateFailed := errors.Is(err, errCommitGasEstimate)
	if estimateFailed && utils.IsExecutionRevertErr(err) {
		replacedTx, err = r.recoverDiscardedCommit(acc, tx, err)
	}
	if err != nil {
		// A failed simulation is not a nonce rejection or a failed broadcast.
		if errors.Is(err, errCommitGasEstimate) {
			acc.pendingTxs.ResetQueryTimes(tx.Hash())
			return fmt.Errorf("resend discarded tx deferred: %w", err)
		}
		if errors.Is(err, ErrSignBackoff) {
			return err
		}
		if utils.ErrStringMatch(err, core.ErrNonceTooLow) {
			// The tx was probably confirmed in a reorg
			log.Info("Discarded transaction removed (nonce too low)",
				"hash", tx.Hash().String(),
				"nonce", tx.Nonce(),
				"method", method)
			if err = acc.pendingTxs.Remove(tx.Hash()); err != nil {
				log.Error("failed to remove transaction", "hash", tx.Hash().String(), "error", err)
			}
			return nil
		}
		if utils.IsNonceOccupiedErr(err) {
			return r.handleNonceOccupiedTx(acc, txRecord, tx, method, err)
		}
		if estimateFailed || isTransientResendErr(err) {
			// Neither a failed recovery nor a transient error should consume
			// the nonce with a transfer. Retry after another round of lookups.
			acc.pendingTxs.ResetQueryTimes(tx.Hash())
			return fmt.Errorf("resend discarded tx deferred: %w", err)
		}

		// If resubmit failed, try to replace it with a simple transfer transaction
		log.Warn("Resubmit failed, attempting to replace with simple transfer transaction",
			"hash", tx.Hash().String(),
			"nonce", tx.Nonce(),
			"error", err)

		replacedTx, err = r.createReplacementTransferTx(acc, tx)
		if err != nil {
			if utils.IsNonceOccupiedErr(err) {
				return r.handleNonceOccupiedTx(acc, txRecord, tx, method, err)
			}
			return fmt.Errorf("failed to create replacement transfer tx: %w", err)
		}
	}

	// Unchanged payload, gas and fees can produce the original hash. SendTx
	// has already refreshed that record, so removing it would untrack the nonce.
	if replacedTx.Hash() != tx.Hash() {
		if err = acc.pendingTxs.Remove(tx.Hash()); err != nil {
			log.Error("failed to remove transaction", "hash", tx.Hash().String(), "error", err)
		}
	}
	log.Info("Successfully resubmitted discarded transaction",
		"old_tx", tx.Hash().String(),
		"new_tx", replacedTx.Hash().String(),
		"nonce", replacedTx.Nonce())

	return nil
}

// A discarded commit can keep reverting after the chain moves in either
// direction. Cancel an obsolete batch, or fill a gap left by a rolled-back
// parent using the discarded nonce. A new nonce would queue behind the gap.
func (r *Rollup) recoverDiscardedCommit(acc *Account, tx *ethtypes.Transaction, estimateErr error) (*ethtypes.Transaction, error) {
	last, err := r.Rollup.LastCommittedBatchIndex(nil)
	if err != nil {
		return nil, fmt.Errorf("check discarded commit: %w", err)
	}
	index := utils.ParseParentBatchIndex(tx.Data()) + 1
	next := last.Uint64() + 1
	if index < next {
		return r.CancelTx(acc, tx)
	}
	if index == next || acc != r.rollupAcc {
		return nil, estimateErr
	}
	for _, record := range acc.pendingTxs.GetAll() {
		other := record.Tx
		if !constants.IsCommitLikeMethod(utils.ParseMethod(other, r.abi)) {
			continue
		}
		pending := utils.ParseParentBatchIndex(other.Data()) + 1
		if pending == next || (pending > next && other.Nonce() < tx.Nonce()) {
			return nil, estimateErr
		}
	}
	log.Info("Rebuilding discarded commit for a missing parent", "old_batch", index, "next_batch", next, "nonce", tx.Nonce())
	replacement, err := r.resubmitTxAtIndex(acc, true, tx, next)
	if err == nil {
		acc.pendingTxs.replacePindex(index, next)
	}
	return replacement, err
}

// isTransientResendErr reports whether a resend failed for a reason that does
// not depend on the tx itself and passes on its own: a sign service failure,
// the fee limit (market spike), L1 not producing blocks, a transport error,
// insufficient balance or a full tx pool. Replacing the tx with a transfer
// does not help in these cases.
func isTransientResendErr(err error) bool {
	if errors.Is(err, ErrExternalSign) ||
		errors.Is(err, utils.ErrExceedFeeLimit) ||
		errors.Is(err, ErrBlockNotGrowth) {
		return true
	}
	var netErr net.Error
	var httpErr rpc.HTTPError
	if errors.As(err, &netErr) || errors.As(err, &httpErr) ||
		errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) ||
		errors.Is(err, context.DeadlineExceeded) {
		return true
	}
	// Errors whose type was lost to string formatting on the way up.
	msg := strings.ToLower(err.Error())
	if strings.Contains(msg, "timeout") || strings.Contains(msg, "deadline exceeded") {
		return true
	}
	return utils.IsRpcErr(err) ||
		utils.ErrStringMatch(err, core.ErrInsufficientFunds) ||
		utils.ErrStringMatch(err, core.ErrTxPoolOverflow)
}

// handleNonceOccupiedTx handles a "discarded" tx whose resend was rejected
// because its nonce is still held in some node's pool (replacement underpriced,
// or the blob pool reserving the account). The lookup missed it, but it was
// not dropped, so it must not be replaced by a transfer: that either fails
// against the blob pool reservation, or cancels a healthy type-2 tx.
//
// The missing-query count is restarted so the resend is retried only after
// another round of lookups instead of on every loop tick, and the tx then goes
// through the pending-tx path, which cancels an obsolete commit/finalize or,
// once TxTimeout has passed since the last successful send, replaces it with
// the required fee bump.
func (r *Rollup) handleNonceOccupiedTx(acc *Account, txRecord *types.TxRecord, tx *ethtypes.Transaction, method string, sendErr error) error {
	acc.pendingTxs.ResetQueryTimes(tx.Hash())
	log.Warn("Discarded tx still occupies its nonce in the L1 pool, keep tracking it",
		"hash", tx.Hash().String(),
		"nonce", tx.Nonce(),
		"method", method,
		"error", sendErr)
	return r.handlePendingTx(acc, txRecord, tx, method)
}

// handleConfirmedTx handles a confirmed transaction.
// status and currentBlock must come from the same processSingleTx pass as getTxStatus / BlockNumber
// so a reorg between polls cannot leave receipt nil while we still treat the tx as confirmed-on-chain.
func (r *Rollup) handleConfirmedTx(acc *Account, txRecord *types.TxRecord, tx *ethtypes.Transaction, status *txStatus, currentBlock uint64) error {
	if status == nil || status.receipt == nil {
		return nil
	}

	confirmations := currentBlock - status.receipt.BlockNumber.Uint64()
	log.Info("Transaction confirmation status",
		"hash", tx.Hash().String(),
		"block_number", status.receipt.BlockNumber.Uint64(),
		"current_block", currentBlock,
		"confirmations", confirmations)

	method := utils.ParseMethod(tx, r.abi)
	if status.receipt.Status == ethtypes.ReceiptStatusFailed {
		if constants.IsCommitLikeMethod(method) {
			batchIndex := utils.ParseParentBatchIndex(tx.Data()) + 1
			lastCommitted, err := r.Rollup.LastCommittedBatchIndex(nil)
			if err != nil {
				return fmt.Errorf("get last committed batch index error: %w", err)
			}

			if batchIndex <= lastCommitted.Uint64() {
				// Another submitter has already committed this batch
				log.Warn("Batch commit transaction failed but batch is already committed by another submitter", "batch_index", batchIndex, "tx_hash", tx.Hash().String())
			} else {
				// Contract bug detected - batch is not committed by anyone else but our transaction failed
				log.Warn("Critical error: batch commit transaction failed and batch is not committed by anyone", "batch_index", batchIndex, "tx_hash", tx.Hash().String())
			}
		} else if method == constants.MethodFinalizeBatch {
			batchIndex := utils.ParseFBatchIndex(tx.Data())
			lastFinalized, err := r.Rollup.LastFinalizedBatchIndex(nil)
			if err != nil {
				return fmt.Errorf("get last finalized batch index error: %w", err)
			}

			if batchIndex <= lastFinalized.Uint64() {
				// Another submitter has already finalized this batch
				log.Warn("Batch finalize transaction failed but batch is already finalized by another submitter", "batch_index", batchIndex, "tx_hash", tx.Hash().String())
			} else {
				// Contract bug detected - batch is not finalized by anyone else but our transaction failed
				log.Warn("Critical error: batch finalize transaction failed and batch is not finalized by anyone", "batch_index", batchIndex, "tx_hash", tx.Hash().String())
			}
		}
	} else { // Transaction succeeded
		if constants.IsCommitLikeMethod(method) {
			batchIndex := utils.ParseParentBatchIndex(tx.Data()) + 1
			log.Info("Successfully committed batch", "method", method, "batch_index", batchIndex, "tx_hash", tx.Hash().String(), "block_number", status.receipt.BlockNumber.Uint64(), "gas_used", status.receipt.GasUsed, "confirm", confirmations)
		} else if method == constants.MethodFinalizeBatch {
			batchIndex := utils.ParseFBatchIndex(tx.Data())
			if batchIndex > 0 {
				if r.cfg.SealBatch {
					// Range-based cleanup: the finalize target can jump past batches
					// finalized by other submitters, which this node never deletes.
					// Deleting only batchIndex-1 would leave those behind and punch a
					// hole into the persisted indices, crashing the next restart load.
					if delErr := r.batchCache.DeleteUntil(batchIndex - 1); delErr != nil {
						r.metrics.IncBatchCleanupFailures()
						log.Error("failed to delete batches up to index", "batch_index", batchIndex-1, "tx_hash", tx.Hash().String(), "error", delErr)
					}
				} else {
					r.batchCacheLegacy.Delete(batchIndex - 1)
				}
			}
			log.Info("Successfully finalized batch", "batch_index", batchIndex, "tx_hash", tx.Hash().String(), "block_number", status.receipt.BlockNumber.Uint64(), "gas_used", status.receipt.GasUsed, "confirm", confirmations)
		}
	}

	acc.pendingTxs.MarkConfirmed(tx.Hash())
	return nil
}

func (r *Rollup) finalize() error {
	acc := r.finalizeAcc
	if err := r.ensureActiveSubmitter(acc); err != nil {
		return fmt.Errorf("skip finalize: %w", err)
	}
	// get last finalized
	lastFinalized, err := r.Rollup.LastFinalizedBatchIndex(nil)
	if err != nil {
		return fmt.Errorf("get last finalized error:%v", err)
	}
	// get last committed
	lastCommitted, err := r.Rollup.LastCommittedBatchIndex(nil)
	if err != nil {
		return fmt.Errorf("get last committed error:%v", err)
	}

	// Contract requires consecutive finalize (lastFinalized+1). Do not advance
	// from pfinalize: a dropped/failed finalize tx leaves pfinalize ahead and
	// would skip the next required batch (incorrect previous state root).
	target := new(big.Int).Add(lastFinalized, big.NewInt(1))

	if target.Cmp(lastCommitted) > 0 {
		log.Info("no need to finalize", "last_finalized", lastFinalized.Uint64(), "last_committed", lastCommitted.Uint64())
		return nil
	}

	if pf := acc.pendingTxs.GetPFinalize(); pf > lastFinalized.Uint64() {
		log.Warn("pfinalize ahead of lastFinalized, targeting lastFinalized+1",
			"pfinalize", pf,
			"last_finalized", lastFinalized,
			"finalize_index", target,
		)
	}

	if acc.pendingTxs.ExistedFinalizeIndex(target.Uint64()) {
		log.Info("finalize tx already pending", "batch_index", target)
		return nil
	}

	log.Info("finalize info",
		"last_finalized", lastFinalized,
		"last_committed", lastCommitted,
		"finalize_index", target,
	)

	// rollupBatch exists
	existed, err := r.Rollup.BatchExist(nil, target)
	if err != nil {
		log.Error("query rollupBatch exist", "err", err)
		return err
	}
	if !existed {
		log.Warn("finalized rollupBatch not existed")
		return nil
	}

	// inside challenge window
	inWindow, err := r.Rollup.BatchInsideChallengeWindow(nil, target)
	if err != nil {
		return fmt.Errorf("get rollupBatch inside challenge window error:%v", err)
	}
	if inWindow {
		log.Info("rollupBatch inside challenge window, wait")
		return nil
	}
	var headerBytes []byte
	if r.cfg.SealBatch {
		// get batch header
		rollupBatchHeader, exist := r.batchCache.GetSealedBatchHeader(target.Uint64())
		if !exist {
			log.Warn("get rollupBatch by index failed, rollupBatch not found",
				"batch_index", target.Uint64(),
			)
			return nil
		}
		if rollupBatchHeader == nil {
			log.Info("next rollupBatch is nil,wait rollupBatch header to finalize", "batch_index", target.Uint64())
			return nil
		}
		headerBytes = rollupBatchHeader.Bytes()
	} else {
		nextBatchIndex := target.Uint64() + 1
		nextBatch, exist := r.batchCacheLegacy.Get(nextBatchIndex)
		if !exist {
			log.Warn("get next rollupBatch by index failed, rollupBatch not found",
				"batch_index", nextBatchIndex,
			)
			return nil
		}
		headerBytes = []byte(nextBatch.ParentBatchHeader)
	}

	// calldata
	calldata, err := r.abi.Pack("finalizeBatch", headerBytes)
	if err != nil {
		return fmt.Errorf("pack finalizeBatch error:%v", err)
	}
	tip, feecap, _, _, err := r.GetGasTipAndCap()
	if err != nil {
		log.Error("get gas tip and cap error", "business", "finalize")
		return fmt.Errorf("get gas tip and cap error:%v", err)
	}

	gas, err := r.EstimateGas(acc.WalletAddr(), r.rollupAddr, calldata, feecap, tip, nil, nil)
	if err != nil {
		log.Warn("estimate finalize tx gas error",
			"error", err,
		)

		if r.cfg.RoughEstimateGas && !utils.IsExecutionRevertErr(err) {
			gas = r.RoughFinalizeGasEstimate()
			log.Info("rough estimate finalize gas", "gas", gas)
		} else {
			return fmt.Errorf("estimate finalize gas error:%v", err)
		}
	}

	// gas bump
	gas = r.BumpGas(gas)

	nonce, err := acc.getNextNonce(r.L1Client)
	if err != nil {
		return fmt.Errorf("failed to get next nonce: %w", err)
	}

	tx := ethtypes.NewTx(&ethtypes.DynamicFeeTx{
		ChainID:   r.chainId,
		Nonce:     nonce,
		GasTipCap: tip,
		GasFeeCap: feecap,
		Gas:       gas,
		To:        &r.rollupAddr,
		Data:      calldata,
	})

	if uint64(tx.Size()) > txMaxSize {
		return core.ErrOversizedData
	}

	if err := r.preSendCheck(tx); err != nil {
		return fmt.Errorf("pre-send check: %w", err)
	}
	signedTx, err := acc.Sign(tx)
	if err != nil {
		return fmt.Errorf("sign tx error:%w", err)
	}

	log.Info("finalize tx info",
		"batch_index", target,
		"last_committed", lastCommitted,
		"last_finalized", lastFinalized,
		"hash", signedTx.Hash().String(),
		"type", signedTx.Type(),
		"nonce", signedTx.Nonce(),
		"gas", signedTx.Gas(),
		"tip", signedTx.GasTipCap().String(),
		"fee_cap", signedTx.GasFeeCap().String(),
		"size", signedTx.Size(),
	)

	err = r.SendTx(acc, signedTx)
	if err != nil {
		log.Error("send finalize tx to mempool", "error", err.Error())
		if utils.ErrStringMatch(err, core.ErrNonceTooLow) {
			// adjust nonce
			n1, _, err := utils.ParseNonce(err.Error())
			if err != nil {
				return fmt.Errorf("parse nonce err: %w", err)
			}
			acc.pendingTxs.SetNonce(n1 - 1)
			log.Info("update pnonce", "nonce", n1-1)
		}
		return fmt.Errorf("send tx error:%v", err.Error())
	} else {
		log.Info("finalize tx sent")

		acc.pendingTxs.SetNonce(signedTx.Nonce())
		acc.pendingTxs.SetPFinalize(target.Uint64())
		// SendTx already adds signedTx to the pending pool
	}
	return nil
}

func (r *Rollup) rollup() error {
	acc := r.rollupAcc
	if err := r.ensureActiveSubmitter(acc); err != nil {
		return fmt.Errorf("skip rollup: %w", err)
	}
	if pendingN := acc.pendingTxs.Len(); pendingN > int(r.cfg.MaxTxsInPendingPool) {
		log.Info("Pending pool full",
			"current_size", pendingN,
			"max_size", r.cfg.MaxTxsInPendingPool)
		return nil
	}

	var batchIndex uint64

	cindexBig, err := r.Rollup.LastCommittedBatchIndex(nil)
	if err != nil {
		return fmt.Errorf("get last committed rpcRollupBatch index error:%v", err)
	}
	cindex := cindexBig.Uint64()
	batchIndex = cindex + 1
	pendingN := acc.pendingTxs.Len()
	pidx := acc.pendingTxs.GetPindex()
	if pendingN != 0 && pidx != 0 {
		batchIndex = max(cindex, pidx) + 1
	}

	log.Debug("Batch status",
		"last_committed", cindex,
		"next_batch", batchIndex,
		"current_processing", pidx)

	if acc.pendingTxs.ExistedIndex(batchIndex) {
		log.Debug("Batch already committed",
			"batch_index", batchIndex)
		return nil
	}
	var rpcRollupBatch *eth.RPCRollupBatch
	exist := true
	if r.cfg.SealBatch {
		rpcRollupBatch, err = r.batchCache.Get(batchIndex)
	} else {
		rpcRollupBatch, exist = r.batchCacheLegacy.Get(batchIndex)
	}
	if err != nil || !exist || rpcRollupBatch == nil {
		log.Info("Batch not found in cache",
			"batch_index", batchIndex)
		return nil
	}

	storedBlobHash, err := r.Rollup.BatchBlobVersionedHashes(nil, big.NewInt(int64(batchIndex)))
	if err != nil {
		return fmt.Errorf("get batch blob versioned hash: %w", err)
	}
	useCommitState := storedBlobHash != [32]byte{}
	if useCommitState {
		if err := r.validateStoredBlobAgainstSealedHeader(storedBlobHash, batchIndex); err != nil {
			return err
		}
		log.Info("Using commitState (L1 stored blob hash matches sealed header)",
			"batch_index", batchIndex,
			"stored_blob_hash", common.Hash(storedBlobHash).Hex())
	}

	// tip and cap
	tip, gasFeeCap, blobFee, head, err := r.GetGasTipAndCap()
	if err != nil {
		return fmt.Errorf("get gas tip and cap error:%v", err)
	}

	calldata, hashes, err := r.packCommit(rpcRollupBatch, useCommitState)
	if err != nil {
		return fmt.Errorf("pack calldata error: %w", err)
	}
	gas, err := r.estimateCommitGas(acc.WalletAddr(), r.rollupAddr, calldata, gasFeeCap, tip, hashes, blobFee)
	if err != nil {
		log.Warn("Estimate gas failed", "batch_index", batchIndex, "error", err)
		// Use estimation based on L1 message count. A revert is never guessed
		// around: the tx would be mined only to fail, burning the blob fee.
		if r.cfg.RoughEstimateGas && !utils.IsExecutionRevertErr(err) {
			msgcnt := uint64(rpcRollupBatch.NumL1Messages)
			gas = r.BumpGas(r.RoughRollupGasEstimate(msgcnt))
			log.Info("Using rough gas estimation",
				"batch_index", batchIndex,
				"gas_limit", gas,
				"l1_messages", msgcnt)
		} else {
			return nil
		}
	}

	// Get next nonce
	nonce, err := acc.getNextNonce(r.L1Client)
	if err != nil {
		return fmt.Errorf("failed to get next nonce: %w", err)
	}

	// Create and sign transaction (commitState is always type-2, never blob)
	var tx *ethtypes.Transaction
	if useCommitState {
		tx, err = r.createDynamicFeeTx(nonce, gas, tip, gasFeeCap, calldata)
	} else {
		tx, err = r.createRollupTx(rpcRollupBatch, nonce, gas, tip, gasFeeCap, blobFee, calldata, head)
	}
	if err != nil {
		return fmt.Errorf("failed to create rollup tx: %w", err)
	}

	if err := r.preSendCheck(tx); err != nil {
		return fmt.Errorf("pre-send check: %w", err)
	}
	signedTx, err := acc.Sign(tx)
	if err != nil {
		return fmt.Errorf("failed to sign tx: %w", err)
	}

	// Log transaction details before sending
	r.logTxInfo(signedTx, batchIndex)

	// Send transaction
	if err = r.SendTx(acc, signedTx); err != nil {
		return fmt.Errorf("failed to send tx: %w", err)
	}

	// Update pending state
	acc.pendingTxs.SetPindex(batchIndex)
	acc.pendingTxs.SetNonce(tx.Nonce())
	// SendTx already adds signedTx to the pending pool

	return nil
}

// packCommit selects the calldata and the blob hashes visible to blobhash(i)
// for both a new submission and a rebuild from the batch cache.
func (r *Rollup) packCommit(batch *eth.RPCRollupBatch, useCommitState bool) ([]byte, []common.Hash, error) {
	method := constants.MethodCommitBatch
	var hashes []common.Hash
	if useCommitState {
		method = constants.MethodCommitState
	} else if len(batch.Sidecar.Blobs) > 0 {
		hashes = blob.BlobHashes(batch.Sidecar.Blobs, batch.Sidecar.Commitments)
	}
	data, err := r.abi.Pack(method, bindings.IRollupBatchDataInput{
		Version:           uint8(batch.Version),
		ParentBatchHeader: batch.ParentBatchHeader,
		LastBlockNumber:   batch.LastBlockNumber,
		NumL1Messages:     batch.NumL1Messages,
		PrevStateRoot:     batch.PrevStateRoot,
		PostStateRoot:     batch.PostStateRoot,
		WithdrawalRoot:    batch.WithdrawRoot,
	})
	return data, hashes, err
}

var errCommitGasEstimate = errors.New("estimate commit gas")

// A reorg or upgrade can turn a cheap overwrite into a cold ring write.
// Estimate each commit with its actual selector and fees, then buffer once.
func (r *Rollup) estimateCommitGas(from, to common.Address, data []byte, feeCap, tip *big.Int, hashes []common.Hash, blobFeeCap *big.Int) (uint64, error) {
	if len(hashes) == 0 {
		blobFeeCap = nil
	}
	gas, err := r.EstimateGas(from, to, data, feeCap, tip, hashes, blobFeeCap)
	if err != nil {
		return 0, fmt.Errorf("%w: %w", errCommitGasEstimate, err)
	}
	return r.BumpGas(gas), nil
}

func (r *Rollup) createRollupTx(batch *eth.RPCRollupBatch, nonce, gas uint64, tip, gasFeeCap, blobFee *big.Int, calldata []byte, head *ethtypes.Header) (*ethtypes.Transaction, error) {
	if len(batch.Sidecar.Blobs) > 0 {
		return r.createBlobTx(batch, nonce, gas, tip, gasFeeCap, blobFee, calldata, head)
	}
	return r.createDynamicFeeTx(nonce, gas, tip, gasFeeCap, calldata)
}

func (r *Rollup) createBlobTx(rpcBatch *eth.RPCRollupBatch, nonce, gas uint64, tip, gasFeeCap, blobFee *big.Int, calldata []byte, head *ethtypes.Header) (*ethtypes.Transaction, error) {
	versionedHashes := blob.BlobHashes(rpcBatch.Sidecar.Blobs, rpcBatch.Sidecar.Commitments)
	sidecar := &ethtypes.BlobTxSidecar{
		Blobs:       rpcBatch.Sidecar.Blobs,
		Commitments: rpcBatch.Sidecar.Commitments,
	}
	switch blob.DetermineBlobVersion(head, r.chainId.Uint64()) {
	case ethtypes.BlobSidecarVersion0:
		sidecar.Version = ethtypes.BlobSidecarVersion0
		proof, err := blob.MakeBlobProof(sidecar.Blobs, sidecar.Commitments)
		if err != nil {
			return nil, fmt.Errorf("gen blob proof failed %v", err)
		}
		sidecar.Proofs = proof
	case ethtypes.BlobSidecarVersion1:
		sidecar.Version = ethtypes.BlobSidecarVersion1
		proof, err := blob.MakeCellProof(sidecar.Blobs)
		if err != nil {
			return nil, fmt.Errorf("gen cell proof failed %v", err)
		}
		sidecar.Proofs = proof
	default:
		return nil, fmt.Errorf("unsupported blob version")
	}

	return ethtypes.NewTx(&ethtypes.BlobTx{
		ChainID:    uint256.MustFromBig(r.chainId),
		Nonce:      nonce,
		GasTipCap:  uint256.MustFromBig(tip),
		GasFeeCap:  uint256.MustFromBig(gasFeeCap),
		Gas:        gas,
		To:         r.rollupAddr,
		Data:       calldata,
		BlobFeeCap: uint256.MustFromBig(blobFee),
		BlobHashes: versionedHashes,
		Sidecar:    sidecar,
	}), nil
}

func (r *Rollup) createDynamicFeeTx(nonce, gas uint64, tip, gasFeeCap *big.Int, calldata []byte) (*ethtypes.Transaction, error) {
	return ethtypes.NewTx(&ethtypes.DynamicFeeTx{
		ChainID:   r.chainId,
		Nonce:     nonce,
		GasTipCap: tip,
		GasFeeCap: gasFeeCap,
		Gas:       gas,
		To:        &r.rollupAddr,
		Data:      calldata,
	}), nil
}

// validateStoredBlobAgainstSealedHeader requires L1 stored blob hash to match the sealed
// header blob field (offset 57). Sealed headers always carry a non-zero semantic value
// (e.g. EmptyVersionedHash); callers must not skip validation when the field decodes to zero.
func (r *Rollup) validateStoredBlobAgainstSealedHeader(stored [32]byte, batchIndex uint64) error {
	if stored == ([32]byte{}) {
		return nil
	}
	if !r.cfg.SealBatch || r.batchCache == nil {
		return nil
	}
	header, ok := r.batchCache.GetSealedBatchHeader(batchIndex)
	if !ok || header == nil {
		return fmt.Errorf("commitState: sealed batch header %d not in cache", batchIndex)
	}
	headerBlob, err := header.BlobCommitHash()
	if err != nil {
		return fmt.Errorf("commitState: batch %d header blob field: %w", batchIndex, err)
	}
	if common.Hash(stored) != headerBlob {
		return fmt.Errorf(
			"commitState: L1 stored blob hash %s != sealed header %s (batch %d)",
			common.Hash(stored).Hex(), headerBlob.Hex(), batchIndex,
		)
	}
	return nil
}

// tryRebuildRollupCommitTx aligns an in-flight commit-like tx with L1 blob-hash state:
//   - stored blob versioned hash set  -> must use commitState (no blob), upgrading commitBatch / blob txs
//   - stored hash cleared              -> must use commitBatch (+ blob sidecar when present), downgrading stale commitState
//
// A changed batch index always requires fresh calldata and sidecar data.
// A nil transaction without an error means the original payload can be reused.
func (r *Rollup) tryRebuildRollupCommitTx(
	from common.Address,
	tx *ethtypes.Transaction,
	batchIndex uint64,
	tip, gasFeeCap, blobFeeCap *big.Int,
	head *ethtypes.Header,
) (*ethtypes.Transaction, error) {
	method := utils.ParseMethod(tx, r.abi)
	stored, err := r.Rollup.BatchBlobVersionedHashes(nil, new(big.Int).SetUint64(batchIndex))
	if err != nil {
		return nil, err
	}
	if err := r.validateStoredBlobAgainstSealedHeader(stored, batchIndex); err != nil {
		return nil, err
	}
	useCommitState := stored != ([32]byte{})
	if batchIndex == utils.ParseParentBatchIndex(tx.Data())+1 {
		if useCommitState && method == constants.MethodCommitState && tx.Type() == ethtypes.DynamicFeeTxType {
			return nil, nil
		}
		// A blob commitBatch recovered from the journal has lost its sidecar
		// (the JSON decoder does not restore it), so it cannot be resent as is
		// and must be rebuilt from the batch cache.
		missingSidecar := tx.Type() == ethtypes.BlobTxType && tx.BlobTxSidecar() == nil
		if !useCommitState && method == constants.MethodCommitBatch && !missingSidecar {
			return nil, nil
		}
	}

	var rpcRollupBatch *eth.RPCRollupBatch
	exist := true
	if r.cfg.SealBatch {
		rpcRollupBatch, err = r.batchCache.Get(batchIndex)
	} else {
		rpcRollupBatch, exist = r.batchCacheLegacy.Get(batchIndex)
	}
	if err != nil || !exist || rpcRollupBatch == nil {
		return nil, fmt.Errorf("cannot rebuild rollup commit tx: batch %d not in cache (err=%v)", batchIndex, err)
	}
	if !useCommitState && head == nil {
		return nil, fmt.Errorf("cannot rebuild commitBatch: nil L1 head")
	}
	calldata, hashes, err := r.packCommit(rpcRollupBatch, useCommitState)
	if err != nil {
		return nil, err
	}
	gas, err := r.estimateCommitGas(from, r.rollupAddr, calldata, gasFeeCap, tip, hashes, blobFeeCap)
	if err != nil {
		return nil, err
	}
	var newTx *ethtypes.Transaction
	if useCommitState {
		newTx, err = r.createDynamicFeeTx(tx.Nonce(), gas, tip, gasFeeCap, calldata)
	} else {
		newTx, err = r.createRollupTx(rpcRollupBatch, tx.Nonce(), gas, tip, gasFeeCap, blobFeeCap, calldata, head)
	}
	if err != nil {
		return nil, err
	}
	log.Info("Rebuilt pending rollup tx",
		"batch_index", batchIndex,
		"old_tx_type", tx.Type(),
		"old_method", method,
		"new_method", utils.ParseMethod(newTx, r.abi))
	return newTx, nil
}

func (r *Rollup) logTxInfo(tx *ethtypes.Transaction, batchIndex uint64) {
	log.Info("Rollup transaction created",
		"batch_index", batchIndex,
		"hash", tx.Hash().String(),
		"type", tx.Type(),
		"nonce", tx.Nonce(),
		"gas", tx.Gas(),
		"tip", tx.GasTipCap().String(),
		"fee_cap", tx.GasFeeCap().String(),
		"blob_fee_cap", tx.BlobGasFeeCap(),
		"blob_gas", tx.BlobGas(),
		"size", tx.Size(),
		"blob_count", len(tx.BlobHashes()),
	)
}

func (r *Rollup) GetGasTipAndCap() (*big.Int, *big.Int, *big.Int, *ethtypes.Header, error) {
	head, err := r.L1Client.HeaderByNumber(context.Background(), nil)
	if err != nil {
		return nil, nil, nil, nil, err
	}
	if head.BaseFee != nil {
		log.Info("market fee info", "feecap", head.BaseFee)
		if r.cfg.MaxBaseFee > 0 && head.BaseFee.Cmp(big.NewInt(int64(r.cfg.MaxBaseFee))) > 0 {
			return nil, nil, nil, nil, fmt.Errorf("base fee is too high, base fee %v exceeds max %v", head.BaseFee, r.cfg.MaxBaseFee)
		}
	}

	tip, err := r.L1Client.SuggestGasTipCap(context.Background())
	if err != nil {
		return nil, nil, nil, nil, err
	}
	log.Info("market fee info", "tip", tip)

	if r.cfg.TipFeeBump > 0 {
		tip = new(big.Int).Mul(tip, big.NewInt(int64(r.cfg.TipFeeBump)))
		tip = new(big.Int).Div(tip, big.NewInt(100))
	}
	if r.cfg.MaxTip > 0 && tip.Cmp(big.NewInt(int64(r.cfg.MaxTip))) > 0 {
		return nil, nil, nil, nil, fmt.Errorf("tip is too high, tip %v exceeds max %v", tip, r.cfg.MaxTip)
	}

	var gasFeeCap *big.Int
	if head.BaseFee != nil {
		gasFeeCap = new(big.Int).Add(
			tip,
			new(big.Int).Mul(head.BaseFee, big.NewInt(2)),
		)
	} else {
		gasFeeCap = new(big.Int).Set(tip)
	}

	// calc blob fee cap
	var blobFee *big.Int
	if head.ExcessBlobGas != nil {
		log.Info("market blob fee info", "excess blob gas", *head.ExcessBlobGas)
		blobConfig, exist := blob.ChainConfigMap[r.chainId.Uint64()]
		if !exist {
			blobConfig = blob.DefaultBlobConfig
		}
		blobFeeDenominator := blob.GetBlobFeeDenominator(blobConfig, head.Time)
		blobFee = eip4844.CalcBlobFee(*head.ExcessBlobGas, blobFeeDenominator.Uint64())
		// Set to 3x to handle blob market congestion
		blobFee = new(big.Int).Mul(blobFee, big.NewInt(3))
	}

	log.Info("fee info after bump",
		"tip", tip,
		"feecap", gasFeeCap,
		"blobfee", blobFee,
	)

	return tip, gasFeeCap, blobFee, head, nil
}

// PreCheck is run before the submitter to check whether the submitter can be started
func (r *Rollup) PreCheck() error {
	for _, acc := range r.accounts() {
		if err := r.ensureActiveSubmitter(acc); err != nil {
			return err
		}
	}
	return nil
}

// ensureActiveSubmitter reports whether acc's wallet is an active
// submitter right now. commitBatch / commitState / finalizeBatch all carry
// onlyActiveSubmitter, so submitting while inactive mines a reverting tx; for a
// blob tx the blob fee is charged even on revert. A submitter can be removed,
// slashed, priced out by a raised minimum stake, or start withdrawing at any
// point after startup, so every submitting loop must re-check instead of
// trusting the one-shot startup result. Callers must treat an RPC error here as
// "do not submit" rather than assuming the wallet is still eligible.
func (r *Rollup) ensureActiveSubmitter(acc *Account) error {
	isActive, err := r.Submitter.IsActive(nil, acc.WalletAddr())
	if err != nil {
		return fmt.Errorf("check Submitter activity: %w", err)
	}
	if !isActive {
		return fmt.Errorf("wallet %s (%s) is not an active submitter", acc.WalletAddr(), acc.name)
	}
	return nil
}

func GetRollupBatchByIndex(index uint64, clients []iface.L2Client) (*eth.RPCRollupBatch, error) {
	if len(clients) < 1 {
		return nil, fmt.Errorf("no client to query")
	}
	for _, client := range clients {
		batch, err := client.GetRollupBatchByIndex(context.Background(), index)
		if err != nil {
			log.Warn("failed to get batch", "error", err)
			continue
		}
		if batch != nil {
			return batch, nil
		}
	}

	return nil, nil
}

func UpdateGasLimit(tx *ethtypes.Transaction) (*ethtypes.Transaction, error) {
	// add buffer to gas limit (*1.2)
	newGasLimit := tx.Gas() * 12 / 10

	var newTx *ethtypes.Transaction
	if tx.Type() == ethtypes.LegacyTxType {

		newTx = ethtypes.NewTx(&ethtypes.LegacyTx{
			Nonce:    tx.Nonce(),
			GasPrice: new(big.Int).Set(tx.GasPrice()),
			Gas:      newGasLimit,
			To:       tx.To(),
			Value:    tx.Value(),
			Data:     tx.Data(),
		})
	} else if tx.Type() == ethtypes.DynamicFeeTxType {
		newTx = ethtypes.NewTx(&ethtypes.DynamicFeeTx{
			ChainID:   tx.ChainId(),
			Nonce:     tx.Nonce(),
			GasTipCap: new(big.Int).Set(tx.GasTipCap()),
			GasFeeCap: new(big.Int).Set(tx.GasFeeCap()),
			Gas:       newGasLimit,
			To:        tx.To(),
			Value:     tx.Value(),
			Data:      tx.Data(),
		})
	} else if tx.Type() == ethtypes.BlobTxType {
		newTx = ethtypes.NewTx(&ethtypes.BlobTx{
			ChainID:    uint256.MustFromBig(tx.ChainId()),
			Nonce:      tx.Nonce(),
			GasTipCap:  uint256.MustFromBig(tx.GasTipCap()),
			GasFeeCap:  uint256.MustFromBig(tx.GasFeeCap()),
			Gas:        newGasLimit,
			To:         *tx.To(),
			Value:      uint256.MustFromBig(tx.Value()),
			Data:       tx.Data(),
			BlobFeeCap: uint256.MustFromBig(tx.BlobGasFeeCap()),
			BlobHashes: tx.BlobHashes(),
			Sidecar:    tx.BlobTxSidecar(),
		})

	} else {
		return nil, fmt.Errorf("unknown tx type:%v", tx.Type())
	}
	return newTx, nil
}

// SendTx tracks the transaction in the pending pool, then broadcasts it to L1.
// Tracking runs before send so a broadcast failure never leaves an untracked in-flight nonce.
// If send fails, the tracking is reverted: a new hash is removed from the pool and journal,
// while a resend with the same hash as an already-tracked tx restores the original record,
// so the original in-flight tx stays tracked.
func (r *Rollup) SendTx(acc *Account, tx *ethtypes.Transaction) error {
	if tx == nil {
		return errors.New("nil tx")
	}
	// Callers already ran preSendCheck before signing; repeated here as a
	// last guard (sendTx re-checks the fee limit).
	if err := r.checkBlockGrowth(); err != nil {
		return err
	}

	var undo func() error
	if acc.pendingTxs != nil {
		var err error
		if undo, err = acc.pendingTxs.Track(tx); err != nil {
			return fmt.Errorf("track tx before send: %w", err)
		}
	}

	if err := sendTx(r.L1Client, r.cfg.TxFeeLimit, tx); err != nil {
		if undo != nil {
			if undoErr := undo(); undoErr != nil {
				log.Error("failed to revert tx tracking after send failure",
					"hash", tx.Hash().String(), "send_err", err, "revert_err", undoErr)
			}
		}
		return err
	}

	return nil
}

// ErrBlockNotGrowth is returned when L1 has not produced a block within the
// configured threshold, so no tx is sent.
var ErrBlockNotGrowth = errors.New("block not growth")

func (r *Rollup) checkBlockGrowth() error {
	if r.bm != nil && !r.bm.IsGrowth() {
		return fmt.Errorf("%w in %d blocks time", ErrBlockNotGrowth, r.cfg.BlockNotIncreasedThreshold)
	}
	return nil
}

// preSendCheck runs the local checks that would make SendTx reject tx. They
// only read unsigned fields, so every caller runs it before Sign: a tx that
// is rejected locally must not cost an external sign request (a successful
// sign also resets the sign backoff, so it would be retried every tick).
func (r *Rollup) preSendCheck(tx *ethtypes.Transaction) error {
	if err := r.checkBlockGrowth(); err != nil {
		return err
	}
	return checkFeeLimit(r.cfg.TxFeeLimit, tx)
}

// checkFeeLimit rejects tx when its max fee (execution + blob) exceeds
// txFeeLimit; 0 disables the check.
func checkFeeLimit(txFeeLimit uint64, tx *ethtypes.Transaction) error {
	if txFeeLimit == 0 {
		return nil
	}
	// big.Int: a uint64 product wraps for fees above ~18 ETH and would pass.
	fee := new(big.Int).Mul(tx.GasPrice(), new(big.Int).SetUint64(tx.Gas()))
	if tx.Type() == ethtypes.BlobTxType {
		blobFee := new(big.Int).Mul(tx.BlobGasFeeCap(), new(big.Int).SetUint64(tx.BlobGas()))
		fee.Add(fee, blobFee)
	}
	if fee.Cmp(new(big.Int).SetUint64(txFeeLimit)) > 0 {
		return fmt.Errorf("%w:limit=%v,but got=%v", utils.ErrExceedFeeLimit, txFeeLimit, fee)
	}
	return nil
}

// send tx to l1 with business logic check
func sendTx(client iface.Client, txFeeLimit uint64, tx *ethtypes.Transaction) error {
	if err := checkFeeLimit(txFeeLimit, tx); err != nil {
		return err
	}
	return client.SendTransaction(context.Background(), tx)
}

func (r *Rollup) ReSubmitTx(acc *Account, resend bool, tx *ethtypes.Transaction) (*ethtypes.Transaction, error) {
	if tx == nil {
		return nil, errors.New("nil tx")
	}
	var batchIndex uint64
	if constants.IsCommitLikeMethod(utils.ParseMethod(tx, r.abi)) {
		batchIndex = utils.ParseParentBatchIndex(tx.Data()) + 1
	}
	return r.resubmitTxAtIndex(acc, resend, tx, batchIndex)
}

// batchIndex is the commit to send at tx.Nonce(), or zero for non-commit transactions.
func (r *Rollup) resubmitTxAtIndex(acc *Account, resend bool, tx *ethtypes.Transaction, batchIndex uint64) (*ethtypes.Transaction, error) {
	method := "replaced tx"
	if resend {
		method = "resubmitted tx"
	}

	// replaced tx info
	log.Info(method,
		"hash", tx.Hash().String(),
		"gas_fee_cap", tx.GasFeeCap().String(),
		"gas_tip", tx.GasTipCap().String(),
		"blob_fee_cap", tx.BlobGasFeeCap().String(),
		"gas", tx.Gas(),
		"nonce", tx.Nonce(),
	)

	tip, gasFeeCap, blobFeeCap, head, err := r.GetGasTipAndCap()
	if err != nil {
		return nil, fmt.Errorf("get gas tip and cap error:%w", err)
	}
	if !resend {
		// bump tip & feeCap
		bumpedFeeCap := calcThresholdValue(tx.GasFeeCap(), tx.Type() == ethtypes.BlobTxType)
		bumpedTip := calcThresholdValue(tx.GasTipCap(), tx.Type() == ethtypes.BlobTxType)

		// if bumpedTip > tip
		if bumpedTip.Cmp(tip) > 0 {
			tip = bumpedTip
		}

		if bumpedFeeCap.Cmp(gasFeeCap) > 0 {
			gasFeeCap = bumpedFeeCap
		}

		if tx.Type() == ethtypes.BlobTxType {
			bumpedBlobFeeCap := calcThresholdValue(tx.BlobGasFeeCap(), tx.Type() == ethtypes.BlobTxType)
			if bumpedBlobFeeCap.Cmp(blobFeeCap) > 0 {
				blobFeeCap = bumpedBlobFeeCap
			}
		} else if blobFeeCap != nil && utils.ParseMethod(tx, r.abi) == constants.MethodCommitState {
			// A rebuild as a blob commitBatch needs the replacement cap during
			// estimation too. A type-2 commitState never uses this cap.
			blobFeeCap = calcThresholdValue(blobFeeCap, true)
		}

		if r.cfg.MinTip > 0 && tip.Cmp(big.NewInt(int64(r.cfg.MinTip))) < 0 {
			log.Info("replace tip is too low, update tip to min tip ", "tip", tip, "min_tip", r.cfg.MinTip)
			tip = big.NewInt(int64(r.cfg.MinTip))
			var recalculatedFeecap *big.Int
			if head.BaseFee != nil {
				recalculatedFeecap = new(big.Int).Add(
					tip,
					new(big.Int).Mul(head.BaseFee, big.NewInt(2)),
				)
			} else {
				recalculatedFeecap = new(big.Int).Set(tip)
			}
			if recalculatedFeecap.Cmp(gasFeeCap) > 0 {
				gasFeeCap = recalculatedFeecap
			}
		}
	}

	var newTx *ethtypes.Transaction
	if batchIndex != 0 {
		newTx, err = r.tryRebuildRollupCommitTx(acc.WalletAddr(), tx, batchIndex, tip, gasFeeCap, blobFeeCap, head)
		if err != nil {
			return nil, err
		}
	}
	if newTx == nil {
		gas := tx.Gas()
		if batchIndex != 0 {
			gas, err = r.estimateCommitGas(acc.WalletAddr(), *tx.To(), tx.Data(), gasFeeCap, tip, tx.BlobHashes(), blobFeeCap)
			if err != nil {
				return nil, err
			}
		}
		switch tx.Type() {
		case ethtypes.DynamicFeeTxType:
			newTx = ethtypes.NewTx(&ethtypes.DynamicFeeTx{
				ChainID:   tx.ChainId(),
				To:        tx.To(),
				Nonce:     tx.Nonce(),
				GasFeeCap: gasFeeCap,
				GasTipCap: tip,
				Gas:       gas,
				Value:     tx.Value(),
				Data:      tx.Data(),
			})
		case ethtypes.BlobTxType:
			sidecar := tx.BlobTxSidecar()
			version := blob.DetermineBlobVersion(head, r.chainId.Uint64())
			if sidecar == nil {
				// Recovered from the journal, which drops the sidecar. A commit
				// was rebuilt above; the only other blob tx is a cancel, whose
				// single empty blob can be regenerated. L1 rejects a blob tx
				// without sidecar, so never sign one.
				sidecar, err = rebuildEmptyBlobSidecar(tx, version)
				if err != nil {
					return nil, err
				}
			}
			if sidecar.Version == ethtypes.BlobSidecarVersion0 && version == ethtypes.BlobSidecarVersion1 {
				err = blob.BlobSidecarVersionToV1(sidecar)
				if err != nil {
					return nil, err
				}
			}

			newTx = ethtypes.NewTx(&ethtypes.BlobTx{
				ChainID:    uint256.MustFromBig(tx.ChainId()),
				Nonce:      tx.Nonce(),
				GasTipCap:  uint256.MustFromBig(tip),
				GasFeeCap:  uint256.MustFromBig(gasFeeCap),
				Gas:        gas,
				To:         *tx.To(),
				Value:      uint256.MustFromBig(tx.Value()),
				Data:       tx.Data(),
				BlobFeeCap: uint256.MustFromBig(blobFeeCap),
				BlobHashes: tx.BlobHashes(),
				Sidecar:    sidecar,
			})

		default:
			return nil, fmt.Errorf("replace unknown tx type:%v", tx.Type())

		}
	}

	// weiToGwei converts wei value to gwei string representation
	weiToGwei := func(wei *big.Int) string {
		if wei == nil {
			return "0"
		}
		gwei := new(big.Float).Quo(
			new(big.Float).SetInt(wei),
			new(big.Float).SetInt64(1e9),
		)
		return gwei.Text('f', 6)
	}

	log.Info("new tx info",
		"tx_type", newTx.Type(),
		"gas", newTx.Gas(),
		"gas_tip_gwei", weiToGwei(tip),
		"gas_fee_cap_gwei", weiToGwei(gasFeeCap),
		"blob_fee_cap_gwei", weiToGwei(newTx.BlobGasFeeCap()),
	)
	if err = r.preSendCheck(newTx); err != nil {
		return nil, fmt.Errorf("pre-send check: %w", err)
	}
	// sign tx
	newTx, err = acc.Sign(newTx)
	if err != nil {
		return nil, fmt.Errorf("sign tx error:%w", err)
	}
	// send tx
	err = r.SendTx(acc, newTx)
	if err != nil {
		return nil, fmt.Errorf("send tx error:%w", err)
	}

	return newTx, nil
}

func (r *Rollup) EstimateGas(
	from, to common.Address,
	data []byte,
	feecap *big.Int,
	tip *big.Int,
	blobHashes []common.Hash,
	blobGasFeeCap *big.Int,
) (uint64, error) {

	gas, err := r.L1Client.EstimateGas(context.Background(), ethereum.CallMsg{
		From:          from,
		To:            &to,
		GasFeeCap:     feecap,
		GasTipCap:     tip,
		Data:          data,
		BlobHashes:    blobHashes,
		BlobGasFeeCap: blobGasFeeCap,
	})
	if err != nil {
		return 0, fmt.Errorf("call estimate gas error: %w", err)
	}
	return gas, nil
}

func (r *Rollup) BumpGas(origin uint64) uint64 {
	if r.cfg.GasLimitBuffer != 0 {
		return origin * (100 + r.cfg.GasLimitBuffer) / 100
	} else {
		return origin
	}
}

func (r *Rollup) RoughRollupGasEstimate(msgcnt uint64) uint64 {
	return max(r.cfg.RollupTxGasBase, constants.MinRollupTxGasBase) + msgcnt*r.cfg.RollupTxGasPerL1Msg
}

func (r *Rollup) RoughFinalizeGasEstimate() uint64 {
	return 500_000
}

func (r *Rollup) InitFeeMetricsSum() error {
	// try to init rollupFeeSum & finalizeFeeSum
	// read rollupFeeSum
	rollupFeeSum, err := r.ldb.GetFloat(rollupSumKey)
	if err != nil {
		log.Warn("read rollupFeeSum from leveldb failed", "error", err)
		if utils.ErrStringMatch(err, db.ErrKeyNotFound) {
			err = r.ldb.PutFloat(rollupSumKey, 0)
			if err != nil {
				return fmt.Errorf("put rollupFeeSum to leveldb failed, key: %s, %w", rollupSumKey, err)
			}
		} else {
			return fmt.Errorf("get data from leveldb faild, key: %s, %w", rollupSumKey, err)
		}
	}
	log.Info(fmt.Sprintf("rollupFeeSum: %f", rollupFeeSum))
	finalizeFeeSum, err := r.ldb.GetFloat(finalizeSumKey)
	if err != nil {
		log.Warn("read finalizeFeeSum from leveldb failed", "error", err)
		if utils.ErrStringMatch(err, db.ErrKeyNotFound) {
			err = r.ldb.PutFloat(finalizeSumKey, 0)
			if err != nil {
				return fmt.Errorf("put finalizeFeeSum to leveldb failed, key: %s, %w", finalizeSumKey, err)
			}
		} else {
			return fmt.Errorf("get data from leveldb faild, key: %s, %w", finalizeSumKey, err)
		}
	}
	log.Info(fmt.Sprintf("finalizeFeeSum: %f", finalizeFeeSum))
	collectedL1FeeSum, err := r.ldb.GetFloat(collectedL1FeeSumKey)
	if err != nil {
		log.Warn("read collectedL1FeeSum from leveldb failed", "error", err)
		if utils.ErrStringMatch(err, db.ErrKeyNotFound) {
			err = r.ldb.PutFloat(collectedL1FeeSumKey, 0)
			if err != nil {
				return fmt.Errorf("put collectedL1FeeSum to leveldb failed, key: %s, %w", collectedL1FeeSumKey, err)
			}
		} else {
			return fmt.Errorf("get data from leveldb faild, key: %s, %w", collectedL1FeeSumKey, err)
		}
	}
	r.collectedL1FeeSum = collectedL1FeeSum
	log.Info(fmt.Sprintf("collectedL1FeeSum: %f", collectedL1FeeSum))

	r.rollupFeeSum = rollupFeeSum
	r.finalizeFeeSum = finalizeFeeSum
	r.collectedL1FeeSum = collectedL1FeeSum
	// set fee sum init val
	r.metrics.RollupCostSum.Add(r.rollupFeeSum)
	r.metrics.FinalizeCostSum.Add(r.finalizeFeeSum)
	r.metrics.CollectedL1FeeSum.Add(r.collectedL1FeeSum)
	return nil
}

// CancelTx creates a new transaction with empty calldata to cancel the original transaction
func (r *Rollup) CancelTx(acc *Account, tx *ethtypes.Transaction) (*ethtypes.Transaction, error) {
	if tx == nil {
		return nil, errors.New("nil tx")
	}

	log.Info("canceling transaction",
		"hash", tx.Hash().String(),
		"gas_fee_cap", tx.GasFeeCap().String(),
		"gas_tip", tx.GasTipCap().String(),
		"blob_fee_cap", tx.BlobGasFeeCap().String(),
		"gas", tx.Gas(),
		"nonce", tx.Nonce(),
	)

	tip, gasFeeCap, blobFeeCap, head, err := r.GetGasTipAndCap()
	if err != nil {
		return nil, fmt.Errorf("get gas tip and cap error:%w", err)
	}

	// The cancel keeps the original target: the external sign service only
	// signs txs to whitelisted addresses. Empty calldata with zero value hits
	// the rollup proxy's receive(), so it succeeds and only consumes the nonce.
	to := *tx.To()
	gas := r.cancelTxGas(acc, to, tx.Gas(), gasFeeCap, tip)

	// bump tip & feeCap
	bumpedFeeCap := calcThresholdValue(tx.GasFeeCap(), tx.Type() == ethtypes.BlobTxType)
	bumpedTip := calcThresholdValue(tx.GasTipCap(), tx.Type() == ethtypes.BlobTxType)

	// if bumpedTip > tip
	if bumpedTip.Cmp(tip) > 0 {
		tip = bumpedTip
	}

	if bumpedFeeCap.Cmp(gasFeeCap) > 0 {
		gasFeeCap = bumpedFeeCap
	}

	if tx.Type() == ethtypes.BlobTxType {
		bumpedBlobFeeCap := calcThresholdValue(tx.BlobGasFeeCap(), tx.Type() == ethtypes.BlobTxType)
		if bumpedBlobFeeCap.Cmp(blobFeeCap) > 0 {
			blobFeeCap = bumpedBlobFeeCap
		}
	}

	var newTx *ethtypes.Transaction
	switch tx.Type() {
	case ethtypes.DynamicFeeTxType:
		newTx = ethtypes.NewTx(&ethtypes.DynamicFeeTx{
			ChainID:   tx.ChainId(),
			To:        &to,
			Nonce:     tx.Nonce(),
			GasFeeCap: gasFeeCap,
			GasTipCap: tip,
			Gas:       gas,
			Value:     big.NewInt(0),
			Data:      []byte{}, // Empty calldata for cancellation
		})
	case ethtypes.BlobTxType:
		// The blob pool only replaces a blob tx with another blob tx, so the
		// cancel keeps one empty blob. Its sidecar must use the version the
		// current fork requires (cell proofs since Osaka), like createBlobTx.
		sidecar, err := emptyBlobSidecar(blob.DetermineBlobVersion(head, r.chainId.Uint64()))
		if err != nil {
			return nil, err
		}

		newTx = ethtypes.NewTx(&ethtypes.BlobTx{
			ChainID:    uint256.MustFromBig(tx.ChainId()),
			Nonce:      tx.Nonce(),
			GasTipCap:  uint256.MustFromBig(tip),
			GasFeeCap:  uint256.MustFromBig(gasFeeCap),
			Gas:        gas,
			To:         to,
			Value:      uint256.NewInt(0),
			Data:       []byte{}, // Empty calldata for cancellation
			BlobFeeCap: uint256.MustFromBig(blobFeeCap),
			BlobHashes: []common.Hash{kZGToVersionedHash(sidecar.Commitments[0])},
			Sidecar:    sidecar,
		})
	default:
		return nil, fmt.Errorf("cancel unknown tx type:%v", tx.Type())
	}

	log.Info("new cancel tx info",
		"tx_type", newTx.Type(),
		"gas_tip_gwei", utils.WeiToGwei(tip),
		"gas_fee_cap_gwei", utils.WeiToGwei(gasFeeCap),
		"blob_fee_cap_gwei", utils.WeiToGwei(blobFeeCap),
	)

	if err = r.preSendCheck(newTx); err != nil {
		return nil, fmt.Errorf("pre-send check: %w", err)
	}
	// sign tx
	newTx, err = acc.Sign(newTx)
	if err != nil {
		return nil, fmt.Errorf("sign tx error:%w", err)
	}

	// send tx
	err = r.SendTx(acc, newTx)
	if err != nil {
		return nil, fmt.Errorf("send tx error:%w", err)
	}

	return newTx, nil
}

// cancelTxFallbackGas is the cancel gas limit when estimation fails: a plain
// call through the rollup proxy into receive() needs ~30k.
const cancelTxFallbackGas = 100_000

// cancelTxGas returns the gas limit of an empty-calldata cancel tx to `to`.
// The original commit/finalize limit (often 0.5M-2M) would inflate the max
// fee checked against TxFeeLimit and the balance for no reason. It never
// exceeds the original limit.
func (r *Rollup) cancelTxGas(acc *Account, to common.Address, origGas uint64, feeCap, tip *big.Int) uint64 {
	gas := uint64(cancelTxFallbackGas)
	if est, err := r.EstimateGas(acc.WalletAddr(), to, nil, feeCap, tip, nil, nil); err == nil {
		gas = r.BumpGas(est)
	} else {
		log.Warn("estimate cancel tx gas failed, using fallback", "fallback", gas, "error", err)
	}
	if gas < params.TxGas {
		gas = params.TxGas
	}
	if origGas > 0 && gas > origGas {
		gas = origGas
	}
	return gas
}

// createReplacementTransferTx creates a simple transfer transaction with the same nonce
// to replace the original transaction. This is used when resubmission fails.
func (r *Rollup) createReplacementTransferTx(acc *Account, tx *ethtypes.Transaction) (*ethtypes.Transaction, error) {
	if tx == nil {
		return nil, errors.New("nil tx")
	}

	log.Info("creating replacement transfer transaction",
		"original_hash", tx.Hash().String(),
		"nonce", tx.Nonce(),
	)

	// Get current gas prices
	tip, gasFeeCap, _, head, err := r.GetGasTipAndCap()
	if err != nil {
		return nil, fmt.Errorf("get gas tip and cap error: %w", err)
	}

	// Bump gas prices to ensure replacement
	bumpedFeeCap := calcThresholdValue(tx.GasFeeCap(), false)
	bumpedTip := calcThresholdValue(tx.GasTipCap(), false)

	if bumpedTip.Cmp(tip) > 0 {
		tip = bumpedTip
	}
	if bumpedFeeCap.Cmp(gasFeeCap) > 0 {
		gasFeeCap = bumpedFeeCap
	}

	// Ensure minimum tip if configured
	if r.cfg.MinTip > 0 && tip.Cmp(big.NewInt(int64(r.cfg.MinTip))) < 0 {
		log.Info("replacement tip is too low, update tip to min tip", "tip", tip, "min_tip", r.cfg.MinTip)
		tip = big.NewInt(int64(r.cfg.MinTip))
		if head.BaseFee != nil {
			recalculatedFeecap := new(big.Int).Add(
				tip,
				new(big.Int).Mul(head.BaseFee, big.NewInt(2)),
			)
			if recalculatedFeecap.Cmp(gasFeeCap) > 0 {
				gasFeeCap = recalculatedFeecap
			}
		}
	}

	// Get sender address (send to self)
	senderAddr := acc.WalletAddr()

	// Create a simple transfer transaction (send to self with empty calldata)
	// Use minimum gas limit for a simple transfer (21000)
	transferGas := uint64(21000)

	newTx := ethtypes.NewTx(&ethtypes.DynamicFeeTx{
		ChainID:   r.chainId,
		To:        &senderAddr, // Send it to self
		Nonce:     tx.Nonce(),  // Same nonce as original transaction
		GasFeeCap: gasFeeCap,
		GasTipCap: tip,
		Gas:       transferGas,
		Value:     big.NewInt(0), // Zero value transfer
		Data:      []byte{},      // Empty call data
	})

	log.Info("replacement transfer tx info",
		"tx_type", newTx.Type(),
		"gas_tip_gwei", utils.WeiToGwei(tip),
		"gas_fee_cap_gwei", utils.WeiToGwei(gasFeeCap),
		"nonce", newTx.Nonce(),
		"to", senderAddr.Hex(),
	)

	if err = r.preSendCheck(newTx); err != nil {
		return nil, fmt.Errorf("pre-send check: %w", err)
	}
	// handleDiscardedTx never falls back here after a sign failure (that keeps
	// the backoff), so the normal backoff gate applies.
	newTx, err = acc.Sign(newTx)
	if err != nil {
		return nil, fmt.Errorf("sign tx error: %w", err)
	}

	// Send transaction
	err = r.SendTx(acc, newTx)
	if err != nil {
		return nil, fmt.Errorf("send tx error: %w", err)
	}

	log.Info("successfully sent replacement transfer transaction",
		"original_hash", tx.Hash().String(),
		"replacement_hash", newTx.Hash().String(),
		"nonce", newTx.Nonce(),
	)

	return newTx, nil
}
