package derivation

import (
	"context"
	"errors"
	"fmt"
	"math/big"

	"github.com/morph-l2/go-ethereum"
	"github.com/morph-l2/go-ethereum/accounts/abi/bind"
	"github.com/morph-l2/go-ethereum/common"
	eth "github.com/morph-l2/go-ethereum/core/types"

	"morph-l2/node/types"
)

// Reporting the first committed batch that can be challenged.
//
// The local node is taken to be honest and blob contents to be valid, so a
// commit whose state root or withdrawal root differs from the local chain is
// a wrong commit. Derivation itself does not stop on it (the blocks are fixed
// by the blob). What a challenger needs is the first such batch that can
// still be challenged, named precisely and without delay.
//
// "First" matters: Rollup runs one challenge at a time, reverting a batch
// reverts everything after it, and the batches after a wrong one are built on
// its wrong state root anyway. So the watch below does not judge every
// commit. It walks the CommitBatch logs in L1 order and stops on the first
// commit that diverges and is still open to a challenge. It moves on once
// that commit is reverted (a recommit follows further ahead) or finalized
// (the challenge window is over).
//
// The watch is separate from the main L1 cursor on purpose. It reads calldata
// only -- no blob, no derivation -- and always covers every unfinalized
// batch, so what it reports does not depend on where the main cursor is, on
// the configured start height, or on how far the node is behind.
//
// Its state is memory-only: after a restart it starts again from the commit
// of the first unfinalized batch, which Rollup lets us locate.

// DivergentBatch is a batch commit on L1 whose roots differ from the local
// chain. BatchIndex and BatchHash are the arguments of Rollup.challengeState.
type DivergentBatch struct {
	BatchIndex          uint64
	BatchHash           common.Hash
	TxHash              common.Hash
	L1BlockNumber       uint64
	LastL2BlockNumber   uint64
	L1StateRoot         common.Hash
	LocalStateRoot      common.Hash
	L1WithdrawalRoot    common.Hash
	LocalWithdrawalRoot common.Hash
}

// divergenceWatch is the position of the walk over CommitBatch logs.
type divergenceWatch struct {
	// started is false until the first L1 block to scan has been located.
	started bool
	// nextL1Block is the next L1 block to scan. While held is set it is the
	// block of the held commit, so the walk resumes right there.
	nextL1Block uint64
	// nextBatchIndex is the next batch whose commit the walk has to verify:
	// every open commit below it has roots that match the local chain. It
	// equals held.BatchIndex while held is set. It also stays put while the
	// walk waits for a reverted batch to be committed again, and while the
	// commit of that batch cannot be judged yet.
	nextBatchIndex uint64
	// held is the commit the watch is stopped on: the first divergent batch
	// that can be challenged. nil when there is none.
	held *DivergentBatch
}

// watchDivergentBatch advances the watch by one round and publishes its
// result. It is called once per poll from the derivation goroutine.
//
// Rollup is read at the confirmed L1 height derivation works from, and logs
// are scanned up to that same height, so an L1 reorg cannot make it report a
// batch that was never committed.
func (d *Derivation) watchDivergentBatch(ctx context.Context) {
	if err := d.advanceDivergenceWatch(ctx); err != nil {
		d.logger.Error("divergent batch watch: round not completed; will retry next poll", "err", err)
	}
	if d.divergence.started {
		d.metrics.SetNextUnverifiedBatchIndex(d.divergence.nextBatchIndex)
	}
	held := d.divergence.held
	if held == nil {
		d.metrics.SetFirstDivergentBatchIndex(0)
		return
	}
	d.metrics.SetFirstDivergentBatchIndex(held.BatchIndex)
	d.logger.Error("first challengeable batch: committed roots on L1 differ from the local chain",
		"batchIndex", held.BatchIndex,
		"batchHash", held.BatchHash.Hex(),
		"txHash", held.TxHash.Hex(),
		"l1BlockNumber", held.L1BlockNumber,
		"lastL2BlockNumber", held.LastL2BlockNumber,
		"l1StateRoot", held.L1StateRoot.Hex(),
		"localStateRoot", held.LocalStateRoot.Hex(),
		"l1WithdrawalRoot", held.L1WithdrawalRoot.Hex(),
		"localWithdrawalRoot", held.LocalWithdrawalRoot.Hex())
}

