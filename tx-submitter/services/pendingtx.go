package services

import (
	"fmt"
	"sort"
	"sync"
	"sync/atomic"
	"time"

	"morph-l2/bindings/bindings"
	"morph-l2/tx-submitter/constants"
	"morph-l2/tx-submitter/types"
	"morph-l2/tx-submitter/utils"

	"github.com/morph-l2/go-ethereum/accounts/abi"
	"github.com/morph-l2/go-ethereum/common"
	ethtypes "github.com/morph-l2/go-ethereum/core/types"
	"github.com/morph-l2/go-ethereum/log"
)

// Journal defines the interface for transaction journaling
type Journal interface {
	Init() error
	AppendTx(tx *ethtypes.Transaction) error
	ParseAllTxs() ([]*ethtypes.Transaction, error)
	Clean() error
}

// PendingTxs represents the pending transactions pool
type PendingTxs struct {
	mu sync.RWMutex

	txinfos map[common.Hash]*types.TxRecord
	pnonce  uint64 // pending nonce

	pindex    uint64 // pending batch index
	pfinalize uint64

	journal Journal
}

// NewPendingTxs creates a new PendingTxs instance.
// Commit-like txs (commitBatch / commitState) are detected via utils.ParseMethod + constants.IsCommitLikeMethod, not stored method IDs.
func NewPendingTxs(journal Journal) *PendingTxs {
	return &PendingTxs{
		txinfos: make(map[common.Hash]*types.TxRecord),
		journal: journal,
	}
}

// Store persists a transaction to the journal
func (pt *PendingTxs) Store(tx *ethtypes.Transaction) error {
	if tx == nil {
		return fmt.Errorf("cannot store nil transaction")
	}
	if err := pt.journal.AppendTx(tx); err != nil {
		return fmt.Errorf("failed to store tx: %w", err)
	}
	return nil
}

// dump persists all transactions to the journal
func (pt *PendingTxs) dump() error {
	if err := pt.journal.Clean(); err != nil {
		return fmt.Errorf("failed to clean journal: %w", err)
	}

	txinfos := pt.getAll()
	for _, info := range txinfos {
		if err := pt.journal.AppendTx(info.Tx); err != nil {
			return fmt.Errorf("failed to store tx: %w", err)
		}
	}
	return nil
}

// Add adds a transaction to the pending pool
func (pt *PendingTxs) Add(tx *ethtypes.Transaction) error {
	_, err := pt.Track(tx)
	return err
}

// Track adds tx to the pending pool and returns an undo func that reverts
// exactly this add. A resend can produce a tx with the same hash as one that
// is already tracked (same fields, unchanged market fee), in which case the
// new record overwrites the old one; undo then restores the previous record
// instead of dropping the hash, so a failed broadcast never untracks an
// in-flight nonce.
//
// undo is a no-op if the entry under this hash was replaced or removed by
// someone else after Track returned, so it never clobbers concurrent updates.
func (pt *PendingTxs) Track(tx *ethtypes.Transaction) (undo func() error, err error) {
	if tx == nil {
		return nil, fmt.Errorf("cannot add nil transaction")
	}

	pt.mu.Lock()
	defer pt.mu.Unlock()

	hash := tx.Hash()
	prev := pt.txinfos[hash]
	record := &types.TxRecord{
		Tx:         tx,
		SendTime:   uint64(time.Now().Unix()),
		QueryTimes: 0,
		Confirmed:  false,
	}
	pt.txinfos[hash] = record

	// A same-hash tx is already in the journal. Appending it again would only
	// grow the file (a blob tx is large) and move an old nonce to its end,
	// so the journal is left untouched and undo only restores the record.
	if prev == nil {
		if err := pt.journal.AppendTx(tx); err != nil {
			pt.restoreLocked(hash, prev)
			return nil, fmt.Errorf("failed to append tx to journal: %w", err)
		}
	}

	return func() error {
		pt.mu.Lock()
		defer pt.mu.Unlock()
		if pt.txinfos[hash] != record {
			return nil
		}
		pt.restoreLocked(hash, prev)
		if prev != nil {
			return nil
		}
		// Rewrite the journal so the entry appended by Track is dropped.
		return pt.dump()
	}, nil
}

