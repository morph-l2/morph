package derivation

import (
	"context"
	"errors"
	"fmt"
	"math/big"

	"github.com/morph-l2/go-ethereum"
	"github.com/morph-l2/go-ethereum/accounts/abi"
	"github.com/morph-l2/go-ethereum/accounts/abi/bind"
	"github.com/morph-l2/go-ethereum/common"
	eth "github.com/morph-l2/go-ethereum/core/types"
	"github.com/morph-l2/go-ethereum/crypto"
	geth "github.com/morph-l2/go-ethereum/eth"
	"github.com/morph-l2/go-ethereum/rpc"
	tmlog "github.com/tendermint/tendermint/libs/log"

	"morph-l2/node/db"
	"morph-l2/node/flags"
)

// Batch fault detection (--derivation.fault-detection, on by default; set the
// flag to false to turn it off).
//
// A submitter declares the post state root and withdrawal root of every batch
// it commits on L1, and Rollup accepts a commit without checking them. With
// detection on, derivation compares the two declared roots of every
// unfinalized commit with the local execution result and reports the lowest
// faulty batch index through the batch_root_exception gauge. A mismatch is
// only recorded and reported: derivation keeps going, so later reverts and
// recommits are still seen. Detection does not depend on the verify mode.
//
// This file connects FaultDetector (the bookkeeping) to derivation:
//
//   - The poll fetches CommitBatch, RevertBatch and FinalizeBatch in one
//     eth_getLogs and handles them in L1 log order.
//   - Every commit is judged, including the blobless ones (commitState, or a
//     recommit without blob) that derivation itself skips.
//   - A poll works on a copy of the detector. The copy is persisted in the
//     same write as the L1 cursor and only then replaces the live one, so an
//     aborted poll is replayed from a consistent state.
//   - Moving the cursor back drops the fault records above the new cursor in
//     the same write; replaying the range judges those commits again.
//   - Detection state does not exist until the first poll that reaches the
//     confirmed L1 head with detection on. That poll builds it from the
//     Rollup contract state at the poll's last L1 block (initFaultDetector).
//     With detection off the state is deleted at startup, so turning it on
//     again initializes from scratch instead of trusting stale records.
//
// Limits. None of them stops derivation; they only make the report less
// accurate, and no code tries to repair them.
//
//   - The L2 execution client should be an archive node. The withdrawal root
//     is read from state at the batch's last block. Without that state only
//     the state root is compared, so a commit whose only wrong root is the
//     withdrawal root goes unreported. This also applies when the cursor is
//     moved back: such a fault is dropped with the other records above the
//     new cursor, and replay cannot judge it again once the state is pruned.
//   - An L1 reorg deeper than --derivation.confirmations is outside what
//     detection covers, as it is for the safe head. After one, a record
//     removed by a RevertBatch or FinalizeBatch that no longer exists on the
//     new chain is not restored, and cached local roots can belong to blocks
//     that were replaced. Whatever is wrong for a batch lasts until that batch
//     is reverted or finalized. Restarting once with detection off and then
//     on rebuilds the state from the contract.

var (
	revertBatchEventTopicHash   = crypto.Keccak256Hash([]byte("RevertBatch(uint256,bytes32)"))
	finalizeBatchEventTopicHash = crypto.Keccak256Hash([]byte("FinalizeBatch(uint256,bytes32,bytes32,bytes32)"))

	// faultDetectionCommitMethods are the Rollup methods that emit CommitBatch.
	faultDetectionCommitMethods = []string{"commitBatch", "commitState", "commitBatchWithProof"}
)

// faultDetectionMetric is the full name of the batch_root_exception gauge, for
// messages addressed to operators.
const faultDetectionMetric = "morphnode_derivation_batch_root_exception"

// batchCommit is one batch commit on L1: where it is and what it declares.
type batchCommit struct {
	batchIndex      uint64
	batchHash       common.Hash
	l1BlockNumber   uint64
	txHash          common.Hash
	lastBlockNumber uint64
	stateRoot       common.Hash
	withdrawalRoot  common.Hash
}

// rollupEventBatch returns the batch index and batch hash that CommitBatch,
// RevertBatch and FinalizeBatch carry as indexed topics.
func rollupEventBatch(lg eth.Log) (uint64, common.Hash, bool) {
	if len(lg.Topics) < 3 {
		return 0, common.Hash{}, false
	}
	index := lg.Topics[1].Big()
	if !index.IsUint64() {
		return 0, common.Hash{}, false
	}
	return index.Uint64(), lg.Topics[2], true
}

