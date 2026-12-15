package node

import (
	"context"
	"errors"
	"math"
	"math/big"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/morph-l2/go-ethereum/common"
	eth "github.com/morph-l2/go-ethereum/core/types"
	"github.com/morph-l2/go-ethereum/eth/catalyst"
	"github.com/morph-l2/go-ethereum/ethclient"
	"github.com/morph-l2/go-ethereum/ethclient/authclient"
	"github.com/morph-l2/go-ethereum/rlp"
	"github.com/morph-l2/go-ethereum/rpc"
	"github.com/stretchr/testify/require"
	tmlog "github.com/tendermint/tendermint/libs/log"

	"morph-l2/node/hotstuff"
	"morph-l2/node/types"
)

func testL1Message(index uint64) types.L1Message {
	to := common.BigToAddress(big.NewInt(1))
	return types.L1Message{
		L1TxHash: common.BigToHash(new(big.Int).SetUint64(index)),
		L1MessageTx: eth.L1MessageTx{
			QueueIndex: index,
			Gas:        21000,
			To:         &to,
			Value:      big.NewInt(100),
			Sender:     common.BigToAddress(new(big.Int).SetUint64(index)),
		},
	}
}

func testL2Tx() []byte {
	bz, _ := eth.NewTx(&eth.LegacyTx{Nonce: 1, GasPrice: big.NewInt(1000000000), Gas: 21000, Value: big.NewInt(2000)}).MarshalBinary()
	return bz
}

func TestValidateL1Messages(t *testing.T) {
	// The parent's next L1 message index is 5; this node has synced messages 5..14.
	const parentNext = 5
	reader := &testL1MsgReader{}
	var l1Txs [][]byte
	for i := uint64(parentNext); i < parentNext+10; i++ {
		msg := testL1Message(i)
		reader.add(msg)
		bz, err := eth.NewTx(&msg.L1MessageTx).MarshalBinary()
		require.NoError(t, err)
		l1Txs = append(l1Txs, bz)
	}
	executor := &Executor{l1MsgReader: reader, maxL1MsgNumPerBlock: 100, logger: tmlog.NewNopLogger()}
	validate := func(txs ...[]byte) error {
		return executor.validateL1Messages(&catalyst.ExecutableL2Data{Transactions: txs}, parentNext)
	}

	require.NoError(t, validate(l1Txs...))
	require.NoError(t, validate(append(append([][]byte{}, l1Txs[:3]...), testL2Tx())...), "L1 messages followed by L2 transactions")
	require.NoError(t, validate(testL2Tx()), "no L1 message at all")

	t.Run("a message this node has not synced yet is not ready, not invalid", func(t *testing.T) {
		msg := testL1Message(parentNext + 10)
		bz, _ := eth.NewTx(&msg.L1MessageTx).MarshalBinary()
		err := validate(append(append([][]byte{}, l1Txs...), bz)...)
		require.ErrorIs(t, err, hotstuff.ErrNotReady)
		require.ErrorIs(t, err, types.ErrUnknownL1Message)

		// Once the node has synced it, the same block is valid.
		reader.add(msg)
		defer delete(reader.stored, msg.QueueIndex)
		require.NoError(t, validate(append(append([][]byte{}, l1Txs...), bz)...))
	})

	t.Run("a message that differs from the one synced from L1", func(t *testing.T) {
		forged := testL1Message(parentNext)
		forged.Value = big.NewInt(1_000_000)
		bz, _ := eth.NewTx(&forged.L1MessageTx).MarshalBinary()
		err := validate(bz)
		require.ErrorIs(t, err, types.ErrUnknownL1Message)
		require.NotErrorIs(t, err, hotstuff.ErrNotReady, "a forged deposit is invalid for good")
	})

	t.Run("messages out of order", func(t *testing.T) {
		swapped := append([][]byte{}, l1Txs...)
		swapped[3], swapped[4] = swapped[4], swapped[3]
		require.ErrorIs(t, validate(swapped...), types.ErrInvalidL1MessageOrder)
	})

	t.Run("a gap in the queue", func(t *testing.T) {
		require.ErrorIs(t, validate(l1Txs[1], l1Txs[2]), types.ErrInvalidL1MessageOrder, "does not start at the parent's index")
		require.ErrorIs(t, validate(l1Txs[0], l1Txs[2]), types.ErrInvalidL1MessageOrder)
	})

	t.Run("an L1 message after an L2 transaction", func(t *testing.T) {
		require.ErrorIs(t, validate(l1Txs[0], testL2Tx(), l1Txs[1]), types.ErrInvalidL1MessageOrder)
	})

	t.Run("too many L1 messages", func(t *testing.T) {
		limited := *executor
		limited.maxL1MsgNumPerBlock = 1
		require.ErrorIs(t, limited.validateL1Messages(&catalyst.ExecutableL2Data{Transactions: l1Txs[:2]}, parentNext), types.ErrInvalidL1MessageOrder)
	})

	t.Run("next index cannot wrap", func(t *testing.T) {
		msg := testL1Message(math.MaxUint64)
		bz, err := eth.NewTx(&msg.L1MessageTx).MarshalBinary()
		require.NoError(t, err)
		require.ErrorIs(t, executor.validateL1Messages(&catalyst.ExecutableL2Data{Transactions: [][]byte{bz}}, math.MaxUint64), types.ErrInvalidL1MessageOrder)
	})
}

