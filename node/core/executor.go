package node

import (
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

// DecodeBlock returns the block's hash, parent hash and number. The hash is
// recomputed from the content: the declared one is only accepted if it matches.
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
func (e *Executor) ValidateBlock(payload []byte) error {
	block, err := decodeBlock(payload)
	if err != nil {
		return err
	}
	parentHeader, err := e.l2Client.HeaderByHash(context.Background(), block.ParentHash)
	if err != nil {
		return fmt.Errorf("read parent %s: %w", block.ParentHash, err)
	}
	return e.validateL1Messages(block, parentHeader.NextL1MsgIndex)
}

// ApplyBlock executes the block and makes it the head of the chain. The
// execution layer reorganizes the chain if the block is on another branch.
func (e *Executor) ApplyBlock(payload []byte) error {
	block, err := decodeBlock(payload)
	if err != nil {
		return err
	}
	if _, err := e.l2Client.NewL2BlockV2(context.Background(), block); err != nil &&
		!strings.Contains(err.Error(), types.BlockAlreadyKnownError) {
		return err
	}
	e.metrics.Height.Set(float64(block.Number))
	e.metrics.NextL1MessageQueueIndex.Set(float64(block.NextL1MessageIndex))
	e.logger.Debug("applied block", "number", block.Number, "hash", block.Hash, "txs", len(block.Transactions))
	return nil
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
		ParentHash:         header.ParentHash,
		Miner:              header.Coinbase,
		Number:             header.Number.Uint64(),
		GasLimit:           header.GasLimit,
		BaseFee:            header.BaseFee,
		Timestamp:          header.Time,
		Transactions:       txs,
		StateRoot:          header.Root,
		GasUsed:            header.GasUsed,
		ReceiptRoot:        header.ReceiptHash,
		LogsBloom:          header.Bloom.Bytes(),
		NextL1MessageIndex: header.NextL1MsgIndex,
		Hash:               block.Hash(),
	})
}

// blockPayload is the wire form of a block: the engine API's ExecutableL2Data.
type blockPayload struct {
	ParentHash         common.Hash
	Miner              common.Address
	Number             uint64
	GasLimit           uint64
	BaseFee            []byte // 32 bytes, or empty if the block has no base fee
	Timestamp          uint64
	Transactions       [][]byte
	StateRoot          common.Hash
	GasUsed            uint64
	ReceiptRoot        common.Hash
	LogsBloom          []byte
	WithdrawTrieRoot   common.Hash
	NextL1MessageIndex uint64
	Hash               common.Hash
}

func encodeBlock(block *catalyst.ExecutableL2Data) ([]byte, error) {
	payload := blockPayload{
		ParentHash:         block.ParentHash,
		Miner:              block.Miner,
		Number:             block.Number,
		GasLimit:           block.GasLimit,
		Timestamp:          block.Timestamp,
		Transactions:       block.Transactions,
		StateRoot:          block.StateRoot,
		GasUsed:            block.GasUsed,
		ReceiptRoot:        block.ReceiptRoot,
		LogsBloom:          block.LogsBloom,
		WithdrawTrieRoot:   block.WithdrawTrieRoot,
		NextL1MessageIndex: block.NextL1MessageIndex,
		Hash:               block.Hash,
	}
	if block.BaseFee != nil {
		if block.BaseFee.Sign() < 0 || block.BaseFee.BitLen() > 256 {
			return nil, fmt.Errorf("base fee %s out of range", block.BaseFee)
		}
		payload.BaseFee = block.BaseFee.FillBytes(make([]byte, 32))
	}
	return rlp.EncodeToBytes(&payload)
}

// decodeBlock parses a payload and rejects it unless its declared hash is the
// hash of its content.
func decodeBlock(payload []byte) (*catalyst.ExecutableL2Data, error) {
	var p blockPayload
	if err := rlp.DecodeBytes(payload, &p); err != nil {
		return nil, fmt.Errorf("decode block: %w", err)
	}
	if len(p.LogsBloom) > eth.BloomByteLength {
		return nil, fmt.Errorf("decode block: logs bloom has %d bytes", len(p.LogsBloom))
	}
	block := &catalyst.ExecutableL2Data{
		ParentHash:         p.ParentHash,
		Miner:              p.Miner,
		Number:             p.Number,
		GasLimit:           p.GasLimit,
		Timestamp:          p.Timestamp,
		Transactions:       p.Transactions,
		StateRoot:          p.StateRoot,
		GasUsed:            p.GasUsed,
		ReceiptRoot:        p.ReceiptRoot,
		LogsBloom:          p.LogsBloom,
		WithdrawTrieRoot:   p.WithdrawTrieRoot,
		NextL1MessageIndex: p.NextL1MessageIndex,
		Hash:               p.Hash,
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
	return block, nil
}

// computeBlockHash recomputes a block's hash from its content. It must stay
// in step with geth's catalyst.executableDataToBlock: difficulty 0, nonce 0,
// no uncles and no extra data are constants of the L2 consensus engine.
//
// NextL1MessageIndex and WithdrawTrieRoot are not part of the header hash.
// The first is derived by the execution layer and checked there when the
// block is applied; the second is not read on the apply path.
func computeBlockHash(block *catalyst.ExecutableL2Data) (common.Hash, error) {
	txs := make(eth.Transactions, len(block.Transactions))
	for i, raw := range block.Transactions {
		var tx eth.Transaction
		if err := tx.UnmarshalBinary(raw); err != nil {
			return common.Hash{}, fmt.Errorf("decode tx %d: %w", i, err)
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