// logFaultDetectionMode says at startup whether fault detection runs. It is
// on unless configured otherwise, so the line also names what its accuracy
// depends on and how to turn it off.
func logFaultDetectionMode(logger tmlog.Logger, enabled bool) {
	flag := flags.DerivationFaultDetection
	if !enabled {
		logger.Info("batch fault detection is off: roots committed on L1 are not compared with local execution and "+faultDetectionMetric+" stays 0",
			"flag", "--"+flag.Name+"=false")
		return
	}
	// Tendermint's logger has no warning level; keep warning semantics as a
	// structured info event.
	logger.Info("batch fault detection is on; an archive L2 execution client is strongly recommended for accurate results",
		"severity", "warning",
		"reason", "the withdrawal root is read from state at each batch's last block; without that state only the state root is compared",
		"metric", faultDetectionMetric,
		"disable", "--"+flag.Name+"=false or "+flag.EnvVar+"=false")
}

// loadFaultDetector restores the persisted detection state at startup, if
// there is any, and sets the gauge from it.
func (d *Derivation) loadFaultDetector() {
	if faulty, ok := d.db.ReadFaultyBatches(); ok {
		d.faultDetector = newFaultDetector(d.db.ReadLocalBatchRoots(), faulty)
	}
	d.reportFirstFaultyBatch()
}

// writeResetCursor overwrites the L1 cursor for --derivation.reset-l1-height.
// Fault records of commits above the new cursor are dropped in the same
// write; they are judged again when the range is replayed.
func writeResetCursor(database Database, resetTo uint64) {
	faulty, ok := database.ReadFaultyBatches()
	if !ok {
		database.WriteLatestDerivationL1Height(resetTo)
		return
	}
	database.WriteDerivationProgressWithFaults(resetTo, nil, &db.FaultDetectionUpdate{
		FaultyBatches: faultyBatchesUpToL1(faulty, resetTo),
	})
}

// reportFirstFaultyBatch sets the batch_root_exception gauge to the lowest
// faulty batch index, or 0 when there is none or detection is not running.
func (d *Derivation) reportFirstFaultyBatch() {
	var first *db.FaultyBatch
	if d.faultDetector != nil {
		first = d.faultDetector.first()
	}
	if first == nil {
		d.metrics.SetFirstFaultyBatchIndex(0)
		return
	}
	d.metrics.SetFirstFaultyBatchIndex(first.BatchIndex)
	d.logger.Error("faulty batch on L1: committed roots differ from local execution",
		"batchIndex", first.BatchIndex,
		"batchHash", first.BatchHash.Hex(),
		"txHash", first.TxHash.Hex(),
		"l1BlockNumber", first.L1BlockNumber,
		"faultyBatches", len(d.faultDetector.faultyBatches))
}

// applyRevertOrFinalize handles a RevertBatch or FinalizeBatch log and
// reports whether lg was one of them.
func (d *Derivation) applyRevertOrFinalize(faults *FaultDetector, lg eth.Log) bool {
	if len(lg.Topics) == 0 {
		return false
	}
	isRevert := lg.Topics[0] == revertBatchEventTopicHash
	if !isRevert && lg.Topics[0] != finalizeBatchEventTopicHash {
		return false
	}
	batchIndex, _, ok := rollupEventBatch(lg)
	if !ok {
		d.logger.Error("fault detection: malformed rollup event; ignored", "txHash", lg.TxHash, "l1BlockNumber", lg.BlockNumber)
		return true
	}
	if isRevert {
		faults.revert(batchIndex)
		return true
	}
	for _, faulty := range faults.finalize(batchIndex) {
		d.logger.Error("fault detection: batch finalized on L1 while its roots differ from local execution",
			"batchIndex", faulty.BatchIndex,
			"batchHash", faulty.BatchHash.Hex(),
			"txHash", faulty.TxHash.Hex(),
			"finalizeTxHash", lg.TxHash.Hex())
	}
	return true
}

