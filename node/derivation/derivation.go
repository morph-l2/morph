package derivation

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"math/big"
	"time"

	"github.com/morph-l2/go-ethereum"
	"github.com/morph-l2/go-ethereum/accounts/abi"
	"github.com/morph-l2/go-ethereum/accounts/abi/bind"
	"github.com/morph-l2/go-ethereum/common"
	eth "github.com/morph-l2/go-ethereum/core/types"
	"github.com/morph-l2/go-ethereum/crypto"
	geth "github.com/morph-l2/go-ethereum/eth"
	"github.com/morph-l2/go-ethereum/ethclient"
	"github.com/morph-l2/go-ethereum/ethclient/authclient"
	"github.com/morph-l2/go-ethereum/rpc"
	tmlog "github.com/tendermint/tendermint/libs/log"
	tmnode "github.com/tendermint/tendermint/node"
	"github.com/tendermint/tendermint/upgrade"

	"morph-l2/bindings/bindings"
	"morph-l2/bindings/predeploys"
	nodecommon "morph-l2/node/common"
	"morph-l2/node/db"
	"morph-l2/node/sync"
	"morph-l2/node/types"
)

var (
	RollupEventTopic     = "CommitBatch(uint256,bytes32)"
	RollupEventTopicHash = crypto.Keccak256Hash([]byte(RollupEventTopic))
)

type Derivation struct {
	ctx                   context.Context
	node                  *tmnode.Node
	syncer                *sync.Syncer
	l1Client              *ethclient.Client
	RollupContractAddress common.Address
	confirmations         rpc.BlockNumber
	l2Client              *types.RetryableClient
	logger                tmlog.Logger
	rollup                *bindings.Rollup
	metrics               *Metrics
	l1BeaconClient        *FallbackBeaconClient
	L2ToL1MessagePasser   *bindings.L2ToL1MessagePasser

	rollupABI             *abi.ABI
	preSubmitterRollupABI *abi.ABI
	legacyRollupABI       *abi.ABI // before remove skipMap
	beforeMoveBlockCtxABI *abi.ABI

	db Database

	cancel context.CancelFunc

	startHeight         uint64
	baseHeight          uint64
	fetchBlockRange     uint64
	pollInterval        time.Duration
	logProgressInterval time.Duration
	verifyMode          string // SPEC-005 section 4.2: "layer1" or "local" (default); bound at startup, never switches.
	reorgCheckDepth     uint64 // SPEC-005 section 4.7.6: how far back to scan for L1 hash divergence each poll.
	// batchRetentionBlocks is how many of the most recently derived L2 blocks
	// stay covered by retained batch records; see l2_block_loss.go.
	batchRetentionBlocks uint64

	// faultDetection is --derivation.fault-detection (on by default).
	// faultDetector is nil while detection is off or not yet initialized; see
	// fault_detection.go.
	faultDetection bool
	faultDetector  *FaultDetector

	// lastObservedL2Latest caches the L2 head observed at the previous
	// derivationBlock pull, used by the Path B entry-point dispatcher
	// to tell scenario C (sequencer stopped → fillGap) from scenario D
	// (sequencer alive, P2P still catching up → wait for next poll).
	// Updated once per pull at the top of derivationBlock.
	lastObservedL2Latest uint64

	tagAdvancer *tagAdvancer

	stop chan struct{}
}

type DeployContractBackend interface {
	bind.DeployBackend
	bind.ContractBackend
	ethereum.ChainReader
	ethereum.TransactionReader
}