func (d *Derivation) advanceDivergenceWatch(ctx context.Context) error {
	w := &d.divergence
	confirmedL1, err := d.getLatestConfirmedBlockNumber(ctx)
	if err != nil {
		return fmt.Errorf("read confirmed L1 height: %w", err)
	}
	opts := &bind.CallOpts{Context: ctx, BlockNumber: new(big.Int).SetUint64(confirmedL1)}
	lastFinalizedBig, err := d.rollup.LastFinalizedBatchIndex(opts)
	if err != nil {
		return fmt.Errorf("query lastFinalizedBatchIndex: %w", err)
	}
	lastFinalized := lastFinalizedBig.Uint64()

	if w.held != nil {
		open, err := d.commitIsOpen(opts, w.held.BatchIndex, w.held.BatchHash, lastFinalized)
		if err != nil {
			return err
		}
		if open {
			return nil
		}
		d.logger.Info("held divergent batch can no longer be challenged (reverted or finalized); watch moves on",
			"batchIndex", w.held.BatchIndex, "batchHash", w.held.BatchHash.Hex(), "lastFinalizedBatchIndex", lastFinalized)
		w.held = nil
	}

	if !w.started {
		start, err := d.divergenceWatchStart(ctx, opts, lastFinalized, confirmedL1)
		if err != nil {
			return err
		}
		w.nextL1Block = start
		w.nextBatchIndex = lastFinalized + 1
		w.started = true
	}
	if w.nextBatchIndex <= lastFinalized {
		// Finalized batches are behind the walk, verified or not.
		w.nextBatchIndex = lastFinalized + 1
	}

	for from := w.nextL1Block; from <= confirmedL1; {
		if err := ctx.Err(); err != nil {
			return err
		}
		to := confirmedL1
		if confirmedL1-from >= d.fetchBlockRange {
			to = from + d.fetchBlockRange
		}
		logs, err := d.fetchRollupLog(ctx, from, to)
		if err != nil {
			return fmt.Errorf("fetch CommitBatch logs in [%d, %d]: %w", from, to, err)
		}
		for _, lg := range logs {
			batchIndex, open, divergent, err := d.checkCommitRoots(ctx, opts, lg, lastFinalized)
			if err != nil {
				// Resume from this block: no commit is passed over without
				// a verdict.
				w.nextL1Block = lg.BlockNumber
				if open {
					w.nextBatchIndex = batchIndex
				}
				return fmt.Errorf("check commit %s in L1 block %d: %w", lg.TxHash.Hex(), lg.BlockNumber, err)
			}
			if !open {
				continue
			}
			if divergent != nil {
				w.held = divergent
				w.nextL1Block = lg.BlockNumber
				w.nextBatchIndex = batchIndex
				return nil
			}
			w.nextBatchIndex = batchIndex + 1
		}
		from = to + 1
		w.nextL1Block = from
	}
	return nil
}

// commitIsOpen reports whether the commit with the given batch hash is still
// the committed batch of its index and not finalized, i.e. whether it can
// still be challenged.
func (d *Derivation) commitIsOpen(opts *bind.CallOpts, batchIndex uint64, batchHash common.Hash, lastFinalized uint64) (bool, error) {
	if batchIndex <= lastFinalized {
		return false, nil
	}
	onChain, err := d.rollup.CommittedBatches(opts, new(big.Int).SetUint64(batchIndex))
	if err != nil {
		return false, fmt.Errorf("query committedBatches(%d): %w", batchIndex, err)
	}
	return common.Hash(onChain) == batchHash, nil
}