// checkDerivedCommit judges a commit that derivation has just processed:
// its blocks are derived or content-verified and safe has advanced to
// lastHeader, the batch's last L2 block.
func (d *Derivation) checkDerivedCommit(ctx context.Context, faults *FaultDetector, lg eth.Log, batchInfo *BatchInfo, lastHeader *eth.Header) error {
	batchIndex, batchHash, ok := rollupEventBatch(lg)
	if !ok {
		d.logger.Error("fault detection: malformed CommitBatch event; batch not checked", "txHash", lg.TxHash, "l1BlockNumber", lg.BlockNumber)
		return nil
	}
	return d.judgeCommit(ctx, faults, batchCommit{
		batchIndex:      batchIndex,
		batchHash:       batchHash,
		l1BlockNumber:   lg.BlockNumber,
		txHash:          lg.TxHash,
		lastBlockNumber: lastHeader.Number.Uint64(),
		stateRoot:       batchInfo.root,
		withdrawalRoot:  batchInfo.withdrawalRoot,
	}, lastHeader)
}

// checkUnderivedCommit judges a commit from its calldata alone. It serves the
// commits derivation skips (commitState and other blobless commits, which
// change the declared roots without carrying the blocks) and initialization.
// Calldata that is not a Rollup commit is logged and left unchecked.
func (d *Derivation) checkUnderivedCommit(ctx context.Context, faults *FaultDetector, lg eth.Log) error {
	batchIndex, batchHash, ok := rollupEventBatch(lg)
	if !ok {
		d.logger.Error("fault detection: malformed CommitBatch event; batch not checked", "txHash", lg.TxHash, "l1BlockNumber", lg.BlockNumber)
		return nil
	}
	tx, pending, err := d.l1Client.TransactionByHash(ctx, lg.TxHash)
	if err != nil {
		return fmt.Errorf("fetch commit tx %s: %w", lg.TxHash.Hex(), err)
	}
	if pending {
		return fmt.Errorf("commit tx %s is pending", lg.TxHash.Hex())
	}
	batch, ok := d.unpackCommitRoots(tx.Data())
	if !ok {
		d.logger.Info("fault detection: commit calldata not recognized; batch not checked",
			"batchIndex", batchIndex, "txHash", lg.TxHash)
		return nil
	}
	if batch.LastBlockNumber <= d.baseHeight {
		return nil
	}
	return d.judgeCommit(ctx, faults, batchCommit{
		batchIndex:      batchIndex,
		batchHash:       batchHash,
		l1BlockNumber:   lg.BlockNumber,
		txHash:          lg.TxHash,
		lastBlockNumber: batch.LastBlockNumber,
		stateRoot:       batch.PostStateRoot,
		withdrawalRoot:  batch.WithdrawRoot,
	}, nil)
}

// unpackCommitRoots decodes the calldata of commitBatch, commitState or
// commitBatchWithProof. Unlike UnPackData it accepts commitState, which
// derivation cannot derive from but which declares roots like any commit.
func (d *Derivation) unpackCommitRoots(data []byte) (geth.RPCRollupBatch, bool) {
	for _, contractABI := range []*abi.ABI{d.preSubmitterRollupABI, d.rollupABI} {
		if batch, matched, err := unpackModernRollupCall(contractABI, data, faultDetectionCommitMethods); matched {
			return batch, err == nil
		}
	}
	return geth.RPCRollupBatch{}, false
}

// judgeCommit compares the roots a commit declares with the local ones and
// records the verdict. The two roots are compared separately: any root that
// is known to differ makes the commit faulty; when the local data is
// incomplete and nothing differs, there is no verdict and nothing is queued.
// An error means the local data could not be read for a transient reason and
// the poll must be retried.
func (d *Derivation) judgeCommit(ctx context.Context, faults *FaultDetector, commit batchCommit, lastHeader *eth.Header) error {
	local, complete, err := d.localBatchRoots(ctx, faults, commit, lastHeader)
	if err != nil {
		return err
	}

	var faulty *db.FaultyBatch
	switch {
	case local == nil:
		d.logger.Info("fault detection: local last block missing; batch not checked",
			"batchIndex", commit.batchIndex, "lastBlockNumber", commit.lastBlockNumber, "txHash", commit.txHash)
	case local.StateRoot != commit.stateRoot || (complete && local.WithdrawalRoot != commit.withdrawalRoot):
		faulty = &db.FaultyBatch{
			BatchIndex:       commit.batchIndex,
			BatchHash:        commit.batchHash,
			L1BlockNumber:    commit.l1BlockNumber,
			TxHash:           commit.txHash,
			L1StateRoot:      commit.stateRoot,
			L1WithdrawalRoot: commit.withdrawalRoot,
		}
		localWithdrawalRoot := "unavailable"
		if complete {
			localWithdrawalRoot = local.WithdrawalRoot.Hex()
		}
		d.logger.Error("fault detection: committed roots differ from local execution",
			"batchIndex", commit.batchIndex,
			"batchHash", commit.batchHash.Hex(),
			"txHash", commit.txHash.Hex(),
			"lastBlockNumber", commit.lastBlockNumber,
			"l1StateRoot", commit.stateRoot.Hex(),
			"localStateRoot", local.StateRoot.Hex(),
			"l1WithdrawalRoot", commit.withdrawalRoot.Hex(),
			"localWithdrawalRoot", localWithdrawalRoot)
	}
	faults.commit(commit.batchIndex, faulty)
	return nil
}