// NewDerivationClient takes a shared l1Client owned by main.go. See
// sync.NewSyncer for rationale — every L1-touching component in this
// process shares one connection pool / retry / metrics surface.
func NewDerivationClient(ctx context.Context, cfg *Config, syncer *sync.Syncer, db Database, rollup *bindings.Rollup, l1Client *ethclient.Client, node *tmnode.Node, logger tmlog.Logger) (*Derivation, error) {
	if l1Client == nil {
		return nil, errors.New("l1Client cannot be nil")
	}

	aClient, err := authclient.DialContext(context.Background(), cfg.L2.EngineAddr, cfg.L2.JwtSecret)
	if err != nil {
		return nil, err
	}
	eClient, err := ethclient.Dial(cfg.L2.EthAddr)
	if err != nil {
		return nil, err
	}

	msgPasser, err := bindings.NewL2ToL1MessagePasser(predeploys.L2ToL1MessagePasserAddr, eClient)
	if err != nil {
		return nil, err
	}
	rollupAbi, err := bindings.RollupMetaData.GetAbi()
	if err != nil {
		return nil, err
	}
	preSubmitterRollupAbi, err := types.PreSubmitterRollupMetaData.GetAbi()
	if err != nil {
		return nil, err
	}
	legacyRollupAbi, err := types.LegacyRollupMetaData.GetAbi()
	if err != nil {
		return nil, err
	}
	beforeMoveBlockCtxAbi, err := types.BeforeMoveBlockCtxABI.GetAbi()
	if err != nil {
		return nil, err
	}
	ctx, cancel := context.WithCancel(ctx)
	logger = logger.With("module", "derivation")
	// Metrics register to prometheus.DefaultRegisterer; the HTTP endpoint
	// itself is started once at the top level (cmd/node/main.go) so every
	// verify-mode and sequencer-mode produces exactly one /metrics URL.
	metrics := PrometheusMetrics("morphnode")
	l1BeaconClient := NewFallbackBeaconClient(cfg.BeaconRpcList(), logger, metrics)

	l2Client := types.NewRetryableClient(aClient, eClient, logger)
	tagAdv := newTagAdvancer(l2Client, metrics, logger)

	d := &Derivation{
		ctx:                   ctx,
		node:                  node,
		db:                    db,
		l1Client:              l1Client,
		syncer:                syncer,
		rollup:                rollup,
		rollupABI:             rollupAbi,
		preSubmitterRollupABI: preSubmitterRollupAbi,
		legacyRollupABI:       legacyRollupAbi,
		beforeMoveBlockCtxABI: beforeMoveBlockCtxAbi,
		logger:                logger,
		RollupContractAddress: cfg.RollupContractAddress,
		confirmations:         cfg.L1.Confirmations,
		l2Client:              l2Client,
		cancel:                cancel,
		stop:                  make(chan struct{}),
		startHeight:           cfg.StartHeight,
		baseHeight:            cfg.BaseHeight,
		fetchBlockRange:       cfg.FetchBlockRange,
		pollInterval:          cfg.PollInterval,
		logProgressInterval:   cfg.LogProgressInterval,
		verifyMode:            cfg.VerifyMode,
		reorgCheckDepth:       cfg.ReorgCheckDepth,
		batchRetentionBlocks:  cfg.BatchRetentionBlocks,
		faultDetection:        cfg.FaultDetection,
		tagAdvancer:           tagAdv,
		metrics:               metrics,
		l1BeaconClient:        l1BeaconClient,
		L2ToL1MessagePasser:   msgPasser,
	}

	logFaultDetectionMode(logger, cfg.FaultDetection)
	// Rollup events are not followed while fault detection is off, so state
	// left by an earlier run would be stale. Deleting it makes the next run
	// with detection on initialize from scratch.
	if !cfg.FaultDetection {
		db.DeleteFaultDetectionState()
	}
	resetDerivationCursor(db, logger, cfg.ResetL1Height)
	d.loadFaultDetector()

	// First-run startHeight default: when DB has no derivation cursor and no
	// startHeight was configured (CLI/env or network preset), pin to the
	// latest L1 confirmed block via the same path derivationBlock uses, so
	// StartHeight can never exceed `latest` on the first poll.
	if db.ReadLatestDerivationL1Height() == nil && d.startHeight == 0 {
		blockNumber, err := d.getLatestConfirmedBlockNumber(ctx)
		if err != nil {
			return nil, fmt.Errorf("failed to fetch L1 confirmed block number for default derivation startHeight: %w", err)
		}
		logger.Info("derivation startHeight defaulted to latest L1 confirmed block", "height", blockNumber, "confirmations", d.confirmations)
		d.startHeight = blockNumber
	}
	// First-run baseHeight default: baseHeight is the L2 height below which
	// stateRoot checks are skipped (snapshot-imported nodes set this to the
	// snapshot height). When unset, pin to the current L2 head so derivation
	// only verifies blocks it actually produces from this point forward —
	// otherwise it would re-verify historical blocks against an empty rollup
	// cursor and fail.
	if d.baseHeight == 0 {
		l2Number, err := d.l2Client.BlockNumber(ctx)
		if err != nil {
			return nil, fmt.Errorf("failed to fetch l2 block number: %w", err)
		}
		d.baseHeight = l2Number
	}

	return d, nil
}

// resetDerivationCursor applies --derivation.reset-l1-height: it overwrites
// the persisted L1 cursor before derivation starts, so the first poll scans
// from resetTo+1. This is the manual way out when the execution client is
// behind the cursor by more than the retained batch records cover. Apart from
// fault detection records above the new cursor, nothing else is touched;
// re-derivation skips the blocks the execution client has. Zero means the flag
// is not set.
func resetDerivationCursor(db Database, logger tmlog.Logger, resetTo uint64) {
	if resetTo == 0 {
		return
	}
	var previous any = "unset"
	if cursor := db.ReadLatestDerivationL1Height(); cursor != nil {
		previous = *cursor
	}
	writeResetCursor(db, resetTo)
	logger.Error("derivation L1 cursor reset by --derivation.reset-l1-height; "+
		"remove the flag now, otherwise every restart resets the cursor again",
		"previous", previous, "cursor", resetTo)
}

func (d *Derivation) Start() {
	// Single-goroutine design: the SPEC-005 finalizer step runs at the end
	// of each derivationBlock iteration (see finalizer.go::finalizerTick).
	// Folded into the main loop so the cursor-rewind recovery paths
	// (handleL1Reorg + finalizerTick canonicality fail) don't race with
	// each other on the L1 cursor / tagAdvancer.
	go func() {
		d.syncer.Start()
		t := time.NewTicker(d.pollInterval)
		defer t.Stop()

		for {
			// don't wait for ticker during startup
			d.derivationBlock(d.ctx)
			d.finalizerTick()

			select {
			case <-d.ctx.Done():
				d.logger.Error("derivation node Unexpected exit")
				close(d.stop)
				return
			case <-t.C:
				continue
			}
		}
	}()
}

func (d *Derivation) Stop() {
	if d == nil {
		return
	}

	d.logger.Info("stopping derivation service")

	if d.cancel != nil {
		d.cancel()
	}
	<-d.stop
	d.logger.Info("derivation service is stopped")
}

