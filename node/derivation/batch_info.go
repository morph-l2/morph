package derivation

import (
	"bytes"
	"encoding/binary"
	"fmt"
	"math/big"

	"github.com/morph-l2/go-ethereum/common"
	"github.com/morph-l2/go-ethereum/common/hexutil"
	eth "github.com/morph-l2/go-ethereum/core/types"
	geth "github.com/morph-l2/go-ethereum/eth"
	"github.com/morph-l2/go-ethereum/eth/catalyst"

	commonbatch "morph-l2/common/batch"
	"morph-l2/common/codec/zstd"
	"morph-l2/node/types"
)

type BlockContext struct {
	Number    uint64 `json:"number"`
	Timestamp uint64 `json:"timestamp"`
	BaseFee   *big.Int
	GasLimit  uint64
	txsNum    uint16
	l1MsgNum  uint16

	SafeL2Data *catalyst.SafeL2Data
	L2TxHashes []byte
	TxHashes   []byte
}

func (b *BlockContext) Decode(bc []byte) error {
	wb := new(types.WrappedBlock)
	txsNum, l1MsgNum, err := wb.DecodeBlockContext(bc)
	if err != nil {
		return err
	}
	b.Number = wb.Number
	b.Timestamp = wb.Timestamp
	b.BaseFee = wb.BaseFee
	b.GasLimit = wb.GasLimit
	b.txsNum = txsNum
	b.l1MsgNum = l1MsgNum
	return nil
}

type BatchInfo struct {
	batchIndex       uint64
	blockNum         uint64
	txNum            uint64
	version          uint64
	blockContexts    []*BlockContext
	l1BlockNumber    uint64
	txHash           common.Hash
	nonce            uint64
	lastBlockNumber  uint64
	firstBlockNumber uint64

	root                       common.Hash
	withdrawalRoot             common.Hash
	parentTotalL1MessagePopped uint64

	// blobHashes is the ordered list of EIP-4844 blob versioned hashes
	// declared by the L1 commitBatch tx. local verify uses this to compare
	// against locally-rebuilt versioned hashes (SPEC-005 section 4).
	blobHashes []common.Hash
}

func (bi *BatchInfo) FirstBlockNumber() uint64 {
	return bi.firstBlockNumber
}

func (bi *BatchInfo) LastBlockNumber() uint64 {
	return bi.lastBlockNumber
}

func (bi *BatchInfo) BlockNum() uint64 {
	return bi.blockNum
}

func (bi *BatchInfo) TxNum() uint64 {
	return bi.txNum
}

