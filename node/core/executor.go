package node

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"math/big"
	"strings"

	"github.com/morph-l2/go-ethereum"
	"github.com/morph-l2/go-ethereum/common"
	eth "github.com/morph-l2/go-ethereum/core/types"
	"github.com/morph-l2/go-ethereum/eth/catalyst"
	"github.com/morph-l2/go-ethereum/ethclient"
	"github.com/morph-l2/go-ethereum/ethclient/authclient"
	"github.com/morph-l2/go-ethereum/rlp"
	"github.com/morph-l2/go-ethereum/rpc"
	"github.com/morph-l2/go-ethereum/trie"
	tmlog "github.com/tendermint/tendermint/libs/log"

	"morph-l2/node/alpenglow"
	"morph-l2/node/types"
)

// Executor is the consensus's view of the L2 execution layer (geth). The
// consensus hands it opaque block payloads; the executor builds them through
// the engine API, checks what a validator must check before voting for one,
// and executes them.
type Executor struct {
	l2Client            *types.RetryableClient
	l1MsgReader         types.L1MessageReader
	maxL1MsgNumPerBlock uint64

	logger  tmlog.Logger
	metrics *Metrics
}

var _ alpenglow.Executor = (*Executor)(nil)

// NewExecutor connects to the execution layer. l1MsgReader is the node's own
// view of the L1 message queue, used to fill blocks and to check them.
func NewExecutor(config *Config, l1MsgReader types.L1MessageReader) (*Executor, error) {
	logger := config.Logger.With("module", "executor")
	aClient, err := authclient.DialContext(context.Background(), config.L2.EngineAddr, config.L2.JwtSecret)
	if err != nil {
		return nil, err
	}
	eClient, err := ethclient.Dial(config.L2.EthAddr)
	if err != nil {
		return nil, err
	}
	return &Executor{
		l2Client:            types.NewRetryableClient(aClient, eClient, logger),
		l1MsgReader:         l1MsgReader,
		maxL1MsgNumPerBlock: config.MaxL1MessageNumPerBlock,
		logger:              logger,
		metrics:             PrometheusMetrics("morphnode"),
	}, nil
}

func (e *Executor) L2Client() *types.RetryableClient {
	return e.l2Client
}

func (e *Executor) GenesisHash() (common.Hash, error) {
	header, err := e.l2Client.HeaderByNumber(context.Background(), big.NewInt(0))
	if err != nil {
		return common.Hash{}, err
	}
	return header.Hash(), nil
}

func (e *Executor) HasBlock(hash common.Hash) bool {
	_, err := e.l2Client.HeaderByHash(context.Background(), hash)
	if err != nil && !errors.Is(err, ethereum.NotFound) {
		e.logger.Error("failed to look up block", "hash", hash, "err", err)
	}
	return err == nil
}

// BuildBlock assembles a block on top of parent from the L1 messages that
// follow the parent's and the execution layer's transaction pool.
func (e *Executor) BuildBlock(parent common.Hash) ([]byte, error) {
	parentHeader, err := e.l2Client.HeaderByHash(context.Background(), parent)
	if err != nil {
		return nil, fmt.Errorf("read parent %s: %w", parent, err)
	}
	fromIndex := parentHeader.NextL1MsgIndex
	l1Messages := e.l1MsgReader.ReadL1MessagesInRange(fromIndex, fromIndex+e.maxL1MsgNumPerBlock-1)
	transactions := make(eth.Transactions, len(l1Messages))
	for i, l1Message := range l1Messages {
		if l1Message.QueueIndex != fromIndex+uint64(i) {
			e.logger.Error("unexpected l1message queue index", "expected", fromIndex+uint64(i), "actual", l1Message.QueueIndex)
			return nil, types.ErrInvalidL1MessageOrder
		}
		transactions[i] = eth.NewTx(&l1Message.L1MessageTx)
	}

	block, err := e.l2Client.AssembleL2BlockV2(context.Background(), parent, transactions)
	if err != nil {
		return nil, err
	}
	e.logger.Debug("assembled block", "number", block.Number, "hash", block.Hash, "txs", len(block.Transactions), "l1Messages", len(l1Messages))
	return encodeBlock(block)
}

// DecodeBlock returns the block's hash, parent hash and number. It accepts
// a payload only if it is the canonical encoding of the block with that hash.
func (e *Executor) DecodeBlock(payload []byte) (common.Hash, common.Hash, uint64, error) {
	block, err := decodeBlock(payload)
	if err != nil {
		return common.Hash{}, common.Hash{}, 0, err
	}
	return block.Hash, block.ParentHash, block.Number, nil
}