// checkCommitRoots judges one CommitBatch log.
//
// open is false when the commit is not open to a challenge -- it is
// finalized or was reverted -- and the walk simply passes it. For an open
// commit, divergent is set when its roots differ from the local chain and
// nil when it is fine or exempt (at or below baseHeight, or calldata this
// node cannot decode).
//
// An error means no verdict could be reached this round (an RPC failed, or
// the local chain has not reached the batch yet). The caller retries.
func (d *Derivation) checkCommitRoots(ctx context.Context, opts *bind.CallOpts, lg eth.Log, lastFinalized uint64) (batchIndex uint64, open bool, divergent *DivergentBatch, err error) {
	if len(lg.Topics) < 3 || !lg.Topics[1].Big().IsUint64() {
		// CommitBatch(uint256 indexed batchIndex, bytes32 indexed batchHash).
		return 0, false, nil, nil
	}
	batchIndex = lg.Topics[1].Big().Uint64()
	batchHash := lg.Topics[2]
	open, err = d.commitIsOpen(opts, batchIndex, batchHash, lastFinalized)
	if err != nil || !open {
		return batchIndex, false, nil, err
	}

	tx, err := d.fetchCommitTx(ctx, lg.TxHash)
	if err != nil {
		return batchIndex, true, nil, fmt.Errorf("fetch commit tx: %w", err)
	}
	outline, err := d.commitOutline(tx, lg.BlockNumber)
	if err != nil {
		if errors.Is(err, types.ErrNotCommitBatchTx) {
			d.logger.Info("divergent batch watch: commit with unsupported calldata skipped",
				"batchIndex", batchIndex, "txHash", lg.TxHash)
			return batchIndex, true, nil, nil
		}
		return batchIndex, true, nil, fmt.Errorf("decode commit calldata: %w", err)
	}
	if outline.lastBlockNumber == 0 || outline.lastBlockNumber <= d.baseHeight {
		// lastBlockNumber is absent from legacy calldata, which only exists
		// on long-finalized batches. Blocks at or below baseHeight are not
		// verified anywhere in derivation.
		return batchIndex, true, nil, nil
	}

	lastHeader, err := d.l2Client.HeaderByNumber(ctx, new(big.Int).SetUint64(outline.lastBlockNumber))
	if err != nil && !errors.Is(err, ethereum.NotFound) {
		return batchIndex, true, nil, fmt.Errorf("read local header %d: %w", outline.lastBlockNumber, err)
	}
	if lastHeader == nil {
		return batchIndex, true, nil, fmt.Errorf("local chain has not reached L2 block %d of batch %d yet", outline.lastBlockNumber, batchIndex)
	}

	err = d.verifyBatchRoots(outline, lastHeader)
	if err == nil {
		return batchIndex, true, nil, nil
	}
	var divergence *batchRootDivergence
	if !errors.As(err, &divergence) {
		return batchIndex, true, nil, err
	}
	return batchIndex, true, &DivergentBatch{
		BatchIndex:          batchIndex,
		BatchHash:           batchHash,
		TxHash:              lg.TxHash,
		L1BlockNumber:       lg.BlockNumber,
		LastL2BlockNumber:   outline.lastBlockNumber,
		L1StateRoot:         divergence.l1StateRoot,
		LocalStateRoot:      divergence.localStateRoot,
		L1WithdrawalRoot:    divergence.l1WithdrawalRoot,
		LocalWithdrawalRoot: divergence.localWithdrawalRoot,
	}, nil
}

// divergenceWatchStart returns the L1 block the walk starts from: the block
// in which the first unfinalized batch was committed. Earlier logs belong to
// finalized batches, which cannot be challenged.
//
// Rollup records the L1 timestamp of each open commit (batchDataStore), and a
// block is the commit block exactly when it is the first one at or after
// that timestamp, so a binary search over L1 headers finds it.
func (d *Derivation) divergenceWatchStart(ctx context.Context, opts *bind.CallOpts, lastFinalized, confirmedL1 uint64) (uint64, error) {
	lastCommitted, err := d.rollup.LastCommittedBatchIndex(opts)
	if err != nil {
		return 0, fmt.Errorf("query lastCommittedBatchIndex: %w", err)
	}
	if !lastCommitted.IsUint64() || lastCommitted.Uint64() <= lastFinalized {
		// Nothing is open. Every later commit lands above confirmedL1.
		return confirmedL1 + 1, nil
	}
	data, err := d.rollup.BatchDataStore(opts, new(big.Int).SetUint64(lastFinalized+1))
	if err != nil {
		return 0, fmt.Errorf("query batchDataStore(%d): %w", lastFinalized+1, err)
	}
	if data.OriginTimestamp == nil || !data.OriginTimestamp.IsUint64() {
		return 0, fmt.Errorf("batchDataStore(%d) has no usable originTimestamp", lastFinalized+1)
	}
	committedAt := data.OriginTimestamp.Uint64()

	lo, hi := uint64(0), confirmedL1
	for lo < hi {
		if err := ctx.Err(); err != nil {
			return 0, err
		}
		mid := lo + (hi-lo)/2
		header, err := d.l1Client.HeaderByNumber(ctx, new(big.Int).SetUint64(mid))
		if err != nil {
			return 0, fmt.Errorf("read L1 header %d: %w", mid, err)
		}
		if header.Time >= committedAt {
			hi = mid
		} else {
			lo = mid + 1
		}
	}
	return lo, nil
}

// batchRootDivergence is the verdict of verifyBatchRoots when the roots of a
// commit differ from the local chain. It unwraps to ErrBatchVerifyDivergence.
type batchRootDivergence struct {
	l1StateRoot         common.Hash
	localStateRoot      common.Hash
	l1WithdrawalRoot    common.Hash
	localWithdrawalRoot common.Hash
}

func (e *batchRootDivergence) Error() string {
	return fmt.Sprintf("root mismatch: stateRoot(l1=%s, local=%s) withdrawalRoot(l1=%s, local=%s): %v",
		e.l1StateRoot.Hex(), e.localStateRoot.Hex(),
		e.l1WithdrawalRoot.Hex(), e.localWithdrawalRoot.Hex(),
		ErrBatchVerifyDivergence)
}

func (e *batchRootDivergence) Unwrap() error {
	return ErrBatchVerifyDivergence
}
