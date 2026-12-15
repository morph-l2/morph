package node

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"math"
	"math/big"
	"strings"
	"time"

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

	"morph-l2/node/hotstuff"
	"morph-l2/node/types"
)

const (
	// A consensus operation gets one deadline across all its RPCs, with no
	// backoff. HotStuff can retry in a later view if the EL is unavailable.
	executionTimeout = 500 * time.Millisecond

	// Bound work on untrusted proposals before allocating the transaction
	// array or building a trie. Leave headroom over the EL's 720 KiB L2
	// transaction budget for L1 messages (not charged against that budget).
	maxBlockBytes        = 8 << 20
	maxBlockTransactions = 8192
)

// Executor is HotStuff's view of the L2 execution layer (geth). The
// consensus hands it opaque block payloads; the executor builds them through
// the engine API, checks what a validator must check before voting for one,
// and executes them.
type Executor struct {
	l2Client            *ethclient.Client
	engineClient        *authclient.Client
	l1MsgReader         types.L1MessageReader
	maxL1MsgNumPerBlock uint64

	logger  tmlog.Logger
	metrics *Metrics
}

var _ hotstuff.Executor = (*Executor)(nil)

// NewExecutor connects to the execution layer. l1MsgReader is the node's own
// view of the L1 message queue, used to fill blocks and to check them.
func NewExecutor(config *Config, l1MsgReader types.L1MessageReader) (*Executor, error) {
	logger := config.Logger.With("module", "executor")
	ctx, cancel := context.WithTimeout(context.Background(), executionTimeout)
	defer cancel()
	aClient, err := authclient.DialContext(ctx, config.L2.EngineAddr, config.L2.JwtSecret)
	if err != nil {
		return nil, err
	}
	eClient, err := ethclient.DialContext(ctx, config.L2.EthAddr)
	if err != nil {
		return nil, err
	}
	return &Executor{
		l2Client:            eClient,
		engineClient:        aClient,
		l1MsgReader:         l1MsgReader,
		maxL1MsgNumPerBlock: config.MaxL1MessageNumPerBlock,
		logger:              logger,
		metrics:             PrometheusMetrics("morphnode"),
	}, nil
}

func (e *Executor) GenesisHash() (common.Hash, error) {
	ctx, cancel := context.WithTimeout(context.Background(), executionTimeout)
	defer cancel()
	header, err := e.l2Client.HeaderByNumber(ctx, big.NewInt(0))
	if err != nil {
		return common.Hash{}, err
	}
	return header.Hash(), nil
}

func (e *Executor) HasBlock(hash common.Hash) bool {
	ctx, cancel := context.WithTimeout(context.Background(), executionTimeout)
	defer cancel()
	_, err := e.l2Client.HeaderByHash(ctx, hash)
	if err != nil && !errors.Is(err, ethereum.NotFound) {
		e.logger.Error("failed to look up block", "hash", hash, "err", err)
	}
	return err == nil
}