// Use the real HTTP clients so this also exercises RPC error classification
// and the per-operation deadline, not just local validation.
type executionRPC struct {
	parent eth.Header
	calls  atomic.Int32
}

func (r *executionRPC) GetBlockByHash(common.Hash, bool) *eth.Header { return &r.parent }

func (r *executionRPC) NewL2BlockV2(ctx context.Context, b catalyst.ExecutableL2Data) (*eth.Header, error) {
	if b.NextL1MessageIndex != r.parent.NextL1MsgIndex+1 {
		return nil, errors.New("incorrect queue cursor")
	}
	if r.calls.Add(1) == 1 {
		return nil, errors.New("invalid state root")
	}
	select {
	case <-ctx.Done():
		return nil, ctx.Err()
	case <-time.After(3 * time.Second):
		return nil, errors.New("client failed to cancel")
	}
}

func TestApplyBlockChecksDepositsAndBoundsExecution(t *testing.T) {
	api := &executionRPC{parent: eth.Header{Number: big.NewInt(6), Difficulty: new(big.Int), NextL1MsgIndex: 5}}
	server := rpc.NewServer()
	defer server.Stop()
	require.NoError(t, server.RegisterName("eth", api))
	require.NoError(t, server.RegisterName("engine", api))
	http := httptest.NewServer(server)
	defer http.Close()
	client, err := ethclient.Dial(http.URL)
	require.NoError(t, err)
	defer client.Close()
	engine, err := authclient.DialContext(context.Background(), http.URL, [32]byte{})
	require.NoError(t, err)
	reader := &testL1MsgReader{}
	executor := &Executor{l2Client: client, engineClient: engine, l1MsgReader: reader,
		maxL1MsgNumPerBlock: 100, logger: tmlog.NewNopLogger(), metrics: NopMetrics()}
	msg := testL1Message(5)
	raw, err := eth.NewTx(&msg.L1MessageTx).MarshalBinary()
	require.NoError(t, err)
	block := &catalyst.ExecutableL2Data{ParentHash: api.parent.Hash(), Number: 7,
		Transactions: [][]byte{raw}, BaseFee: big.NewInt(1), NextL1MessageIndex: 999}
	block.Hash, err = computeBlockHash(block)
	require.NoError(t, err)
	payload, err := encodeBlock(block)
	require.NoError(t, err)

	require.ErrorIs(t, executor.ApplyBlock(payload), hotstuff.ErrNotReady)
	other := msg
	other.Value = big.NewInt(42)
	reader.add(other)
	require.ErrorIs(t, executor.ApplyBlock(payload), types.ErrUnknownL1Message)
	require.Zero(t, api.calls.Load())

	reader.add(msg)
	require.NoError(t, executor.ValidateBlock(payload))
	err = executor.ApplyBlock(payload)
	require.ErrorContains(t, err, "invalid state root")
	require.NotErrorIs(t, err, hotstuff.ErrNotReady)
	require.EqualValues(t, 1, api.calls.Load())

	err = executor.ApplyBlock(payload)
	require.ErrorIs(t, err, hotstuff.ErrNotReady)
	require.ErrorIs(t, err, context.DeadlineExceeded)
	require.EqualValues(t, 2, api.calls.Load())
}