// ParseBatch This method is externally referenced for parsing Batch
func (bi *BatchInfo) ParseBatch(batch geth.RPCRollupBatch) error {
	if len(batch.Sidecar.Blobs) == 0 {
		return fmt.Errorf("blobs length can not be zero")
	}
	parentBatchHeader := commonbatch.BatchHeaderBytes(batch.ParentBatchHeader)
	parentBatchIndex, err := parentBatchHeader.BatchIndex()
	if err != nil {
		return fmt.Errorf("decode batch header index error:%v", err)
	}
	totalL1MessagePopped, err := parentBatchHeader.TotalL1MessagePopped()
	if err != nil {
		return fmt.Errorf("decode batch header totalL1MessagePopped error:%v", err)
	}
	bi.parentTotalL1MessagePopped = totalL1MessagePopped
	bi.root = batch.PostStateRoot
	bi.batchIndex = parentBatchIndex + 1
	bi.withdrawalRoot = batch.WithdrawRoot
	bi.version = uint64(batch.Version)
	tq := newTxQueue()

	// Multi-blob batches (V2+) are produced by zstd-compressing the entire
	// batch payload as a single stream and then splitting the compressed
	// bytes across N blobs in submission order. To recover the payload we
	// must concatenate all blob bodies first and decompress once; per-blob
	// decompression would fail on the second blob since it is not a
	// standalone zstd stream.
	compressed := make([]byte, 0, len(batch.Sidecar.Blobs)*commonbatch.MaxBlobBytesSize)
	for i := range batch.Sidecar.Blobs {
		blobCopy := batch.Sidecar.Blobs[i]
		blobData, err := commonbatch.RetrieveBlobBytes(&blobCopy)
		if err != nil {
			return err
		}
		compressed = append(compressed, blobData...)
	}
	batchBytes, err := zstd.DecompressBatchBytes(compressed)
	if err != nil {
		return fmt.Errorf("decompress batch bytes error:%v", err)
	}

	parentVersion, err := parentBatchHeader.Version()
	if err != nil {
		return fmt.Errorf("decode batch header version error:%v", err)
	}
	// Only a V1+ parent header declares its last block.
	var parentBatchBlock uint64
	if parentVersion > 0 {
		if parentBatchBlock, err = parentBatchHeader.LastBlockNumber(); err != nil {
			return fmt.Errorf("decode batch header lastBlockNumber error:%v", err)
		}
	}

	var blockCount uint64
	if batch.Version > 0 {
		if parentVersion == 0 {
			// V0 -> V1+ transition: parent header carries no LastBlockNumber,
			// so derive blockCount from the first block context embedded at
			// the start of the decompressed batch.
			if len(batchBytes) < 60 {
				return fmt.Errorf("decompressed batch too short for start block context: have %d, need 60", len(batchBytes))
			}
			var startBlock BlockContext
			if err := startBlock.Decode(batchBytes[:60]); err != nil {
				return fmt.Errorf("decode chunk block context error:%v", err)
			}
			// Guard against uint64 underflow for malformed batches whose
			// LastBlockNumber is below the decoded start block.
			if batch.LastBlockNumber < startBlock.Number {
				return fmt.Errorf("invalid batch: lastBlockNumber %d < start block %d", batch.LastBlockNumber, startBlock.Number)
			}
			blockCount = batch.LastBlockNumber - startBlock.Number + 1
		} else {
			// Guard against uint64 underflow for malformed batches whose
			// LastBlockNumber is below the parent's lastBlockNumber.
			if batch.LastBlockNumber < parentBatchBlock {
				return fmt.Errorf("invalid batch: lastBlockNumber %d < parent lastBlockNumber %d", batch.LastBlockNumber, parentBatchBlock)
			}
			blockCount = batch.LastBlockNumber - parentBatchBlock
		}
	}

	var rawBlockContexts hexutil.Bytes
	var txsData []byte
	if batch.BlockContexts != nil {
		// Block contexts come from calldata; the entire decompressed stream
		// is tx payload data. ABI-decoded `bytes` can be a non-nil zero/short
		// slice, so guard the 2-byte block-count prefix read explicitly.
		if len(batch.BlockContexts) < 2 {
			return fmt.Errorf("calldata block contexts too short for block count prefix: have %d, need 2", len(batch.BlockContexts))
		}
		blockCount = uint64(binary.BigEndian.Uint16(batch.BlockContexts[:2]))
		if uint64(len(batch.BlockContexts)) < 2+60*blockCount {
			return fmt.Errorf("calldata block contexts too short: have %d, need %d", len(batch.BlockContexts), 2+60*blockCount)
		}
		rawBlockContexts = batch.BlockContexts[2 : 60*blockCount+2]
		txsData = batchBytes
	} else {
		// Block contexts are at the head of the decompressed stream,
		// immediately followed by the tx payload bytes. Bound blockCount by
		// the payload length using division so blockCount*60 cannot overflow
		// uint64 and bypass the length guard (a wrapped-small bcLen would
		// otherwise drive a huge make([]*BlockContext) below).
		if blockCount > uint64(len(batchBytes))/60 {
			return fmt.Errorf("decompressed batch too short for block contexts: have %d, need %d blocks", len(batchBytes), blockCount)
		}
		bcLen := blockCount * 60
		rawBlockContexts = batchBytes[:bcLen]
		txsData = batchBytes[bcLen:]
	}

	// A batch must contain at least one block; zero-block batches are not
	// supported. blockCount == 0 (e.g. a batch whose lastBlockNumber equals the
	// parent's, or a zero block-count prefix) would yield empty blockContexts
	// and a nil header downstream during derivation. Reject it here.
	if blockCount == 0 {
		return fmt.Errorf("invalid batch: zero block count")
	}

	data, err := commonbatch.DecodeTxsFromBytes(txsData)
	if err != nil {
		return err
	}
	tq.enqueue(data)
	var txsNum uint64
	var l1MsgNum uint64
	blockContexts := make([]*BlockContext, int(blockCount))
	// Blocks of a batch must be consecutive and start right after the parent
	// batch. A V0 parent declares no last block; only then is the start taken
	// from the first block context.
	firstBlock := parentBatchBlock + 1
	for i := 0; i < int(blockCount); i++ {
		var block BlockContext
		if err := block.Decode(rawBlockContexts[i*60 : i*60+60]); err != nil {
			return fmt.Errorf("decode chunk block context error:%v", err)
		}
		if i == 0 && parentVersion == 0 {
			firstBlock = block.Number
		}
		if block.Number != firstBlock+uint64(i) {
			return fmt.Errorf("invalid batch: block %d has number %d, expected %d", i, block.Number, firstBlock+uint64(i))
		}
		if i == 0 {
			bi.firstBlockNumber = block.Number
		}
		if i == int(blockCount)-1 {
			bi.lastBlockNumber = block.Number
		}
		var safeL2Data catalyst.SafeL2Data
		safeL2Data.Number = block.Number
		safeL2Data.GasLimit = block.GasLimit
		safeL2Data.BaseFee = block.BaseFee
		safeL2Data.Timestamp = block.Timestamp
		if block.BaseFee != nil && block.BaseFee.Cmp(big.NewInt(0)) == 0 {
			safeL2Data.BaseFee = nil
		}
		if block.txsNum < block.l1MsgNum {
			return fmt.Errorf("txsNum must be or equal to or greater than l1MsgNum,txsNum:%v,l1MsgNum:%v", block.txsNum, block.l1MsgNum)
		}
		var txs []*eth.Transaction
		var err error
		txs, err = tq.dequeue(int(block.txsNum) - int(block.l1MsgNum))
		if err != nil {
			return fmt.Errorf("decode txsPayload error:%v", err)
		}
		txsNum += uint64(block.txsNum)
		l1MsgNum += uint64(block.l1MsgNum)
		// l1 transactions will be inserted later in front of L2 transactions
		safeL2Data.Transactions = encodeTransactions(txs)
		block.SafeL2Data = &safeL2Data

		blockContexts[i] = &block
	}
	bi.txNum += txsNum
	bi.blockContexts = blockContexts
	return nil
}

