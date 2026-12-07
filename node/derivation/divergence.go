package derivation

import (
	"context"
	"fmt"
	"math/big"
	"sort"

	"github.com/morph-l2/go-ethereum/accounts/abi/bind"
	"github.com/morph-l2/go-ethereum/common"
	eth "github.com/morph-l2/go-ethereum/core/types"

	"morph-l2/node/db"
)

// Tracking of committed batches whose roots diverge from the local chain.
//
// The local node is taken to be honest and blob contents to be valid, so a
// root mismatch means the commit on L1 is wrong. Derivation does not stop on
// it: the blocks are determined by the blob alone, and stopping would only
// delay the node for the length of a challenge. What matters instead is to
// say precisely which batch a challenger has to challenge.
//
// That is the first divergent commit that is still valid on L1 and not yet
// finalized, and not every divergent commit seen: Rollup runs one challenge
// at a time, reverting a batch reverts everything after it, and the batches
// after a wrong one are built on its wrong state root anyway.
//
// The list is persisted, because the L1 cursor keeps moving and a restart
// must not lose a batch that still has to be challenged.

// recordBatchVerdict updates the divergent list with the outcome of verifying
// one commit. divergence is nil when the roots of the commit match the local
// chain.
//
// A commit of batch index i can only land once every earlier commit with an
// index >= i has been reverted, so the entries at or above i are stale either
// way and are dropped first.
func (d *Derivation) recordBatchVerdict(lg eth.Log, batchInfo *BatchInfo, lastHeader *eth.Header, divergence *batchRootDivergence) {
	batches := d.db.ReadDerivationDivergentBatches()
	kept := batches[:0]
	for _, b := range batches {
		if b.BatchIndex < batchInfo.batchIndex {
			kept = append(kept, b)
		}
	}
	if divergence == nil {
		if len(kept) != len(batches) {
			d.logger.Info("divergent batch superseded by a commit whose roots match the local chain",
				"batchIndex", batchInfo.batchIndex, "txHash", lg.TxHash, "l1BlockNumber", lg.BlockNumber)
			d.storeDivergentBatches(kept)
		}
		return
	}

	entry := &db.DerivationDivergentBatch{
		BatchIndex:          batchInfo.batchIndex,
		TxHash:              lg.TxHash,
		L1BlockNumber:       lg.BlockNumber,
		LastL2BlockNumber:   lastHeader.Number.Uint64(),
		L1StateRoot:         divergence.l1StateRoot,
		L1WithdrawalRoot:    divergence.l1WithdrawalRoot,
		LocalStateRoot:      divergence.localStateRoot,
		LocalWithdrawalRoot: divergence.localWithdrawalRoot,
	}
	if len(lg.Topics) > 2 {
		// CommitBatch(batchIndex indexed, batchHash indexed).
		entry.BatchHash = lg.Topics[2]
	}
	kept = append(kept, entry)
	sort.SliceStable(kept, func(i, j int) bool { return kept[i].BatchIndex < kept[j].BatchIndex })
	d.storeDivergentBatches(kept)
}