func (d *Derivation) derivationBlock(ctx context.Context) {
	// SPEC-005 §4.7.6: check for an L1 reorg before processing any new logs.
	// The scan is a no-op when --derivation.confirmations=finalized (L1
	// finalized doesn't reorg by Ethereum consensus assumption) and
	// load-bearing when configured below finalized; the gate is intentionally
	// absent so behavior is uniform across configs.
	if reorgAt, err := d.detectReorg(ctx); err != nil {
		d.logger.Error("L1 reorg detection failed; skipping this poll", "err", err)
		return
	} else if reorgAt != nil {
		if err := d.handleL1Reorg(*reorgAt); err != nil {
			d.logger.Error("handle L1 reorg failed", "err", err)
		}
		// Don't process further this cycle: cursor was rewound, let the next
		// poll re-fetch from the new starting point. Avoids recording
		// potentially-still-unstable L1 hashes if the chain is mid-reorg.
		return
	}

	latestDerivation := d.db.ReadLatestDerivationL1Height()
	latest, err := d.getLatestConfirmedBlockNumber(d.ctx)
	if err != nil {
		d.logger.Error("get latest block number failed", "err", err)
		return
	}
	var start uint64
	if latestDerivation == nil {
		start = d.startHeight
	} else {
		start = *latestDerivation + 1
	}
	end := latest
	if latest < start {
		d.logger.Info("latest less than start", "latest", latest, "start", start)
		return
	} else if latest-start >= d.fetchBlockRange {
		end = start + d.fetchBlockRange
	}
	d.logger.Info("derivation start pull rollupData form l1", "startBlock", start, "end", end)
	logs, err := d.fetchRollupLog(ctx, start, end, d.faultDetector != nil)
	if err != nil {
		d.logger.Error("eth_getLogs failed", "err", err)
		return
	}
	latestBatchIndex, err := d.rollup.LastCommittedBatchIndex(nil)
	if err != nil {
		d.logger.Error("query rollup latestCommitted batch Index failed", "err", err)
		return
	}
	d.metrics.SetLatestBatchIndex(latestBatchIndex.Uint64())
	d.logger.Info("fetched rollup tx", "txNum", len(logs), "latestBatchIndex", latestBatchIndex)

	// SPEC-005 §4.3 Path B entry-point: snapshot L2 latest once before the
	// per-batch loop so all batches in this pull share the same alive-vs-
	// stopped verdict. Captured here (rather than at the top of
	// derivationBlock) so it's fresh past the L1 prep RPCs above and lives
	// next to its only consumer below. Read before any deriveForce write
	// so fillGap's own writes can't pollute the comparison for subsequent
	// batches in the same pull.
	currentL2Latest, err := d.l2Client.BlockNumber(d.ctx)
	if err != nil {
		d.logger.Error("local verify: read L2 latest failed; skipping this poll", "err", err)
		return
	}
	l2Grew := currentL2Latest > d.lastObservedL2Latest
	d.lastObservedL2Latest = currentL2Latest

	// Layer1 mode has no second block source, so an execution client that
	// came back below the derived head must be caught here, before the next
	// batch fails to connect. Local mode backfills missing blocks over P2P.
	if d.verifyMode == VerifyModeLayer1 && d.recoverL2BlockLoss(currentL2Latest) {
		return
	}

	// Batches derived in this poll, recorded together with the cursor advance.
	var derivedBatches []*db.DerivationBatch

	// Fault detection works on a copy that replaces the live detector only
	// when this poll commits. Nil when detection is off or not initialized.
	var faults *FaultDetector
	if d.faultDetector != nil {
		faults = d.faultDetector.clone()
	}
	// checkSkippedCommit judges a commit derivation skips (commitState or
	// another blobless commit). False means the poll must be retried.
	checkSkippedCommit := func(lg eth.Log) bool {
		if faults == nil {
			return true
		}
		if err := d.checkUnderivedCommit(ctx, faults, lg); err != nil {
			d.logger.Error("fault detection failed; skipping this poll", "txHash", lg.TxHash, "err", err)
			return false
		}
		return true
	}

	for _, lg := range logs {
		if faults != nil && d.applyRevertOrFinalize(faults, lg) {
			continue
		}
		var (
			batchInfo  *BatchInfo
			lastHeader *eth.Header
		)
		switch d.verifyMode {
		case VerifyModeLocal:
			batchInfo, err = d.fetchBatchInfoOutline(ctx, lg.TxHash, lg.BlockNumber)
			if err != nil {
				if errors.Is(err, types.ErrNotCommitBatchTx) {
					if !checkSkippedCommit(lg) {
						return
					}
					continue
				}
				d.logger.Error("fetch batch info outline failed", "err", err)
				return
			}
			d.logger.Info("local verify fetched batch metadata",
				"batchIndex", batchInfo.batchIndex,
				"version", batchInfo.version,
				"parentTotalL1Popped", batchInfo.parentTotalL1MessagePopped,
				"expectedBlobs", len(batchInfo.blobHashes),
				"txNonce", batchInfo.nonce, "txHash", batchInfo.txHash,
				"l1BlockNumber", batchInfo.l1BlockNumber, "firstL2BlockNumber", batchInfo.firstBlockNumber, "lastL2BlockNumber", batchInfo.lastBlockNumber)
			// SPEC-005 §4.3 Path B entry-point: scenario A/B/C/D dispatch.
			// One HeaderByNumber per batch — no inline retry / sleep. Cross-
			// poll growth (l2Grew, captured at the top of derivationBlock)
			// distinguishes scenario C/D when the header is missing.
			//   header present → A/B (rebuildBlob).
			//   header missing + l2Grew → D (alive, skip; next poll re-tries).
			//   header missing + !l2Grew → C (stopped; L1 blob fill-gap).
			lastHdr, hdrErr := d.l2Client.HeaderByNumber(ctx, big.NewInt(int64(batchInfo.lastBlockNumber)))
			if hdrErr != nil && !errors.Is(hdrErr, ethereum.NotFound) {
				d.logger.Error("local verify: HeaderByNumber for lastBlock failed",
					"batchIndex", batchInfo.batchIndex,
					"lastBlockNumber", batchInfo.lastBlockNumber,
					"err", hdrErr)
				return
			}
			if lastHdr == nil {
				// Pre-upgrade (pbft-era) blocks are held by geth but not tracked
				// at the node layer, so reconstructing them via L1 fill-gap derive
				// would diverge geth's height from the node's on restart. When such
				// a block is missing locally we wait for P2P/blocksync to backfill
				// instead of deriving. The upgrade boundary is timestamp-driven and
				// persisted in the upgrade package: while it is not yet known
				// (UpgradeBlockHeight < 0) IsUpgraded() returns false for every
				// height, so every missing block is treated as pre-upgrade and we
				// wait -- the safe default before the boundary is known.
				if !upgrade.IsUpgraded(int64(batchInfo.firstBlockNumber)) {
					d.logger.Info("local verify: batch firstBlockNumber is pre-upgrade; "+
						"waiting for P2P backfill instead of L1 derivation",
						"batchIndex", batchInfo.batchIndex,
						"firstBlockNumber", batchInfo.firstBlockNumber,
						"upgradeBlockHeight", upgrade.UpgradeBlockHeight())
					return
				}
				if l2Grew {
					// Abort the whole pull (don't advance the L1 cursor) so
					// the next poll re-fetches this batch's log and re-tries
					// once P2P has caught up. `continue` would skip past this
					// batch only to commit cursor advance at the end of
					// derivationBlock, leaving this batch's L1 log inside the
					// already-processed range and never derived.
					d.logger.Info("local verify: lastBlock missing but L2 head grew vs previous poll; aborting pull, will retry next poll (scenario D)",
						"batchIndex", batchInfo.batchIndex,
						"lastBlockNumber", batchInfo.lastBlockNumber,
						"l2Latest", currentL2Latest)
					return
				}
				// Scenario C: batch tip missing locally and L2 head flat across
				// polls (sequencer stopped, or node stuck on a fork below the
				// batch end). Pull the real batch and let deriveForce reconcile
				// in one pass — verify present blocks, append the missing tail,
				// then advance.
				d.logger.Info("local verify: lastBlock missing and L2 head flat across polls; reconciling batch from L1 (scenario C)",
					"batchIndex", batchInfo.batchIndex,
					"lastBlockNumber", batchInfo.lastBlockNumber,
					"l2Latest", currentL2Latest)
				batchInfoFull, fetchErr := d.fetchRollupDataByTxHash(lg.TxHash, lg.BlockNumber)
				if fetchErr != nil {
					if errors.Is(fetchErr, types.ErrNotCommitBatchTx) {
						continue
					}
					d.logger.Error("local verify reconcile: fetch real batch failed",
						"batchIndex", batchInfo.batchIndex, "error", fetchErr)
					return
				}

				// Quiesce blocksync + broadcast reactors via withReactorsQuiesced
				// so the deferred Start runs whether deriveForce succeeds
				// or fails — without it, a deriveForce error would leave
				// reactors stopped indefinitely (Stop is idempotent on
				// retry, but Start is never reached).
				err = d.withReactorsQuiesced(batchInfo.batchIndex, func() error {
					var derErr error
					lastHeader, derErr = d.deriveForce(batchInfoFull)
					return derErr
				})
				if err != nil {
					d.logger.Error("local verify reconcile: derive failed",
						"batchIndex", batchInfo.batchIndex, "error", err)
					return
				}

				d.metrics.SetL2DeriveHeight(lastHeader.Number.Uint64())
				d.metrics.SetSyncedBatchIndex(batchInfo.batchIndex)
				break
			}

			rebuilt, err := d.rebuildBlob(ctx, batchInfo)
			if err != nil {
				d.logger.Error("rebuildBlob failed", "err", err)
				return
			}
			lastHeader, err = d.fetchLocalLastHeader(ctx, batchInfo)
			if err != nil {
				d.logger.Error("local verify local last-header fetch failed", "batchIndex", batchInfo.batchIndex, "error", err)
				return
			}
			for i := range rebuilt {
				if rebuilt[i] != batchInfo.blobHashes[i] {
					d.logger.Info("blob hash mismatch; triggering self-heal reorg",
						"batchIndex", batchInfo.batchIndex,
						"expected", batchInfo.blobHashes[i].Hex(),
						"rebuilt", rebuilt[i].Hex())

					batchInfoFull, fetchErr := d.fetchRollupDataByTxHash(lg.TxHash, lg.BlockNumber)
					if fetchErr != nil {
						d.logger.Error("local verify self-heal: fetch real batch failed",
							"batchIndex", batchInfo.batchIndex, "error", fetchErr)
						return
					}

					// Quiesce blocksync + broadcast reactors via withReactorsQuiesced
					// so the deferred Start runs whether deriveForce succeeds
					// or fails — without it, a deriveForce error would leave
					// reactors stopped indefinitely.
					err = d.withReactorsQuiesced(batchInfo.batchIndex, func() error {
						var derErr error
						lastHeader, derErr = d.deriveForce(batchInfoFull)
						return derErr
					})
					if err != nil {
						d.logger.Error("local verify self-heal: derive failed",
							"batchIndex", batchInfo.batchIndex, "error", err)
						return
					}
					break
				}
			}

			d.metrics.SetL2DeriveHeight(batchInfo.lastBlockNumber)
			d.metrics.SetSyncedBatchIndex(batchInfo.batchIndex)
		case VerifyModeLayer1:
			batchInfo, err = d.fetchRollupDataByTxHash(lg.TxHash, lg.BlockNumber)
			if err != nil {
				if errors.Is(err, types.ErrNotCommitBatchTx) {
					if !checkSkippedCommit(lg) {
						return
					}
					continue
				}
				d.logger.Error("fetch batch info failed", "txHash", lg.TxHash, "blockNumber", lg.BlockNumber, "error", err)
				return
			}
			d.logger.Info("fetch rollup transaction success", "txNonce", batchInfo.nonce, "txHash", batchInfo.txHash,
				"l1BlockNumber", batchInfo.l1BlockNumber, "firstL2BlockNumber", batchInfo.firstBlockNumber, "lastL2BlockNumber", batchInfo.lastBlockNumber)
			lastHeader, err = d.derive(batchInfo)
			if err != nil {
				d.logger.Error("derive blocks interrupt", "error", err)
				return
			}
			d.logger.Info("batch derivation complete", "batch_index", batchInfo.batchIndex, "currentBatchEndBlock", lastHeader.Number.Uint64())
			derivedBatches = append(derivedBatches, &db.DerivationBatch{
				L1BlockNumber:    batchInfo.l1BlockNumber,
				BatchIndex:       batchInfo.batchIndex,
				FirstBlockNumber: batchInfo.firstBlockNumber,
				LastBlockNumber:  batchInfo.lastBlockNumber,
			})
			d.metrics.SetL2DeriveHeight(lastHeader.Number.Uint64())
			d.metrics.SetSyncedBatchIndex(batchInfo.batchIndex)
		default:
			// Unreachable: validateAndDefaultVerifyMode rejects unknown values
			// at startup and normalises empty to DefaultVerifyMode (local).
			// If we get here it's a programming error -- a new mode added to
			// the constant set without a switch arm. Fail loud rather than
			// silently fall through to stale semantics.
			d.logger.Error("unknown verifyMode reached derivationBlock; refusing to process batch", "verifyMode", d.verifyMode)
			return
		}

		if lastHeader.Number.Uint64() <= d.baseHeight {
			continue
		}
		d.metrics.SetL1SyncHeight(lg.BlockNumber)

		// SPEC-005 section 4.7.3: a content-verified batch advances safe.
		// The roots the commit declares do not gate this: they are judged
		// by fault detection below, which reports a mismatch without
		// stopping derivation.
		d.tagAdvancer.advanceSafe(d.ctx, batchInfo.batchIndex, lastHeader)

		if faults != nil {
			if err := d.checkDerivedCommit(ctx, faults, lg, batchInfo, lastHeader); err != nil {
				d.logger.Error("fault detection failed; skipping this poll", "batchIndex", batchInfo.batchIndex, "err", err)
				return
			}
		}
	}

	// SPEC-005 §4.7.6: record this poll's L1 block hashes so the next poll
	// can detect a reorg. Failure here must NOT advance the cursor -- a gap
	// in the recorded hashes would defeat detection across that gap.
	if err := d.recordL1Blocks(ctx, start, end); err != nil {
		d.logger.Error("recordL1Blocks failed; skipping cursor advance, will retry next poll", "err", err)
		return
	}

	// Fault detection starts at the first poll that reaches the confirmed L1
	// head: initialization reads the Rollup contract as of this poll's last
	// block, which an L1 node without archive state only serves near the head.
	if d.faultDetection && faults == nil && end == latest {
		faults, err = d.initFaultDetector(ctx, end)
		if err != nil {
			d.logger.Error("fault detection initialization failed; skipping cursor advance, will retry next poll", "err", err)
			return
		}
	}

	d.commitProgress(end, derivedBatches, faults)
	d.metrics.SetL1SyncHeight(end)
	d.logger.Info("write latest derivation l1 height success", "l1BlockNumber", end)
}