func encodeTransactions(txs []*eth.Transaction) [][]byte {
	var enc = make([][]byte, len(txs))
	for i, tx := range txs {
		enc[i], _ = tx.MarshalBinary()
	}
	return enc
}

// blockContentMatches reports whether a local L2 block carries the same
// content the batch committed for that height: timestamp, gas limit, base
// fee and the ordered tx list (L1 messages then L2 txs, by binary encoding).
// The batch has no parent hashes, so this is content-only; deriveForce pairs
// it with a canonical anchor to conclude a block is canonical.
func blockContentMatches(local *eth.Block, sd *catalyst.SafeL2Data) bool {
	h := local.Header()
	if h.Time != sd.Timestamp {
		return false
	}
	if h.GasLimit != sd.GasLimit {
		return false
	}
	if !baseFeeEqual(h.BaseFee, sd.BaseFee) {
		return false
	}
	txs := local.Transactions()
	if len(txs) != len(sd.Transactions) {
		return false
	}
	for i, tx := range txs {
		enc, err := tx.MarshalBinary()
		if err != nil || !bytes.Equal(enc, sd.Transactions[i]) {
			return false
		}
	}
	return true
}

// baseFeeEqual treats nil and zero as equal — ParseBatch normalises a zero
// base fee to nil, while a local header may carry an explicit zero.
func baseFeeEqual(a, b *big.Int) bool {
	az := a == nil || a.Sign() == 0
	bz := b == nil || b.Sign() == 0
	if az || bz {
		return az && bz
	}
	return a.Cmp(b) == 0
}

type txQueue struct {
	txs     eth.Transactions
	pointer int
}

func newTxQueue() *txQueue {
	var txs eth.Transactions
	return &txQueue{
		txs: txs,
	}
}

func (q *txQueue) enqueue(txs eth.Transactions) {
	q.txs = append(q.txs, txs...)
}

func (q *txQueue) dequeue(txNum int) (eth.Transactions, error) {
	maxLen := q.txs.Len() - q.pointer
	if maxLen < txNum {
		return nil, fmt.Errorf("invalid txNum,must small than %v", maxLen)
	}
	txs := q.txs[q.pointer : q.pointer+txNum]
	q.pointer += txNum
	return txs, nil
}
