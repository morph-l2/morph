package derivation

import (
	"context"
	"fmt"
	"math/big"

	"github.com/morph-l2/go-ethereum/common"

	"morph-l2/node/db"
)

// SPEC-005 §4.7.6 L1 reorg detection.
//
// derivation persists the (number, hash) of every L1 block it has scanned for
// commit batch logs (via recordL1Blocks at the end of each successful poll).
// The next poll cycle calls detectReorg first; if any of the last
// reorgCheckDepth saved blocks no longer matches the live L1 hash, the
// earliest divergence height is returned and handleL1Reorg rewinds the
// derivation cursor + clears stale records.
//
// This is always-on regardless of the --derivation.confirmations setting.
// At the fixed-depth default it is load-bearing; when an operator sets
// confirmations=finalized, L1 finalized doesn't reorg by Ethereum consensus
// assumption, so detectReorg's fast path always returns (no reorg) at one L1
// RPC per poll. Neither case diverges in code path.
//
// L1 reorg does NOT directly trigger an L2 chain rollback in this PR. The
// L2 rollback executor (verifyBlockContext + halted state machine +
// rollbackLocalChain) is out of SPEC-005 scope (§3 non-goals). When a
// reorg replaces a committed batch with different content, derivation will
// re-derive on the next poll: if the L2 blocks come out identical (the
// common case -- same calldata, deterministic decoder), nothing further
// happens; if they differ, the roots committed on L1 no longer match the local
// chain, which fault detection (fault_detection.go) reports when it is on.
// Derivation itself does not stop on a root mismatch.

// detectReorg checks recent L1 blocks for hash mismatches indicating a reorg.
// Returns the earliest L1 height where a mismatch was found, or nil if
// none.
//
// Optimisation: checks the newest saved block first. If it matches, there
// is no reorg (1 RPC call in the common case). Only when the newest block
// mismatches does it do a full oldest-to-newest scan to find the earliest
// divergence point.
func (d *Derivation) detectReorg(ctx context.Context) (*uint64, error) {
	latestDerivation := d.db.ReadLatestDerivationL1Height()
	if latestDerivation == nil {
		return nil, nil
	}

	checkFrom := d.startHeight
	if *latestDerivation > d.reorgCheckDepth && (*latestDerivation-d.reorgCheckDepth) > checkFrom {
		checkFrom = *latestDerivation - d.reorgCheckDepth
	}

	savedBlocks := d.db.ReadDerivationL1BlockRange(checkFrom, *latestDerivation)
	if len(savedBlocks) == 0 {
		return nil, nil
	}

	// Fast path: check the newest block first. If it matches, no reorg occurred.
	newest := savedBlocks[len(savedBlocks)-1]
	newestHeader, err := d.l1Client.HeaderByNumber(ctx, big.NewInt(int64(newest.Number)))
	if err != nil {
		return nil, fmt.Errorf("failed to get L1 header at %d: %w", newest.Number, err)
	}
	if newestHeader.Hash() == common.BytesToHash(newest.Hash[:]) {
		return nil, nil
	}

	// Slow path: reorg detected. Scan oldest-to-newest to find the earliest
	// divergence so handleL1Reorg can rewind only the affected window.
	for i := 0; i < len(savedBlocks); i++ {
		block := savedBlocks[i]
		header, err := d.l1Client.HeaderByNumber(ctx, big.NewInt(int64(block.Number)))
		if err != nil {
			return nil, fmt.Errorf("failed to get L1 header at %d: %w", block.Number, err)
		}
		savedHash := common.BytesToHash(block.Hash[:])
		if header.Hash() != savedHash {
			d.logger.Info("L1 block hash mismatch detected",
				"height", block.Number,
				"savedHash", savedHash.Hex(),
				"currentHash", header.Hash().Hex(),
			)
			return &block.Number, nil
		}
	}
	return nil, nil
}

// handleL1Reorg responds to a reorg detected at the given L1 height. It is a
// thin wrapper around rewindAndReset chosen so the call site reads as the
// reorg-handling phase of derivationBlock.
func (d *Derivation) handleL1Reorg(reorgAtL1Height uint64) error {
	d.logger.Info("L1 reorg detected, cleaning DB records and restarting derivation from reorg point",
		"reorgAtL1Height", reorgAtL1Height)
	d.rewindAndReset(reorgAtL1Height)
	return nil
}