// fetchRollupLog returns the CommitBatch logs in [from, to]. With
// withRevertAndFinalize, as fault detection needs, the same query also returns
// the RevertBatch and FinalizeBatch logs; the result is in L1 log order either
// way.
func (d *Derivation) fetchRollupLog(ctx context.Context, from, to uint64, withRevertAndFinalize bool) ([]eth.Log, error) {
	events := []common.Hash{RollupEventTopicHash}
	if withRevertAndFinalize {
		events = append(events, revertBatchEventTopicHash, finalizeBatchEventTopicHash)
	}
	query := ethereum.FilterQuery{
		FromBlock: big.NewInt(0).SetUint64(from),
		ToBlock:   big.NewInt(0).SetUint64(to),
		Addresses: []common.Address{
			d.RollupContractAddress,
		},
		Topics: [][]common.Hash{events},
	}
	return d.l1Client.FilterLogs(ctx, query)
}

func (d *Derivation) fetchRollupDataByTxHash(txHash common.Hash, blockNumber uint64) (*BatchInfo, error) {
	tx, pending, err := d.l1Client.TransactionByHash(context.Background(), txHash)
	if err != nil {
		return nil, err
	}
	if pending {
		return nil, errors.New("pending transaction")
	}
	batch, err := d.UnPackData(tx.Data())
	if err != nil {
		return nil, err
	}
	if err := d.skipBloblessCommit(tx); err != nil {
		return nil, err
	}

	// Get block header to retrieve timestamp
	header, err := d.l1Client.HeaderByNumber(d.ctx, big.NewInt(int64(blockNumber)))
	if err != nil {
		return nil, err
	}

	// Get transaction blob hashes
	blobHashes := tx.BlobHashes()
	d.logger.Info("Transaction contains blobs", "txHash", txHash, "blobCount", len(blobHashes))

	// Initialize indexedBlobHashes as nil
	var indexedBlobHashes []IndexedBlobHash

	// Only try to build IndexedBlobHash array if not forcing get all blobs
	// Try to get the block to build IndexedBlobHash array
	block, err := d.l1Client.BlockByNumber(d.ctx, big.NewInt(int64(blockNumber)))
	if err == nil {
		// Successfully got the block, now build IndexedBlobHash array
		d.logger.Info("Building IndexedBlobHash array from block", "blockNumber", blockNumber)
		indexedBlobHashes = dataAndHashesFromTxs(block.Transactions(), tx)
		d.logger.Info("Built IndexedBlobHash array", "count", len(indexedBlobHashes))
	} else {
		d.logger.Info("Failed to get block, will try fetching all blobs", "blockNumber", blockNumber, "error", err)
	}

	// Get all blobs corresponding to this timestamp, content-verified
	// against the tx's blob hashes inside the fallback client.
	sidecar, err := d.l1BeaconClient.GetVerifiedBlobSidecar(d.ctx, L1BlockRef{
		Time: header.Time,
	}, blobHashes, indexedBlobHashes)
	if err != nil {
		return nil, fmt.Errorf("failed to get blobs, continuing processing:%v", err)
	}
	d.logger.Info("Blob matching results", "matched", len(sidecar.Blobs), "expected", len(blobHashes))
	batch.Sidecar = sidecar

	rollupData, err := d.parseBatch(batch)
	if err != nil {
		d.logger.Error("parse batch failed", "txNonce", tx.Nonce(), "txHash", txHash,
			"l1BlockNumber", blockNumber)
		return rollupData, fmt.Errorf("parse batch error:%v", err)
	}
	rollupData.l1BlockNumber = blockNumber
	rollupData.txHash = txHash
	rollupData.nonce = tx.Nonce()
	rollupData.blobHashes = tx.BlobHashes()
	return rollupData, nil
}