// ValidateBlock checks the block's L1 messages against this node's own view
// of L1. Execution cannot do that: to the execution layer an L1 message is
// just a transaction, so a leader could mint funds with a made-up deposit.
//
// A block that refers to an L1 message this node has not synced yet is not
// ready rather than invalid: the node may simply be behind the leader.
func (e *Executor) ValidateBlock(payload []byte) error {
	block, err := decodeBlock(payload)
	if err != nil {
		return err
	}
	parentHeader, err := e.l2Client.HeaderByHash(context.Background(), block.ParentHash)
	if err != nil {
		return fmt.Errorf("%w: read parent %s: %v", alpenglow.ErrNotReady, block.ParentHash, err)
	}
	return e.validateL1Messages(block, parentHeader.NextL1MsgIndex)
}

// ApplyBlock executes the block and makes it the head of the chain. The
// execution layer reorganizes the chain if the block is on another branch.
//
// An error from the execution layer itself means it rejected the block; a
// failure to reach it is reported as not ready.
func (e *Executor) ApplyBlock(payload []byte) error {
	block, err := decodeBlock(payload)
	if err != nil {
		return err
	}
	if block.NextL1MessageIndex, err = e.nextL1MessageIndex(block); err != nil {
		return err
	}
	if _, err := e.l2Client.NewL2BlockV2(context.Background(), block); err != nil &&
		!strings.Contains(err.Error(), types.BlockAlreadyKnownError) {
		var rejected rpc.Error
		if errors.As(err, &rejected) {
			return err
		}
		return fmt.Errorf("%w: %v", alpenglow.ErrNotReady, err)
	}
	e.metrics.Height.Set(float64(block.Number))
	e.metrics.NextL1MessageQueueIndex.Set(float64(block.NextL1MessageIndex))
	e.logger.Debug("applied block", "number", block.Number, "hash", block.Hash, "txs", len(block.Transactions))
	return nil
}

// nextL1MessageIndex derives the header field of the same name. It is not
// covered by the block hash, so it is not carried in the payload: it is the
// queue index after the block's last L1 message, or the parent's value if
// the block has none. The execution layer computes it the same way and
// rejects a block whose header disagrees.
func (e *Executor) nextL1MessageIndex(block *catalyst.ExecutableL2Data) (uint64, error) {
	var last *eth.Transaction
	for i, raw := range block.Transactions {
		if !isL1MessageTxType(raw) {
			break
		}
		tx := new(eth.Transaction)
		if err := tx.UnmarshalBinary(raw); err != nil {
			return 0, fmt.Errorf("transaction %d is not valid: %v", i, err)
		}
		last = tx
	}
	if last != nil {
		return last.L1MessageQueueIndex() + 1, nil
	}
	parentHeader, err := e.l2Client.HeaderByHash(context.Background(), block.ParentHash)
	if err != nil {
		return 0, fmt.Errorf("%w: read parent %s: %v", alpenglow.ErrNotReady, block.ParentHash, err)
	}
	return parentHeader.NextL1MsgIndex, nil
}

// GetBlock returns the payload of a block the execution layer has stored.
func (e *Executor) GetBlock(hash common.Hash) ([]byte, error) {
	block, err := e.l2Client.BlockByHash(context.Background(), hash)
	if err != nil {
		return nil, err
	}
	header := block.Header()
	txs := make([][]byte, 0, len(block.Transactions()))
	for _, tx := range block.Transactions() {
		bz, err := tx.MarshalBinary()
		if err != nil {
			return nil, fmt.Errorf("failed to marshal tx, error: %v", err)
		}
		txs = append(txs, bz)
	}
	return encodeBlock(&catalyst.ExecutableL2Data{
		ParentHash:   header.ParentHash,
		Miner:        header.Coinbase,
		Number:       header.Number.Uint64(),
		GasLimit:     header.GasLimit,
		BaseFee:      header.BaseFee,
		Timestamp:    header.Time,
		Transactions: txs,
		StateRoot:    header.Root,
		GasUsed:      header.GasUsed,
		ReceiptRoot:  header.ReceiptHash,
		LogsBloom:    header.Bloom.Bytes(),
		Hash:         block.Hash(),
	})
}

// blockPayload is the wire form of a block: the fields of the engine API's
// ExecutableL2Data that the block hash covers, and the hash. Fields the hash
// does not cover (NextL1MessageIndex, WithdrawTrieRoot) are left out and
// every field has one encoding, so that a hash names exactly one payload.
// Otherwise a peer could hand out a damaged copy of a valid block that still
// carries its hash and its leader's signature.
type blockPayload struct {
	ParentHash   common.Hash
	Miner        common.Address
	Number       uint64
	GasLimit     uint64
	BaseFee      []byte // 32 bytes, or empty if the block has no base fee
	Timestamp    uint64
	Transactions [][]byte
	StateRoot    common.Hash
	GasUsed      uint64
	ReceiptRoot  common.Hash
	LogsBloom    []byte // exactly 256 bytes
	Hash         common.Hash
}

