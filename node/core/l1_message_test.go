package node

import (
	"math/big"
	"testing"

	"github.com/morph-l2/go-ethereum/common"
	eth "github.com/morph-l2/go-ethereum/core/types"
	"github.com/morph-l2/go-ethereum/eth/catalyst"
	"github.com/morph-l2/go-ethereum/rlp"
	"github.com/stretchr/testify/require"
	tmlog "github.com/tendermint/tendermint/libs/log"

	"morph-l2/node/alpenglow"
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
	executor := &Executor{l1MsgReader: reader, logger: tmlog.NewNopLogger()}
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
		require.ErrorIs(t, err, alpenglow.ErrNotReady)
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
		require.NotErrorIs(t, err, alpenglow.ErrNotReady, "a forged deposit is invalid for good")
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

	t.Run("the next L1 message index follows the last message included", func(t *testing.T) {
		next, err := executor.nextL1MessageIndex(&catalyst.ExecutableL2Data{
			Transactions: [][]byte{l1Txs[0], l1Txs[1], l1Txs[2], testL2Tx()},
		})
		require.NoError(t, err)
		require.Equal(t, uint64(parentNext+3), next)
	})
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