// skipBloblessCommit makes a commit that carries no blob skippable, like
// commitState: the batch cannot be derived from this tx, and failing on it
// would stall derivation at this L1 block forever.
func (d *Derivation) skipBloblessCommit(tx *eth.Transaction) error {
	if len(tx.BlobHashes()) > 0 {
		return nil
	}
	d.logger.Info("skipping commit tx without blobs", "txHash", tx.Hash())
	return types.ErrNotCommitBatchTx
}

func (d *Derivation) UnPackData(data []byte) (geth.RPCRollupBatch, error) {
	var batch geth.RPCRollupBatch
	if len(data) < 4 {
		return batch, types.ErrNotCommitBatchTx
	}
	if bytes.Equal(d.beforeMoveBlockCtxABI.Methods["commitBatch"].ID, data[:4]) {
		args, err := d.beforeMoveBlockCtxABI.Methods["commitBatch"].Inputs.Unpack(data[4:])
		if err != nil {
			return batch, fmt.Errorf("submitBatches Unpack error:%v", err)
		}
		rollupBatchData := args[0].(struct {
			Version           uint8     "json:\"version\""
			ParentBatchHeader []uint8   "json:\"parentBatchHeader\""
			BlockContexts     []uint8   "json:\"blockContexts\""
			PrevStateRoot     [32]uint8 "json:\"prevStateRoot\""
			PostStateRoot     [32]uint8 "json:\"postStateRoot\""
			WithdrawalRoot    [32]uint8 "json:\"withdrawalRoot\""
		})
		batch = geth.RPCRollupBatch{
			Version:           uint(rollupBatchData.Version),
			ParentBatchHeader: rollupBatchData.ParentBatchHeader,
			BlockContexts:     rollupBatchData.BlockContexts,
			PrevStateRoot:     common.BytesToHash(rollupBatchData.PrevStateRoot[:]),
			PostStateRoot:     common.BytesToHash(rollupBatchData.PostStateRoot[:]),
			WithdrawRoot:      common.BytesToHash(rollupBatchData.WithdrawalRoot[:]),
		}
		return batch, nil
	} else if bytes.Equal(d.legacyRollupABI.Methods["commitBatch"].ID, data[:4]) {
		args, err := d.legacyRollupABI.Methods["commitBatch"].Inputs.Unpack(data[4:])
		if err != nil {
			return batch, fmt.Errorf("submitBatches Unpack error:%v", err)
		}
		rollupBatchData := args[0].(struct {
			Version                uint8     "json:\"version\""
			ParentBatchHeader      []uint8   "json:\"parentBatchHeader\""
			BlockContexts          []uint8   "json:\"blockContexts\""
			SkippedL1MessageBitmap []uint8   "json:\"skippedL1MessageBitmap\""
			PrevStateRoot          [32]uint8 "json:\"prevStateRoot\""
			PostStateRoot          [32]uint8 "json:\"postStateRoot\""
			WithdrawalRoot         [32]uint8 "json:\"withdrawalRoot\""
		})
		batch = geth.RPCRollupBatch{
			Version:           uint(rollupBatchData.Version),
			ParentBatchHeader: rollupBatchData.ParentBatchHeader,
			BlockContexts:     rollupBatchData.BlockContexts,
			PrevStateRoot:     common.BytesToHash(rollupBatchData.PrevStateRoot[:]),
			PostStateRoot:     common.BytesToHash(rollupBatchData.PostStateRoot[:]),
			WithdrawRoot:      common.BytesToHash(rollupBatchData.WithdrawalRoot[:]),
		}
		return batch, nil
	} else if decoded, matched, err := unpackModernRollupCall(d.preSubmitterRollupABI, data, derivableCommitMethods); matched {
		return decoded, err
	} else if decoded, matched, err := unpackModernRollupCall(d.rollupABI, data, derivableCommitMethods); matched {
		return decoded, err
	}
	return batch, types.ErrNotCommitBatchTx
}