// rewindAndReset rewinds the derivation L1 cursor to (rewindToL1Height - 1),
// clears any saved L1 block hashes at or above rewindToL1Height, and resets
// the tag advancer's safe head. Used by:
//
//   - handleL1Reorg, after detectReorg finds an L1 hash divergence
//   - finalizer's canonicality check, when the local L2 client's safe block
//     hash no longer matches what tagAdvancer recorded
//
// Both situations are recovered by the same op-stack-style "reset to a known
// good parent and re-derive forward" pattern: the next derivationBlock poll
// re-fetches L1 commit batch logs from the rewound cursor, re-runs Path A or
// local verify verification, and re-populates safe via advanceSafe.
//
// L2 chain rollback is intentionally NOT performed here -- the same commit
// tx typically gets re-included with identical content, so L2 blocks remain
// valid. If they don't, the committed roots differ from the local ones, which
// fault detection reports when it is on (SPEC-005 §3 non-goal).
//
// With fault detection running, the fault records of commits above the new
// cursor are dropped in the same write and judged again on replay.
//
// finalized is intentionally NOT cleared -- L1 finalized is monotonic, so
// the previous finalized value remains valid.
func (d *Derivation) rewindAndReset(rewindToL1Height uint64) {
	if rewindToL1Height < d.startHeight {
		rewindToL1Height = d.startHeight
	}

	d.db.DeleteDerivationL1BlocksFrom(rewindToL1Height)

	var cursor uint64
	if rewindToL1Height > 0 {
		cursor = rewindToL1Height - 1
	}
	// Batch records describe batches the cursor has passed, so the ones at or
	// above the rewind point go with it; re-derivation records them again.
	// Dropped in the same write as the cursor: a crash in between must not
	// leave the cursor ahead of a batch that has no record.
	batches := d.db.ReadDerivationBatches()
	kept := len(batches)
	for kept > 0 && batches[kept-1].L1BlockNumber >= rewindToL1Height {
		kept--
	}
	// nil leaves the batch records as they are.
	var keptBatches []*db.DerivationBatch
	if kept < len(batches) {
		keptBatches = batches[:kept]
	}
	switch {
	case d.faultDetector != nil:
		// Fault records of commits above the new cursor may belong to L1
		// blocks that no longer exist. They go in the same write as the
		// cursor and are judged again when the range is replayed. The local
		// roots stay: replay overwrites them.
		d.faultDetector.dropAfterL1(cursor)
		d.db.WriteDerivationProgressWithFaults(cursor, keptBatches, d.faultDetector.pendingUpdate())
		d.reportFirstFaultyBatch()
	case keptBatches != nil:
		d.db.WriteDerivationProgress(cursor, keptBatches)
	default:
		d.db.WriteLatestDerivationL1Height(cursor)
	}

	if d.tagAdvancer != nil {
		safeMax := d.tagAdvancer.SafeMaxBatchIndex()
		if safeMax > 0 {
			d.tagAdvancer.reset(safeMax - 1)
		} else {
			d.tagAdvancer.reset(0)
		}
	}
}

// recordL1Blocks saves L1 block hashes for reorg detection, called at the
// end of a successful poll cycle. Returns an error if any header fetch
// fails -- the caller must NOT advance the derivation cursor in that case
// to avoid permanent gaps in the L1 hash record (which would defeat
// detection).
func (d *Derivation) recordL1Blocks(ctx context.Context, from, to uint64) error {
	for h := from; h <= to; h++ {
		header, err := d.l1Client.HeaderByNumber(ctx, big.NewInt(int64(h)))
		if err != nil {
			return fmt.Errorf("failed to get L1 header at %d: %w", h, err)
		}

		var hashBytes [32]byte
		copy(hashBytes[:], header.Hash().Bytes())

		d.db.WriteDerivationL1Block(&db.DerivationL1Block{
			Number: h,
			Hash:   hashBytes,
		})
	}
	return nil
}