// localBatchRoots returns the local roots to judge a commit against.
//
// With lastHeader (the commit was just derived), the state root comes from
// the header and the withdrawal root is read at the same height. Without it,
// the roots saved for this batch index are reused when they are for the same
// last block; otherwise they are read from the local last block.
//
// The result is nil when the local last block does not exist. complete is
// false when the withdrawal root could not be read because the node answered
// the call with an error, which is what a node without the historical state
// does: only the state root is usable then. Any other failure is returned as
// an error. Only complete roots are cached.
func (d *Derivation) localBatchRoots(ctx context.Context, faults *FaultDetector, commit batchCommit, lastHeader *eth.Header) (local *db.LocalBatchRoots, complete bool, err error) {
	if lastHeader == nil {
		if cached := faults.cachedRoots(commit.batchIndex); cached != nil && cached.LastBlockNumber == commit.lastBlockNumber {
			return cached, true, nil
		}
		lastHeader, err = d.l2Client.HeaderByNumber(ctx, new(big.Int).SetUint64(commit.lastBlockNumber))
		if errors.Is(err, ethereum.NotFound) || (err == nil && lastHeader == nil) {
			return nil, false, nil
		}
		if err != nil {
			return nil, false, fmt.Errorf("read local header at %d: %w", commit.lastBlockNumber, err)
		}
	}

	local = &db.LocalBatchRoots{
		BatchIndex:      commit.batchIndex,
		LastBlockNumber: commit.lastBlockNumber,
		StateRoot:       lastHeader.Root,
	}
	withdrawalRoot, err := d.L2ToL1MessagePasser.MessageRoot(&bind.CallOpts{
		BlockNumber: lastHeader.Number,
		Context:     ctx,
	})
	if err != nil {
		var rpcErr rpc.Error
		if !errors.As(err, &rpcErr) {
			return nil, false, fmt.Errorf("read local withdrawal root at %d: %w", commit.lastBlockNumber, err)
		}
		// Tendermint's logger has no warning level; keep warning semantics
		// as a structured info event.
		d.logger.Info("fault detection: local withdrawal root unavailable; only the state root is compared",
			"severity", "warning", "batchIndex", commit.batchIndex, "lastBlockNumber", commit.lastBlockNumber, "err", err)
		return local, false, nil
	}
	local.WithdrawalRoot = withdrawalRoot
	faults.cacheRoots(local)
	return local, true, nil
}