type modernBatchDataInput struct {
	Version           uint8
	ParentBatchHeader []byte
	LastBlockNumber   uint64
	NumL1Messages     uint16
	PrevStateRoot     [32]byte
	PostStateRoot     [32]byte
	WithdrawalRoot    [32]byte
}

// derivableCommitMethods are the commit methods derivation can derive a batch
// from. commitState is not one of them: it never carries a blob. Fault
// detection, which only needs the declared roots, decodes it separately (see
// faultDetectionCommitMethods).
var derivableCommitMethods = []string{"commitBatch", "commitBatchWithProof"}

// unpackModernRollupCall decodes the batchDataInput of a call to one of the
// given methods. matched reports whether the selector is one of them.
func unpackModernRollupCall(contractABI *abi.ABI, data []byte, methods []string) (geth.RPCRollupBatch, bool, error) {
	var batch geth.RPCRollupBatch
	if contractABI == nil || len(data) < 4 {
		return batch, false, nil
	}
	for _, methodName := range methods {
		method, ok := contractABI.Methods[methodName]
		if !ok || !bytes.Equal(method.ID, data[:4]) {
			continue
		}
		args, err := method.Inputs.Unpack(data[4:])
		if err != nil {
			return batch, true, fmt.Errorf("%s Unpack error:%v", methodName, err)
		}
		if len(args) == 0 {
			return batch, true, fmt.Errorf("%s has no batchDataInput", methodName)
		}
		rollupBatchData := *abi.ConvertType(args[0], new(modernBatchDataInput)).(*modernBatchDataInput)
		return geth.RPCRollupBatch{
			Version:           uint(rollupBatchData.Version),
			ParentBatchHeader: rollupBatchData.ParentBatchHeader,
			LastBlockNumber:   rollupBatchData.LastBlockNumber,
			NumL1Messages:     rollupBatchData.NumL1Messages,
			PrevStateRoot:     common.BytesToHash(rollupBatchData.PrevStateRoot[:]),
			PostStateRoot:     common.BytesToHash(rollupBatchData.PostStateRoot[:]),
			WithdrawRoot:      common.BytesToHash(rollupBatchData.WithdrawalRoot[:]),
		}, true, nil
	}
	return batch, false, nil
}

