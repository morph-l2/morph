package derivation

import (
	"bytes"
	"context"
	"errors"

	"github.com/morph-l2/go-ethereum/accounts/abi"
	"github.com/morph-l2/go-ethereum/common"
	eth "github.com/morph-l2/go-ethereum/core/types"
	geth "github.com/morph-l2/go-ethereum/eth"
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
// Such a root-only recommit must not be derived from a blob (there is none).
// Its two roots are compared with the local chain and nothing else. The L1
// cursor reaches it in the normal course of scanning, because a commit whose
// roots diverge does not stop derivation (see divergence.go).
//
// Blob contents are assumed to be valid here. A batch whose blob cannot be
// decoded is outside this file: Rollup offers no way to replace the blob of
// a batch index.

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
// with or without a blob. It is used where only the roots and the block range
// of a commit are needed; no block data is taken from it.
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
