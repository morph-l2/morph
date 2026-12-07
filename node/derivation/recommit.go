package derivation

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"math/big"

	"github.com/morph-l2/go-ethereum"
	"github.com/morph-l2/go-ethereum/accounts/abi"
	"github.com/morph-l2/go-ethereum/accounts/abi/bind"
	"github.com/morph-l2/go-ethereum/common"
	eth "github.com/morph-l2/go-ethereum/core/types"
	geth "github.com/morph-l2/go-ethereum/eth"

	"morph-l2/node/types"
)

// Handling of batches that are reverted on L1 and committed again.
//
// A batch whose state root or withdrawal root is wrong can be challenged.
// When the challenger wins, the owner reverts the batch and the batch index
// is committed a second time. Rollup keeps the blob versioned hash of the
// first commit across the revert, so the second commit carries no blob: it
// is either commitState or a blob-less commitBatchWithProof. Both reuse the
// block data of the first commit and only replace the roots.
//
// Two things follow for derivation:
//
//   - A root-only recommit must not be derived from a blob (there is none).
//     Its two roots are compared with the local chain and nothing else.
//   - In layer1 mode a commit whose roots diverge from the local chain keeps
//     the L1 cursor where it is. Its CommitBatch log stays in L1 history
//     forever, so waiting on the calldata of that same transaction would
//     never end. Instead derivation looks ahead for the commit that is
//     currently valid for the batch index and lets the batch pass once that
//     commit carries roots that match the local chain.
//
// Blob contents are assumed to be valid here. A batch whose blob cannot be
// decoded is outside this file: Rollup offers no way to replace the blob of
// a batch index.

// recommitScan is the look-ahead position used while the main L1 cursor is
// held on a batch whose roots diverge. It is memory-only by design: after a
// restart the scan starts again from the L1 block of the held commit, which
// is a bounded amount of work because the on-chain batch hash is read first
// and the scan stops at the first match.
type recommitScan struct {
	// batchIndex and originTx identify the held commit this scan belongs to.
	batchIndex uint64
	originTx   common.Hash
	// scannedTo is the last L1 block already searched for a newer commit.
	scannedTo uint64
	// rejectedHash is the on-chain batch hash whose commit was already
	// found and compared without success. While the chain still reports
	// this hash there is nothing new to look at.
	rejectedHash common.Hash
}

// fetchCommitTx returns the mined L1 transaction behind a CommitBatch log.
func (d *Derivation) fetchCommitTx(ctx context.Context, txHash common.Hash) (*eth.Transaction, error) {
	tx, pending, err := d.l1Client.TransactionByHash(ctx, txHash)
	if err != nil {
		return nil, err
	}
	if pending {
		return nil, errors.New("pending transaction")
	}
	return tx, nil
}

// unpackCommitState decodes commitState calldata. matched reports whether the
// selector is commitState at all; err is only meaningful when matched is true.
//
// This is kept apart from UnPackData on purpose: UnPackData answers "which
// transactions carry batch data to derive", and commitState carries none.
func (d *Derivation) unpackCommitState(data []byte) (batch geth.RPCRollupBatch, matched bool, err error) {
	for _, contractABI := range []*abi.ABI{d.preSubmitterRollupABI, d.rollupABI} {
		if batch, matched, err = unpackModernRollupMethods(contractABI, data, "commitState"); matched {
			return batch, true, err
		}
	}
	return batch, false, nil
}

// isCommitBatchWithProof reports whether data calls commitBatchWithProof.
func (d *Derivation) isCommitBatchWithProof(data []byte) bool {
	if len(data) < 4 {
		return false
	}
	for _, contractABI := range []*abi.ABI{d.preSubmitterRollupABI, d.rollupABI} {
		if contractABI == nil {
			continue
		}
		if method, ok := contractABI.Methods["commitBatchWithProof"]; ok && bytes.Equal(method.ID, data[:4]) {
			return true
		}
	}
	return false
}