func TestBlockPayloadBindsHash(t *testing.T) {
	block := &catalyst.ExecutableL2Data{
		ParentHash:   common.HexToHash("0x01"),
		Number:       7,
		GasLimit:     30_000_000,
		BaseFee:      big.NewInt(0), // zero is not the same as absent
		Timestamp:    1_700_000_000,
		Transactions: [][]byte{testL2Tx()},
		StateRoot:    common.HexToHash("0x02"),
		GasUsed:      21000,
		ReceiptRoot:  common.HexToHash("0x03"),
		LogsBloom:    make([]byte, eth.BloomByteLength),
	}
	hash, err := computeBlockHash(block)
	require.NoError(t, err)
	block.Hash = hash

	payload, err := encodeBlock(block)
	require.NoError(t, err)
	decoded, err := decodeBlock(payload)
	require.NoError(t, err)
	require.NotNil(t, decoded.BaseFee)
	require.Zero(t, decoded.BaseFee.Cmp(block.BaseFee))
	decoded.BaseFee = block.BaseFee // equal values, but big.Int zero has two representations
	require.Equal(t, block, decoded)

	executor := &Executor{}
	gotHash, gotParent, gotNumber, err := executor.DecodeBlock(payload)
	require.NoError(t, err)
	require.Equal(t, hash, gotHash)
	require.Equal(t, block.ParentHash, gotParent)
	require.Equal(t, uint64(7), gotNumber)

	// Fields the hash does not cover are not part of the payload: two engine
	// API blocks that differ only in them encode to the same bytes.
	other := *block
	other.NextL1MessageIndex = 99
	other.WithdrawTrieRoot = common.HexToHash("0x04")
	samePayload, err := encodeBlock(&other)
	require.NoError(t, err)
	require.Equal(t, payload, samePayload)

	// A block without a base fee hashes differently from one with a zero base fee.
	noBaseFee := *block
	noBaseFee.BaseFee = nil
	otherHash, err := computeBlockHash(&noBaseFee)
	require.NoError(t, err)
	require.NotEqual(t, hash, otherHash)

	// Any change to the content is caught, because the declared hash no longer matches.
	tamper := func(change func(p *blockPayload)) error {
		var p blockPayload
		require.NoError(t, rlp.DecodeBytes(payload, &p))
		change(&p)
		tampered, err := rlp.EncodeToBytes(&p)
		require.NoError(t, err)
		_, err = decodeBlock(tampered)
		return err
	}
	require.NoError(t, tamper(func(p *blockPayload) {}))
	require.ErrorContains(t, tamper(func(p *blockPayload) { p.StateRoot = common.HexToHash("0xbad") }), "hash mismatch")
	require.ErrorContains(t, tamper(func(p *blockPayload) { p.Transactions = nil }), "hash mismatch")
	require.ErrorContains(t, tamper(func(p *blockPayload) { p.BaseFee = nil }), "hash mismatch")
	require.Error(t, tamper(func(p *blockPayload) { p.Transactions = [][]byte{{0x01, 0x02}} }))

	// A change that leaves the hash alone is caught too: a hash names one payload.
	// A shorter bloom is left-padded when hashed, so it hashes the same.
	require.ErrorContains(t, tamper(func(p *blockPayload) { p.LogsBloom = p.LogsBloom[1:] }), "logs bloom")
	require.ErrorContains(t, tamper(func(p *blockPayload) { p.LogsBloom = make([]byte, eth.BloomByteLength+1) }), "logs bloom")
	require.ErrorContains(t, tamper(func(p *blockPayload) { p.Number = math.MaxUint64 }), "number")
	require.ErrorContains(t, tamper(func(p *blockPayload) { p.Transactions = make([][]byte, maxBlockTransactions+1) }), "too many")
	_, err = decodeBlock(make([]byte, maxBlockBytes+1))
	require.ErrorContains(t, err, "too large")
	_, err = decodeBlock(append(append([]byte{}, payload...), 0x00))
	require.Error(t, err, "trailing bytes")
}

var _ types.L1MessageReader = (*testL1MsgReader)(nil)

type testL1MsgReader struct {
	stored map[uint64]types.L1Message
}

func (r *testL1MsgReader) add(msg types.L1Message) {
	if r.stored == nil {
		r.stored = make(map[uint64]types.L1Message)
	}
	r.stored[msg.QueueIndex] = msg
}

func (r *testL1MsgReader) GetL1Message(index uint64, _ common.Hash) (*types.L1Message, error) {
	if msg, ok := r.stored[index]; ok {
		return &msg, nil
	}
	return nil, nil
}

func (r *testL1MsgReader) ReadL1MessagesInRange(start, end uint64) []types.L1Message {
	var msgs []types.L1Message
	for i := start; i <= end; i++ {
		if msg, ok := r.stored[i]; ok {
			msgs = append(msgs, msg)
		}
	}
	return msgs
}

func (r *testL1MsgReader) LatestSynced() uint64 { return 0 }