// refreshDivergentBatches drops the entries a challenger can no longer act
// on, then reports the first remaining one.
//
// An entry is dropped when Rollup no longer holds its batch hash (the commit
// was reverted) or when its batch index is finalized (the challenge window is
// over). Both are read at the confirmed L1 height derivation works from, so
// that a revert which is later reorged out does not hide a batch. It runs
// after every poll, including polls that stopped early.
func (d *Derivation) refreshDivergentBatches(ctx context.Context) {
	batches := d.db.ReadDerivationDivergentBatches()
	if len(batches) == 0 {
		d.metrics.SetDivergentBatches(0, 0)
		return
	}
	confirmedL1, err := d.getLatestConfirmedBlockNumber(ctx)
	if err != nil {
		d.logger.Error("refresh divergent batches: read confirmed L1 height failed; keeping the list as is", "err", err)
		d.reportDivergentBatches(batches)
		return
	}
	opts := &bind.CallOpts{Context: ctx, BlockNumber: new(big.Int).SetUint64(confirmedL1)}
	lastFinalized, err := d.rollup.LastFinalizedBatchIndex(opts)
	if err != nil {
		d.logger.Error("refresh divergent batches: query lastFinalizedBatchIndex failed; keeping the list as is", "err", err)
		d.reportDivergentBatches(batches)
		return
	}

	kept := batches[:0]
	for _, b := range batches {
		if lastFinalized.IsUint64() && b.BatchIndex <= lastFinalized.Uint64() {
			d.logger.Error("divergent batch was finalized on L1 without being corrected",
				divergentBatchLogFields(b)...)
			continue
		}
		batchHash := common.Hash(b.BatchHash)
		if batchHash != (common.Hash{}) {
			onChain, err := d.rollup.CommittedBatches(opts, new(big.Int).SetUint64(b.BatchIndex))
			if err != nil {
				d.logger.Error("refresh divergent batches: query committedBatches failed; keeping the entry",
					"batchIndex", b.BatchIndex, "err", err)
			} else if common.Hash(onChain) != batchHash {
				d.logger.Info("divergent batch is no longer the committed batch on L1 (reverted)",
					divergentBatchLogFields(b)...)
				continue
			}
		}
		kept = append(kept, b)
	}
	if len(kept) != len(batches) {
		d.storeDivergentBatches(kept)
	}
	d.reportDivergentBatches(kept)
}

// dropDivergentBatchesFromL1 removes entries recorded from L1 blocks at or
// above height. It is called when the L1 cursor is rewound: those blocks are
// derived again and the entries are recreated if they still apply.
func (d *Derivation) dropDivergentBatchesFromL1(height uint64) {
	batches := d.db.ReadDerivationDivergentBatches()
	kept := batches[:0]
	for _, b := range batches {
		if b.L1BlockNumber < height {
			kept = append(kept, b)
		}
	}
	if len(kept) != len(batches) {
		d.storeDivergentBatches(kept)
	}
}

func (d *Derivation) storeDivergentBatches(batches []*db.DerivationDivergentBatch) {
	d.db.WriteDerivationDivergentBatches(batches)
	if len(batches) == 0 {
		d.metrics.SetDivergentBatches(0, 0)
		return
	}
	d.metrics.SetDivergentBatches(batches[0].BatchIndex, len(batches))
}

// FirstDivergentBatch returns the batch a challenger should challenge: the
// lowest batch index whose commit on L1 diverges from the local chain, is
// still the committed batch and is not finalized. It returns nil when there
// is none.
func (d *Derivation) FirstDivergentBatch() *db.DerivationDivergentBatch {
	batches := d.db.ReadDerivationDivergentBatches()
	if len(batches) == 0 {
		return nil
	}
	return batches[0]
}

func (d *Derivation) reportDivergentBatches(batches []*db.DerivationDivergentBatch) {
	if len(batches) == 0 {
		d.metrics.SetDivergentBatches(0, 0)
		return
	}
	d.metrics.SetDivergentBatches(batches[0].BatchIndex, len(batches))
	d.logger.Error("first divergent batch on L1: committed roots differ from the local chain",
		append(divergentBatchLogFields(batches[0]), "divergentBatches", len(batches))...)
}

func divergentBatchLogFields(b *db.DerivationDivergentBatch) []interface{} {
	return []interface{}{
		"batchIndex", b.BatchIndex,
		"batchHash", common.Hash(b.BatchHash).Hex(),
		"txHash", common.Hash(b.TxHash).Hex(),
		"l1BlockNumber", b.L1BlockNumber,
		"lastL2BlockNumber", b.LastL2BlockNumber,
		"l1StateRoot", common.Hash(b.L1StateRoot).Hex(),
		"localStateRoot", common.Hash(b.LocalStateRoot).Hex(),
		"l1WithdrawalRoot", common.Hash(b.L1WithdrawalRoot).Hex(),
		"localWithdrawalRoot", common.Hash(b.LocalWithdrawalRoot).Hex(),
	}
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