func (d *Derivation) parseBatch(batch geth.RPCRollupBatch) (*BatchInfo, error) {
	batchInfo := new(BatchInfo)
	if err := batchInfo.ParseBatch(batch); err != nil {
		return nil, fmt.Errorf("parse batch error:%v", err)
	}
	if err := d.handleL1Message(batchInfo, batchInfo.parentTotalL1MessagePopped); err != nil {
		return nil, fmt.Errorf("handle l1 message error:%v", err)
	}
	return batchInfo, nil
}

// handleL1Message populates each block's SafeL2Data.Transactions with its L1
// messages (prepended before the L2 txs). It runs for EVERY block in the batch,
// including ones already present locally: deriveForce content-compares and may
// rewrite present blocks, so it needs the complete tx list — a partial list
// mis-compares and would write L1-message-less blocks. We rely on snapshots
// shipping the full DB so historical L1 messages are always local; if that ever
// breaks, the count check below fails loudly instead of corrupting the chain.
func (d *Derivation) handleL1Message(rollupData *BatchInfo, parentTotalL1MessagePopped uint64) error {
	totalL1MessagePopped := parentTotalL1MessagePopped
	for bIndex, block := range rollupData.blockContexts {
		var l1Transactions []*eth.Transaction
		l1Messages, err := d.getL1Message(totalL1MessagePopped, uint64(block.l1MsgNum))
		if err != nil {
			return fmt.Errorf("get l1 message error:%v", err)
		}
		if len(l1Messages) != int(block.l1MsgNum) {
			return fmt.Errorf("invalid l1 msg num,expect %v,have %v", block.l1MsgNum, len(l1Messages))
		}
		totalL1MessagePopped += uint64(block.l1MsgNum)
		if len(l1Messages) > 0 {
			for _, l1Message := range l1Messages {
				transaction := eth.NewTx(&l1Message.L1MessageTx)
				l1Transactions = append(l1Transactions, transaction)
			}
		}
		rollupData.blockContexts[bIndex].SafeL2Data.Transactions = append(encodeTransactions(l1Transactions), rollupData.blockContexts[bIndex].SafeL2Data.Transactions...)
	}

	return nil
}

func (d *Derivation) getL1Message(l1MessagePopped, l1MsgNum uint64) ([]types.L1Message, error) {
	if l1MsgNum == 0 {
		return nil, nil
	}
	return d.syncer.ReadL1MessagesInRange(l1MessagePopped, l1MessagePopped+l1MsgNum-1), nil
}

func (d *Derivation) derive(rollupData *BatchInfo) (*eth.Header, error) {
	var lastHeader *eth.Header
	for _, blockData := range rollupData.blockContexts {
		latestBlockNumber, err := d.l2Client.BlockNumber(context.Background())
		if err != nil {
			return nil, fmt.Errorf("get derivation geth block number error:%v", err)
		}
		if blockData.SafeL2Data.Number <= latestBlockNumber {
			d.logger.Info("new L2 Data block number less than latestBlockNumber", "safeL2DataNumber", blockData.SafeL2Data.Number, "latestBlockNumber", latestBlockNumber)
			lastHeader, err = d.l2Client.HeaderByNumber(d.ctx, big.NewInt(int64(blockData.SafeL2Data.Number)))
			if err != nil {
				return nil, fmt.Errorf("query header by number error:%v", err)
			}
			continue
		}
		err = func() error {
			ctx, cancel := context.WithTimeout(context.Background(), time.Duration(60)*time.Second)
			defer cancel()
			lastHeader, err = d.l2Client.NewSafeL2Block(ctx, blockData.SafeL2Data)
			if err != nil {
				d.logger.Error("new l2 block failed", "latestBlockNumber", latestBlockNumber, "error", err)
				return err
			}
			return nil
		}()
		if err != nil {
			return nil, fmt.Errorf("derivation error:%v", err)
		}
		d.logger.Info("new l2 block success", "blockNumber", blockData.Number)
	}

	return lastHeader, nil
}