// restoreLocked puts prev back under hash, or deletes hash when prev is nil.
// Caller must hold pt.mu.
func (pt *PendingTxs) restoreLocked(hash common.Hash, prev *types.TxRecord) {
	if prev != nil {
		pt.txinfos[hash] = prev
	} else {
		delete(pt.txinfos, hash)
	}
}

// Remove removes a transaction from the pending pool
func (pt *PendingTxs) Remove(txHash common.Hash) error {
	pt.mu.Lock()
	defer pt.mu.Unlock()

	if _, exists := pt.txinfos[txHash]; !exists {
		return nil // tx already removed
	}

	delete(pt.txinfos, txHash)
	return pt.dump()
}

// GetAll returns all pending transactions in nonce order
func (pt *PendingTxs) GetAll() []*types.TxRecord {
	pt.mu.RLock()
	defer pt.mu.RUnlock()
	return pt.getAll()
}

// Len returns the number of pending transactions (thread-safe).
func (pt *PendingTxs) Len() int {
	pt.mu.RLock()
	defer pt.mu.RUnlock()
	return len(pt.txinfos)
}

func (pt *PendingTxs) getAll() []*types.TxRecord {
	txs := make([]*types.TxRecord, 0, len(pt.txinfos))
	for _, tx := range pt.txinfos {
		txs = append(txs, tx)
	}

	sort.SliceStable(txs, func(i, j int) bool {
		return txs[i].Tx.Nonce() < txs[j].Tx.Nonce()
	})

	return txs
}

// GetTxRecord returns a transaction record by its hash
func (pt *PendingTxs) GetTxRecord(hash common.Hash) *types.TxRecord {
	pt.mu.RLock()
	defer pt.mu.RUnlock()
	return pt.txinfos[hash]
}

// IncQueryTimes increments the query times for a transaction
// only for missing tx
func (pt *PendingTxs) IncQueryTimes(txHash common.Hash) {
	pt.mu.Lock()
	defer pt.mu.Unlock()
	if tx, ok := pt.txinfos[txHash]; ok {
		tx.QueryTimes++
	}
}

// ResetQueryTimes restarts the missing-query count for a transaction.
func (pt *PendingTxs) ResetQueryTimes(txHash common.Hash) {
	pt.mu.Lock()
	defer pt.mu.Unlock()
	if tx, ok := pt.txinfos[txHash]; ok {
		tx.QueryTimes = 0
	}
}

// MarkConfirmed marks a transaction as confirmed
func (pt *PendingTxs) MarkConfirmed(hash common.Hash) {
	pt.mu.Lock()
	defer pt.mu.Unlock()
	if record, exists := pt.txinfos[hash]; exists {
		record.Confirmed = true
	}
}

// ClearConfirmedTxs marks all confirmed transactions as unconfirmed
func (pt *PendingTxs) ClearConfirmedTxs() {
	pt.mu.Lock()
	defer pt.mu.Unlock()

	for _, record := range pt.txinfos {
		if record.Confirmed {
			log.Info("Marking transaction as unconfirmed due to reorg",
				"hash", record.Tx.Hash().String(),
				"nonce", record.Tx.Nonce())
			record.Confirmed = false
		}
	}
}

// SetNonce sets the pending nonce
func (pt *PendingTxs) SetNonce(nonce uint64) {
	atomic.StoreUint64(&pt.pnonce, nonce)
}

// GetNonce gets the current pending nonce
func (pt *PendingTxs) GetNonce() uint64 {
	return atomic.LoadUint64(&pt.pnonce)
}

// SetPindex sets the pending index
func (pt *PendingTxs) SetPindex(index uint64) {
	atomic.StoreUint64(&pt.pindex, index)
}

// A backfill must not rewind the index of a newer in-flight commit.
func (pt *PendingTxs) replacePindex(old, replacement uint64) {
	atomic.CompareAndSwapUint64(&pt.pindex, old, replacement)
}

// GetPindex gets the current pending index
func (pt *PendingTxs) GetPindex() uint64 {
	return atomic.LoadUint64(&pt.pindex)
}

// SetPFinalize sets the pending finalize index
func (pt *PendingTxs) SetPFinalize(finalize uint64) {
	atomic.StoreUint64(&pt.pfinalize, finalize)
}

// GetPFinalize gets the current pending finalize index
func (pt *PendingTxs) GetPFinalize() uint64 {
	return atomic.LoadUint64(&pt.pfinalize)
}