// rootOnlyRecommitOutline recognizes a commit that carries no blob of its own
// and reuses the block data of an earlier commit of the same batch index:
// commitState, or commitBatchWithProof sent without a blob. For such a
// transaction it returns the batch outline decoded from calldata. isRecommit
// is false for every other transaction, which then takes the regular path.
func (d *Derivation) rootOnlyRecommitOutline(tx *eth.Transaction, blockNumber uint64) (outline *BatchInfo, isRecommit bool, err error) {
	data := tx.Data()
	batch, matched, err := d.unpackCommitState(data)
	if !matched {
		if len(tx.BlobHashes()) != 0 || !d.isCommitBatchWithProof(data) {
			return nil, false, nil
		}
		batch, err = d.UnPackData(data)
	}
	if err != nil {
		return nil, true, err
	}
	outline, err = d.outlineFromBatch(batch, tx, blockNumber)
	if err != nil {
		return nil, true, err
	}
	return outline, true, nil
}

// commitOutline decodes the calldata of any transaction that commits a batch,
// with or without a blob. It is used to read the roots of a later commit of a
// batch index; no block data is taken from it.
func (d *Derivation) commitOutline(tx *eth.Transaction, blockNumber uint64) (*BatchInfo, error) {
	data := tx.Data()
	batch, matched, err := d.unpackCommitState(data)
	if !matched {
		batch, err = d.UnPackData(data)
	}
	if err != nil {
		return nil, err
	}
	return d.outlineFromBatch(batch, tx, blockNumber)
}

// fetchCommitLogsForBatch returns the CommitBatch logs of one batch index in
// the given L1 block range. batchIndex is the first indexed event argument,
// so the filter is applied by the L1 node.
func (d *Derivation) fetchCommitLogsForBatch(ctx context.Context, from, to, batchIndex uint64) ([]eth.Log, error) {
	query := ethereum.FilterQuery{
		FromBlock: new(big.Int).SetUint64(from),
		ToBlock:   new(big.Int).SetUint64(to),
		Addresses: []common.Address{d.RollupContractAddress},
		Topics: [][]common.Hash{
			{RollupEventTopicHash},
			{common.BigToHash(new(big.Int).SetUint64(batchIndex))},
		},
	}
	return d.l1Client.FilterLogs(ctx, query)
}

// findCorrectedCommit is called while the main cursor is held on the commit
// behind held, whose roots diverge from the local chain. It reports whether
// the batch index has since been committed again with roots that match the
// local chain, in which case the held batch may pass.
//
// The on-chain batch hash decides whether there is anything to look for: it
// is unchanged while the held commit is still the valid one, and zero between
// a revert and the next commit. Only a different, non-zero hash starts the
// log scan, which runs from the block of the held commit up to confirmedL1
// and stops at the commit with that hash.
//
// A false result with a nil error means "keep waiting"; the caller retries on
// the next poll.
func (d *Derivation) findCorrectedCommit(ctx context.Context, held eth.Log, heldBatch *BatchInfo, lastHeader *eth.Header, confirmedL1 uint64) (bool, error) {
	if len(held.Topics) < 3 {
		// CommitBatch has two indexed arguments. Without the batch hash the
		// held commit cannot be told apart from a later one.
		return false, nil
	}
	heldHash := held.Topics[2]

	onChain, err := d.rollup.CommittedBatches(&bind.CallOpts{Context: ctx}, new(big.Int).SetUint64(heldBatch.batchIndex))
	if err != nil {
		return false, fmt.Errorf("query committedBatches(%d): %w", heldBatch.batchIndex, err)
	}
	onChainHash := common.Hash(onChain)
	if onChainHash == heldHash || onChainHash == (common.Hash{}) {
		return false, nil
	}

	scan := d.recommitScan
	if scan == nil || scan.batchIndex != heldBatch.batchIndex || scan.originTx != held.TxHash {
		scan = &recommitScan{batchIndex: heldBatch.batchIndex, originTx: held.TxHash}
		if held.BlockNumber > 0 {
			// Start at the block of the held commit: a revert and the next
			// commit may land in that same block.
			scan.scannedTo = held.BlockNumber - 1
		}
		d.recommitScan = scan
	}
	if scan.rejectedHash == onChainHash {
		return false, nil
	}

	for from := scan.scannedTo + 1; from <= confirmedL1; {
		if err := ctx.Err(); err != nil {
			return false, err
		}
		to := confirmedL1
		if confirmedL1-from >= d.fetchBlockRange {
			to = from + d.fetchBlockRange
		}
		logs, err := d.fetchCommitLogsForBatch(ctx, from, to, heldBatch.batchIndex)
		if err != nil {
			return false, fmt.Errorf("fetch CommitBatch logs of batch %d in [%d, %d]: %w", heldBatch.batchIndex, from, to, err)
		}
		for _, lg := range logs {
			if len(lg.Topics) < 3 || lg.Topics[2] != onChainHash {
				continue
			}
			if lg.BlockNumber < held.BlockNumber || (lg.BlockNumber == held.BlockNumber && lg.Index <= held.Index) {
				continue
			}
			matches, err := d.recommitMatchesLocal(ctx, lg, heldBatch, lastHeader)
			if err != nil {
				return false, err
			}
			if !matches {
				scan.rejectedHash = onChainHash
				return false, nil
			}
			d.recommitScan = nil
			return true, nil
		}
		scan.scannedTo = to
		from = to + 1
	}
	return false, nil
}