// initFaultDetector builds the detection state from the Rollup contract as of
// the given L1 block, the last block of the current poll: every batch
// committed and not finalized at that block is judged once. The caller
// persists the result together with the cursor at that block, so the
// incremental handling continues from the next block without a gap or an
// overlap.
func (d *Derivation) initFaultDetector(ctx context.Context, snapshot uint64) (*FaultDetector, error) {
	faults := newFaultDetector(nil, nil)
	at := &bind.CallOpts{BlockNumber: new(big.Int).SetUint64(snapshot), Context: ctx}
	finalized, err := d.rollup.LastFinalizedBatchIndex(at)
	if err != nil {
		return nil, fmt.Errorf("read lastFinalizedBatchIndex at L1 block %d: %w", snapshot, err)
	}
	committed, err := d.rollup.LastCommittedBatchIndex(at)
	if err != nil {
		return nil, fmt.Errorf("read lastCommittedBatchIndex at L1 block %d: %w", snapshot, err)
	}
	first, last := finalized.Uint64()+1, committed.Uint64()
	if first <= last {
		if err := d.backfillFaults(ctx, faults, at, first, last); err != nil {
			return nil, err
		}
	}

	// The contract was read by block number. Make sure that block is still
	// the one this poll recorded; if L1 reorged in between, the reads may mix
	// two chains and the poll is retried.
	recorded := d.db.ReadDerivationL1BlockRange(snapshot, snapshot)
	header, err := d.l1Client.HeaderByNumber(ctx, at.BlockNumber)
	if err != nil {
		return nil, fmt.Errorf("read L1 header at %d: %w", snapshot, err)
	}
	if len(recorded) != 1 || header.Hash() != common.BytesToHash(recorded[0].Hash[:]) {
		return nil, fmt.Errorf("L1 block %d changed during initialization", snapshot)
	}

	d.logger.Info("fault detection initialized",
		"l1BlockNumber", snapshot,
		"lastFinalizedBatchIndex", finalized,
		"lastCommittedBatchIndex", committed,
		"faultyBatches", len(faults.faultyBatches))
	return faults, nil
}

// backfillFaults judges batches first..last as committed at the snapshot
// block at. For each one it takes the current batch hash from the contract
// and finds the CommitBatch log carrying that index and hash. A batch whose
// log cannot be found is logged and left unchecked.
func (d *Derivation) backfillFaults(ctx context.Context, faults *FaultDetector, at *bind.CallOpts, first, last uint64) error {
	snapshot := at.BlockNumber.Uint64()
	hashes := make(map[uint64]common.Hash, last-first+1)
	for index := first; index <= last; index++ {
		hash, err := d.rollup.CommittedBatches(at, new(big.Int).SetUint64(index))
		if err != nil {
			return fmt.Errorf("read committedBatches(%d) at L1 block %d: %w", index, snapshot, err)
		}
		hashes[index] = hash
	}

	// Batches are committed in order, so no commit still standing is older
	// than that of the first batch. Its commit time gives the L1 block to
	// start scanning from.
	data, err := d.rollup.BatchDataStore(at, new(big.Int).SetUint64(first))
	if err != nil {
		return fmt.Errorf("read batchDataStore(%d) at L1 block %d: %w", first, snapshot, err)
	}
	from, err := d.l1BlockAtTime(ctx, data.OriginTimestamp.Uint64(), snapshot)
	if err != nil {
		return err
	}

	commits := make(map[uint64]eth.Log, len(hashes))
	for from <= snapshot {
		to := min(from+d.fetchBlockRange, snapshot)
		logs, err := d.fetchRollupLog(ctx, from, to, false)
		if err != nil {
			return fmt.Errorf("fetch CommitBatch logs in [%d, %d]: %w", from, to, err)
		}
		for _, lg := range logs {
			index, hash, ok := rollupEventBatch(lg)
			if !ok {
				continue
			}
			// A later log with the same index and hash is the recommit that
			// stands now, so it replaces the earlier one.
			if current, monitored := hashes[index]; monitored && current == hash {
				commits[index] = lg
			}
		}
		from = to + 1
	}

	for index := first; index <= last; index++ {
		lg, ok := commits[index]
		if !ok {
			d.logger.Error("fault detection: CommitBatch log not found; batch not checked",
				"batchIndex", index, "batchHash", hashes[index].Hex())
			continue
		}
		if err := d.checkUnderivedCommit(ctx, faults, lg); err != nil {
			return err
		}
	}
	return nil
}

// l1BlockAtTime returns the lowest L1 block in [0, upTo] whose timestamp is at
// or after the given time, or upTo when every block is older.
func (d *Derivation) l1BlockAtTime(ctx context.Context, timestamp, upTo uint64) (uint64, error) {
	lo, hi := uint64(0), upTo
	for lo < hi {
		mid := lo + (hi-lo)/2
		header, err := d.l1Client.HeaderByNumber(ctx, new(big.Int).SetUint64(mid))
		if err != nil {
			return 0, fmt.Errorf("read L1 header at %d: %w", mid, err)
		}
		if header.Time < timestamp {
			lo = mid + 1
		} else {
			hi = mid
		}
	}
	return lo, nil
}