// withReactorsQuiesced runs body while consensus reactors (blocksync /
// broadcast) are paused, guaranteeing StartReactorsAfterReorg runs even if
// body returns an error. The restart height comes from the L2 EL latest
// (truth source for what was actually applied — body may have written
// only N of M blocks before failing); on EL read failure we fall back to
// the pre-write height we captured before stopping reactors, never to
// zero (which would tell blocksync to re-fetch from genesis). HA
// sequencers and mock-mode skip (d.node == nil): sequencers don't
// auto-reorg, mock has no reactors.
func (d *Derivation) withReactorsQuiesced(batchIndex uint64, body func() error) error {
	if d.node == nil {
		return body()
	}
	// Capture pre-write height first: it's the safe lower bound for
	// reactor restart if the post-write BlockNumber read fails. If we
	// can't read it now we shouldn't pause reactors at all — better to
	// fail this batch than risk leaving them stopped with no way to
	// pick a sensible resume height.
	preWrite, err := d.l2Client.BlockNumber(context.Background())
	if err != nil {
		d.logger.Error("pre-write BlockNumber read failed; skipping reorg, will retry next poll",
			"batchIndex", batchIndex, "err", err)
		return err
	}
	if err := d.node.StopReactorsBeforeReorg(); err != nil {
		d.logger.Error("StopReactorsBeforeReorg failed; skipping reorg, will retry next poll",
			"batchIndex", batchIndex, "err", err)
		return err
	}
	defer func() {
		// Use background context so a canceled parent ctx doesn't
		// prevent reactor restart.
		height := preWrite
		if cur, readErr := d.l2Client.BlockNumber(context.Background()); readErr == nil {
			height = cur
		} else {
			d.logger.Error("post-write BlockNumber read failed; falling back to pre-write height",
				"batchIndex", batchIndex,
				"fallbackHeight", height,
				"err", readErr)
		}
		if startErr := d.node.StartReactorsAfterReorg(int64(height)); startErr != nil {
			d.logger.Error("StartReactorsAfterReorg failed; chain partial-derived, reactors degraded",
				"batchIndex", batchIndex,
				"postWriteHeight", height,
				"err", startErr)
		}
	}()
	return body()
}

// deriveForce reconciles the local chain with the batch's canonical content
// over [firstBlockNumber, lastBlockNumber] and returns the tip header.
//
// Walking from the canonical anchor (firstBlockNumber-1), each height is
// kept while its local content matches the batch, then rewritten via
// NewSafeL2Block from the first divergent or missing height onward. A kept
// block is canonical by induction: matching content on a canonical parent
// reproduces the canonical block (the batch has no parent hashes, so content
// is the only signal — and it suffices given the anchor). This replaces the
// old skipNumber fill-gap, which blindly trusted local blocks and could grow
// a permanent shadow chain.
func (d *Derivation) deriveForce(rollupData *BatchInfo) (*eth.Header, error) {
	firstNum := rollupData.firstBlockNumber
	if firstNum == 0 {
		return nil, fmt.Errorf("invalid firstBlockNumber 0 for batch %d", rollupData.batchIndex)
	}

	// Anchor: parent of the batch's first block must exist locally.
	parentNum := firstNum - 1
	lastHeader, err := d.l2Client.HeaderByNumber(d.ctx, big.NewInt(int64(parentNum)))
	if err != nil {
		return nil, fmt.Errorf("read parent header at %d: %w", parentNum, err)
	}
	if lastHeader == nil {
		return nil, fmt.Errorf("parent header at %d missing", parentNum)
	}

	rewriting := false
	for _, blockData := range rollupData.blockContexts {
		// Keep the local block while its content still matches the batch; at
		// the first divergent or missing height switch to rewrite for the
		// rest of the range (canonical by induction from the anchor).
		if !rewriting {
			local, lErr := d.l2Client.BlockByNumber(d.ctx, big.NewInt(int64(blockData.SafeL2Data.Number)))
			if lErr != nil && !errors.Is(lErr, ethereum.NotFound) {
				return nil, fmt.Errorf("read local block %d: %w", blockData.SafeL2Data.Number, lErr)
			}
			if local != nil && blockContentMatches(local, blockData.SafeL2Data) {
				lastHeader = local.Header()
				continue
			}
			rewriting = true
			d.logger.Info("deriveForce: local fork/gap; rewriting batch tail onto canonical",
				"batchIndex", rollupData.batchIndex, "fromBlock", blockData.SafeL2Data.Number)
		}

		// Pin the parent so SetCanonical reorgs from the local fork to the
		// L1-canonical chain. NewSafeL2Block executes the block internally
		// and fills the header with the resulting state/receipt roots —
		// the caller only knows block contents (txs + timestamp), not the
		// post-execution roots, so this is the right API for the rewrite.
		parentHash := lastHeader.Hash()
		safeData := *blockData.SafeL2Data
		safeData.ParentHash = &parentHash

		err = func() error {
			ctx, cancel := context.WithTimeout(context.Background(), time.Duration(60)*time.Second)
			defer cancel()
			next, err := d.l2Client.NewSafeL2Block(ctx, &safeData)
			if err != nil {
				d.logger.Error("NewSafeL2Block failed",
					"batchIndex", rollupData.batchIndex,
					"blockNumber", safeData.Number,
					"parent", parentHash.Hex(),
					"error", err,
				)
				return err
			}
			if next == nil {
				return fmt.Errorf("header at %d missing after NewSafeL2Block", safeData.Number)
			}
			lastHeader = next
			return nil
		}()
		if err != nil {
			return nil, fmt.Errorf("apply block %d: %w", safeData.Number, err)
		}

		d.logger.Info("block written via NewSafeL2Block",
			"batchIndex", rollupData.batchIndex,
			"blockNumber", safeData.Number,
			"hash", lastHeader.Hash().Hex(),
		)
	}
	return lastHeader, nil
}

func (d *Derivation) getLatestConfirmedBlockNumber(ctx context.Context) (uint64, error) {
	return nodecommon.GetLatestConfirmedBlockNumber(ctx, d.l1Client, d.confirmations)
}