func encodeBlock(block *catalyst.ExecutableL2Data) ([]byte, error) {
	if len(block.LogsBloom) > eth.BloomByteLength {
		return nil, fmt.Errorf("logs bloom has %d bytes", len(block.LogsBloom))
	}
	payload := blockPayload{
		ParentHash:   block.ParentHash,
		Miner:        block.Miner,
		Number:       block.Number,
		GasLimit:     block.GasLimit,
		Timestamp:    block.Timestamp,
		Transactions: block.Transactions,
		StateRoot:    block.StateRoot,
		GasUsed:      block.GasUsed,
		ReceiptRoot:  block.ReceiptRoot,
		LogsBloom:    eth.BytesToBloom(block.LogsBloom).Bytes(),
		Hash:         block.Hash,
	}
	if block.BaseFee != nil {
		if block.BaseFee.Sign() < 0 || block.BaseFee.BitLen() > 256 {
			return nil, fmt.Errorf("base fee %s out of range", block.BaseFee)
		}
		payload.BaseFee = block.BaseFee.FillBytes(make([]byte, 32))
	}
	return rlp.EncodeToBytes(&payload)
}

// decodeBlock parses a payload and rejects it unless it is the canonical
// encoding of a block whose declared hash is the hash of its content.
// NextL1MessageIndex is left zero: see Executor.nextL1MessageIndex.
func decodeBlock(payload []byte) (*catalyst.ExecutableL2Data, error) {
	var p blockPayload
	if err := rlp.DecodeBytes(payload, &p); err != nil {
		return nil, fmt.Errorf("decode block: %w", err)
	}
	if len(p.LogsBloom) != eth.BloomByteLength {
		return nil, fmt.Errorf("decode block: logs bloom has %d bytes", len(p.LogsBloom))
	}
	block := &catalyst.ExecutableL2Data{
		ParentHash:   p.ParentHash,
		Miner:        p.Miner,
		Number:       p.Number,
		GasLimit:     p.GasLimit,
		Timestamp:    p.Timestamp,
		Transactions: p.Transactions,
		StateRoot:    p.StateRoot,
		GasUsed:      p.GasUsed,
		ReceiptRoot:  p.ReceiptRoot,
		LogsBloom:    p.LogsBloom,
		Hash:         p.Hash,
	}
	if block.Transactions == nil {
		block.Transactions = [][]byte{} // the engine API wants [] rather than null
	}
	switch len(p.BaseFee) {
	case 0:
	case 32:
		block.BaseFee = new(big.Int).SetBytes(p.BaseFee)
	default:
		return nil, fmt.Errorf("decode block: base fee has %d bytes", len(p.BaseFee))
	}
	hash, err := computeBlockHash(block)
	if err != nil {
		return nil, err
	}
	if hash != block.Hash {
		return nil, fmt.Errorf("block hash mismatch: declared %s, computed %s", block.Hash, hash)
	}
	if canonical, err := encodeBlock(block); err != nil || !bytes.Equal(canonical, payload) {
		return nil, errors.New("decode block: payload is not canonically encoded")
	}
	return block, nil
}

// computeBlockHash recomputes a block's hash from its content. It must stay
// in step with geth's catalyst.executableDataToBlock: difficulty 0, nonce 0,
// no uncles and no extra data are constants of the L2 consensus engine.
func computeBlockHash(block *catalyst.ExecutableL2Data) (common.Hash, error) {
	txs := make(eth.Transactions, len(block.Transactions))
	for i, raw := range block.Transactions {
		var tx eth.Transaction
		if err := tx.UnmarshalBinary(raw); err != nil {
			return common.Hash{}, fmt.Errorf("decode tx %d: %w", i, err)
		}
		// The transaction root is computed from the decoded transaction, so
		// the bytes must be the ones it encodes to.
		if canonical, err := tx.MarshalBinary(); err != nil || !bytes.Equal(canonical, raw) {
			return common.Hash{}, fmt.Errorf("tx %d is not canonically encoded", i)
		}
		txs[i] = &tx
	}
	header := &eth.Header{
		ParentHash:  block.ParentHash,
		UncleHash:   eth.EmptyUncleHash,
		Coinbase:    block.Miner,
		Root:        block.StateRoot,
		TxHash:      eth.DeriveSha(txs, trie.NewStackTrie(nil)),
		ReceiptHash: block.ReceiptRoot,
		Bloom:       eth.BytesToBloom(block.LogsBloom),
		Difficulty:  new(big.Int),
		Number:      new(big.Int).SetUint64(block.Number),
		GasLimit:    block.GasLimit,
		GasUsed:     block.GasUsed,
		Time:        block.Timestamp,
		Extra:       []byte{},
		BaseFee:     block.BaseFee,
	}
	return header.Hash(), nil
}