// ExistedIndex checks if a commit-like tx for the batch index is already pending.
func (pt *PendingTxs) ExistedIndex(index uint64) bool {
	txs := pt.GetAll() // snapshot taken under RLock inside GetAll; caller does not hold the mutex
	abi, err := bindings.RollupMetaData.GetAbi()
	if err != nil {
		log.Error("Failed to get ABI", "err", err)
		return false
	}

	for i := len(txs) - 1; i >= 0; i-- {
		tx := txs[i].Tx
		if constants.IsCommitLikeMethod(utils.ParseMethod(tx, abi)) {
			pindex := utils.ParseParentBatchIndex(tx.Data()) + 1
			if index == pindex {
				return true
			}
		}
	}
	return false
}

// ExistedFinalizeIndex reports whether a finalizeBatch tx for index is already pending.
func (pt *PendingTxs) ExistedFinalizeIndex(index uint64) bool {
	txs := pt.GetAll()
	abi, err := bindings.RollupMetaData.GetAbi()
	if err != nil {
		log.Error("Failed to get ABI", "err", err)
		return false
	}

	for i := len(txs) - 1; i >= 0; i-- {
		tx := txs[i].Tx
		if utils.ParseMethod(tx, abi) == constants.MethodFinalizeBatch {
			if utils.ParseFBatchIndex(tx.Data()) == index {
				return true
			}
		}
	}
	return false
}

// Recover recovers transactions from the journal
func (pt *PendingTxs) Recover(txs []*ethtypes.Transaction, abi *abi.ABI) error {
	if len(txs) == 0 {
		return nil
	}

	log.Info("Starting to recover transactions", "count", len(txs))

	var maxCommitBatchIndex, maxFinalizeBatchIndex, maxNonce uint64

	for _, tx := range txs {
		// The journal is not guaranteed to be in nonce order, so the pending
		// nonce must be the max nonce, not the nonce of the last entry.
		if tx.Nonce() > maxNonce {
			maxNonce = tx.Nonce()
		}

		// Get method name
		method := utils.ParseMethod(tx, abi)

		// Get batch index based on method
		var batchIndex uint64
		if constants.IsCommitLikeMethod(method) {
			batchIndex = utils.ParseParentBatchIndex(tx.Data()) + 1
			if batchIndex > maxCommitBatchIndex {
				maxCommitBatchIndex = batchIndex
			}
		} else if method == constants.MethodFinalizeBatch {
			batchIndex = utils.ParseFBatchIndex(tx.Data())
			if batchIndex > maxFinalizeBatchIndex {
				maxFinalizeBatchIndex = batchIndex
			}
		}

		// Log transaction details
		log.Info("Recovering transaction",
			"hash", tx.Hash().String(),
			"method", method,
			"batch_index", batchIndex,
			"nonce", tx.Nonce(),
			"gas", tx.Gas(),
			"gas_tip_cap", tx.GasTipCap().String(),
			"gas_fee_cap", tx.GasFeeCap().String(),
			"blob_gas", tx.BlobGas(),
			"blob_fee_cap", tx.BlobGasFeeCap(),
			"blob_hashes_count", len(tx.BlobHashes()),
			"value", tx.Value().String(),
			"size", tx.Size(),
			"type", tx.Type(),
		)

		// Add to in-memory map only; do not write to journal yet.
		// The original journal data is preserved until dump() succeeds below,
		// so a crash here is safe — the next restart will re-read the original entries.
		pt.mu.Lock()
		pt.txinfos[tx.Hash()] = &types.TxRecord{
			Tx:         tx,
			SendTime:   uint64(time.Now().Unix()),
			QueryTimes: 0,
			Confirmed:  false,
		}
		pt.mu.Unlock()
	}

	pt.SetPindex(maxCommitBatchIndex)
	pt.SetPFinalize(maxFinalizeBatchIndex)
	pt.SetNonce(maxNonce)

	// Rewrite the journal with the deduplicated in-memory set.
	// This replaces any duplicate entries accumulated by previous buggy restarts.
	if err := pt.dump(); err != nil {
		return fmt.Errorf("failed to rewrite journal after recovery: %w", err)
	}

	log.Info("Recovered from mempool",
		"tx_count", len(pt.txinfos),
		"max_batch_index", maxCommitBatchIndex,
		"max_finalize_index", maxFinalizeBatchIndex,
		"max_nonce", pt.GetNonce(),
	)

	return nil
}