// recommitMatchesLocal compares the roots of a later commit of the held batch
// index with the local chain.
//
// The later commit must cover the same block range. Rollup does not check
// lastBlockNumber when a batch is committed, but it pins the blob hash of the
// batch index and the proof binds that blob to the committed block range, so
// a commit over a different range cannot be proven and will be reverted in
// turn. Waiting for the next one is the right outcome.
func (d *Derivation) recommitMatchesLocal(ctx context.Context, lg eth.Log, heldBatch *BatchInfo, lastHeader *eth.Header) (bool, error) {
	tx, err := d.fetchCommitTx(ctx, lg.TxHash)
	if err != nil {
		return false, fmt.Errorf("fetch recommit tx %s: %w", lg.TxHash.Hex(), err)
	}
	outline, err := d.commitOutline(tx, lg.BlockNumber)
	if err != nil {
		if errors.Is(err, types.ErrNotCommitBatchTx) {
			d.logger.Info("later commit of held batch has unsupported calldata; keep waiting",
				"batchIndex", heldBatch.batchIndex, "txHash", lg.TxHash)
			return false, nil
		}
		return false, fmt.Errorf("decode recommit tx %s: %w", lg.TxHash.Hex(), err)
	}
	if outline.batchIndex != heldBatch.batchIndex || outline.lastBlockNumber != heldBatch.lastBlockNumber {
		d.logger.Info("later commit of held batch covers a different block range; keep waiting",
			"batchIndex", heldBatch.batchIndex,
			"heldLastBlockNumber", heldBatch.lastBlockNumber,
			"recommitBatchIndex", outline.batchIndex,
			"recommitLastBlockNumber", outline.lastBlockNumber,
			"txHash", lg.TxHash)
		return false, nil
	}
	if err := d.verifyBatchRoots(outline, lastHeader); err != nil {
		if errors.Is(err, ErrBatchVerifyDivergence) {
			d.logger.Info("later commit of held batch still diverges from the local chain; keep waiting",
				"batchIndex", heldBatch.batchIndex, "txHash", lg.TxHash, "error", err)
			return false, nil
		}
		return false, err
	}
	d.logger.Info("held batch is superseded by a commit whose roots match the local chain",
		"batchIndex", heldBatch.batchIndex,
		"heldTxHash", heldBatch.txHash,
		"recommitTxHash", lg.TxHash,
		"recommitL1Block", lg.BlockNumber)
	return true, nil
}