// BuildBlock assembles a block on top of parent from the L1 messages that
// follow the parent's and the execution layer's transaction pool.
func (e *Executor) BuildBlock(parent common.Hash) ([]byte, error) {
	ctx, cancel := context.WithTimeout(context.Background(), executionTimeout)
	defer cancel()
	parentHeader, err := e.l2Client.HeaderByHash(ctx, parent)
	if err != nil {
		return nil, fmt.Errorf("read parent %s: %w", parent, err)
	}
	fromIndex := parentHeader.NextL1MsgIndex
	var l1Messages []types.L1Message
	if count := min(e.maxL1MsgNumPerBlock, maxBlockTransactions, math.MaxUint64-fromIndex); count > 0 {
		l1Messages = e.l1MsgReader.ReadL1MessagesInRange(fromIndex, fromIndex+count-1)
	}
	transactions := make(eth.Transactions, len(l1Messages))
	for i, l1Message := range l1Messages {
		if l1Message.QueueIndex != fromIndex+uint64(i) {
			e.logger.Error("unexpected l1message queue index", "expected", fromIndex+uint64(i), "actual", l1Message.QueueIndex)
			return nil, types.ErrInvalidL1MessageOrder
		}
		transactions[i] = eth.NewTx(&l1Message.L1MessageTx)
	}

	timestamp := uint64(time.Now().Unix())
	block, err := e.engineClient.AssembleL2BlockV2(ctx, parent, &timestamp, transactions)
	if err != nil {
		return nil, err
	}
	if block == nil || block.ParentHash != parent || block.Number != parentHeader.Number.Uint64()+1 {
		return nil, errors.New("invalid block returned by engine_assembleL2BlockV2")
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
	ctx, cancel := context.WithTimeout(context.Background(), executionTimeout)
	defer cancel()
	_, err := e.checkedBlock(ctx, payload)
	return err
}

// checkedBlock binds the queue cursor to the executed parent. The cursor is
// not signed by the block hash, so it must never come from the wire. Check
// it and the deposits on every apply, including observer and repair paths.
func (e *Executor) checkedBlock(ctx context.Context, payload []byte) (*catalyst.ExecutableL2Data, error) {
	block, err := decodeBlock(payload)
	if err != nil {
		return nil, err
	}
	parent, err := e.l2Client.HeaderByHash(ctx, block.ParentHash)
	if err != nil {
		return nil, fmt.Errorf("%w: read parent %s: %w", hotstuff.ErrNotReady, block.ParentHash, err)
	}
	if block.Number != parent.Number.Uint64()+1 {
		return nil, fmt.Errorf("wrong block number %d after %s", block.Number, parent.Number)
	}
	if err := e.validateL1Messages(block, parent.NextL1MsgIndex); err != nil {
		return nil, err
	}
	return block, nil
}

// ApplyBlock executes the block, allowing geth to update its canonical head
// even if the parent is on a different branch. A transport failure is not a
// verdict on the block; do not retry in the consensus loop.
func (e *Executor) ApplyBlock(payload []byte) error {
	ctx, cancel := context.WithTimeout(context.Background(), executionTimeout)
	defer cancel()
	block, err := e.checkedBlock(ctx, payload)
	if err != nil {
		return err
	}
	header, err := e.engineClient.NewL2BlockV2(ctx, block)
	if err != nil {
		var rejected rpc.Error
		switch {
		case !errors.As(err, &rejected), strings.Contains(err.Error(), types.ParentNotFoundError):
			return fmt.Errorf("%w: %w", hotstuff.ErrNotReady, err)
		case err.Error() != types.BlockAlreadyKnownError:
			return err
		}
	} else if header == nil || header.Hash() != block.Hash {
		return fmt.Errorf("%w: unexpected header from engine_newL2BlockV2", hotstuff.ErrNotReady)
	}
	e.metrics.Height.Set(float64(block.Number))
	e.metrics.NextL1MessageQueueIndex.Set(float64(block.NextL1MessageIndex))
	e.logger.Debug("applied block", "number", block.Number, "hash", block.Hash, "txs", len(block.Transactions))
	return nil
}

// GetBlock returns the payload of a block the execution layer has stored.
func (e *Executor) GetBlock(hash common.Hash) ([]byte, error) {
	ctx, cancel := context.WithTimeout(context.Background(), executionTimeout)
	defer cancel()
	block, err := e.l2Client.BlockByHash(ctx, hash)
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
	Transactions blockTransactions
	StateRoot    common.Hash
	GasUsed      uint64
	ReceiptRoot  common.Hash
	LogsBloom    []byte // exactly 256 bytes
	Hash         common.Hash
}

// Limit the count during decoding: even a small RLP list can contain
// millions of empty byte strings, each decoded into a separate slice.
type blockTransactions [][]byte

func (txs *blockTransactions) DecodeRLP(s *rlp.Stream) error {
	if _, err := s.List(); err != nil {
		return err
	}
	*txs = nil
	for s.MoreDataInList() {
		if len(*txs) >= maxBlockTransactions {
			return errors.New("too many block transactions")
		}
		raw, err := s.Bytes()
		if err != nil {
			return err
		}
		*txs = append(*txs, raw)
	}
	return s.ListEnd()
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
	if len(payload.Transactions) > maxBlockTransactions {
		return nil, errors.New("too many block transactions")
	}
	encoded, err := rlp.EncodeToBytes(&payload)
	if len(encoded) > maxBlockBytes {
		return nil, errors.New("block payload too large")
	}
	return encoded, err
}

// decodeBlock parses a payload and rejects it unless it is the canonical
// encoding of a block whose declared hash is the hash of its content.
// NextL1MessageIndex is left zero: see Executor.checkedBlock.
func decodeBlock(payload []byte) (*catalyst.ExecutableL2Data, error) {
	if len(payload) > maxBlockBytes {
		return nil, errors.New("block payload too large")
	}
	var p blockPayload
	if err := rlp.DecodeBytes(payload, &p); err != nil {
		return nil, fmt.Errorf("decode block: %w", err)
	}
	// geth constructs the header number through int64.
	if p.Number > math.MaxInt64 {
		return nil, errors.New("decode block: number out of range")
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
