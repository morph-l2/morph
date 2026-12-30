package derivation

import (
	"context"
	"encoding/json"
	"math/big"
	"os"
	"testing"

	"github.com/morph-l2/go-ethereum/common"
	"github.com/morph-l2/go-ethereum/common/hexutil"
	eth "github.com/morph-l2/go-ethereum/core/types"
	"github.com/morph-l2/go-ethereum/ethclient"
	"github.com/morph-l2/go-ethereum/rpc"
	"github.com/stretchr/testify/require"
	tmlog "github.com/tendermint/tendermint/libs/log"

	nodedb "morph-l2/node/db"
)

// reorgTestL1 is an L1 that answers eth_getBlockByNumber with the headers it
// is given, as the JSON an L1 node sends.
type reorgTestL1 struct {
	headers map[uint64]json.RawMessage
}

func (l1 *reorgTestL1) GetBlockByNumber(_ context.Context, number string, _ bool) (json.RawMessage, error) {
	height, err := hexutil.DecodeUint64(number)
	if err != nil {
		return nil, err
	}
	return l1.headers[height], nil
}

// extend puts a chain of Amsterdam headers on top of what is below from,
// replacing whatever was at those heights. Chains built with different salts
// differ in every block.
func (l1 *reorgTestL1) extend(t *testing.T, from, to uint64, salt byte) {
	t.Helper()
	zero := uint64(0)
	for height := from; height <= to; height++ {
		root := common.BigToHash(new(big.Int).SetUint64(height))
		slot := height
		header := &eth.Header{
			Number:              new(big.Int).SetUint64(height),
			Difficulty:          big.NewInt(0),
			GasLimit:            30_000_000,
			Time:                height,
			Extra:               []byte{salt},
			BaseFee:             big.NewInt(7),
			WithdrawalsHash:     &root,
			BlobGasUsed:         &zero,
			ExcessBlobGas:       &zero,
			ParentBeaconRoot:    &root,
			RequestsHash:        &root,
			BlockAccessListHash: &root,
			SlotNumber:          &slot,
		}
		encoded, err := json.Marshal(header)
		require.NoError(t, err)
		l1.headers[height] = encoded
	}
}

func newReorgTestDerivation(t *testing.T, l1 *reorgTestL1, startHeight, checkDepth uint64) (*Derivation, *nodedb.Store) {
	t.Helper()
	server := rpc.NewServer()
	require.NoError(t, server.RegisterName("eth", l1))
	rpcClient := rpc.DialInProc(server)
	t.Cleanup(server.Stop)
	t.Cleanup(rpcClient.Close)

	store := nodedb.NewMemoryStore()
	d := newFixtureDerivation(t)
	d.ctx = context.Background()
	d.db = store
	d.l1Client = ethclient.NewClient(rpcClient)
	d.logger = tmlog.NewNopLogger()
	d.startHeight = startHeight
	d.reorgCheckDepth = checkDepth
	return d, store
}

// The reorg check compares hashes computed from the headers the L1 client
// decodes, so the client has to hash every field of an L1 header. The header
// is Hoodi block 4317309, after Amsterdam: it has a block access list hash
// and a slot number.
func TestL1HeaderHashIsTheOneL1Reports(t *testing.T) {
	raw, err := os.ReadFile("testdata/hoodi_amsterdam_header.json")
	require.NoError(t, err)
	var reported struct {
		Number              hexutil.Uint64  `json:"number"`
		Hash                common.Hash     `json:"hash"`
		BlockAccessListHash *common.Hash    `json:"blockAccessListHash"`
		SlotNumber          *hexutil.Uint64 `json:"slotNumber"`
	}
	require.NoError(t, json.Unmarshal(raw, &reported))
	require.NotNil(t, reported.BlockAccessListHash)
	require.NotNil(t, reported.SlotNumber)

	height := uint64(reported.Number)
	d, _ := newReorgTestDerivation(t, &reorgTestL1{headers: map[uint64]json.RawMessage{height: raw}}, height, DefaultReorgCheckDepth)

	header, err := d.l1Client.HeaderByNumber(d.ctx, new(big.Int).SetUint64(height))
	require.NoError(t, err)
	require.Equal(t, reported.Hash, header.Hash())
}

func TestDetectReorgFindsWhereTheChainChanged(t *testing.T) {
	const (
		start      = uint64(100)
		cursor     = uint64(160)
		checkDepth = uint64(20)
		changedAt  = uint64(151)
	)
	l1 := &reorgTestL1{headers: make(map[uint64]json.RawMessage)}
	l1.extend(t, start, cursor, 0)
	d, store := newReorgTestDerivation(t, l1, start, checkDepth)

	// Nothing recorded yet: nothing to compare.
	store.WriteLatestDerivationL1Height(cursor)
	reorgAt, err := d.detectReorg(d.ctx)
	require.NoError(t, err)
	require.Nil(t, reorgAt)

	require.NoError(t, d.recordL1Blocks(d.ctx, start, cursor))
	reorgAt, err = d.detectReorg(d.ctx)
	require.NoError(t, err)
	require.Nil(t, reorgAt)

	l1.extend(t, changedAt, cursor, 1)
	reorgAt, err = d.detectReorg(d.ctx)
	require.NoError(t, err)
	require.NotNil(t, reorgAt)
	require.Equal(t, changedAt, *reorgAt)

	require.NoError(t, d.handleL1Reorg(*reorgAt))
	require.Equal(t, changedAt-1, *store.ReadLatestDerivationL1Height())
	require.NotNil(t, store.ReadDerivationL1Block(changedAt-1))
	require.Empty(t, store.ReadDerivationL1BlockRange(changedAt, cursor))

	// What is left agrees with the chain, and so does what is scanned again.
	reorgAt, err = d.detectReorg(d.ctx)
	require.NoError(t, err)
	require.Nil(t, reorgAt)
	require.NoError(t, d.recordL1Blocks(d.ctx, changedAt, cursor))
	store.WriteLatestDerivationL1Height(cursor)
	reorgAt, err = d.detectReorg(d.ctx)
	require.NoError(t, err)
	require.Nil(t, reorgAt)
}

// A reorg deeper than the check depth is found one check depth per poll.
func TestDetectReorgBelowTheCheckDepth(t *testing.T) {
	const (
		start      = uint64(100)
		cursor     = uint64(160)
		checkDepth = uint64(20)
		changedAt  = uint64(110)
	)
	l1 := &reorgTestL1{headers: make(map[uint64]json.RawMessage)}
	l1.extend(t, start, cursor, 0)
	d, store := newReorgTestDerivation(t, l1, start, checkDepth)
	require.NoError(t, d.recordL1Blocks(d.ctx, start, cursor))
	store.WriteLatestDerivationL1Height(cursor)

	l1.extend(t, changedAt, cursor, 1)
	var reported []uint64
	for {
		reorgAt, err := d.detectReorg(d.ctx)
		require.NoError(t, err)
		if reorgAt == nil {
			break
		}
		reported = append(reported, *reorgAt)
		require.NoError(t, d.handleL1Reorg(*reorgAt))
	}
	require.Equal(t, []uint64{140, 119, 110}, reported)
	require.Equal(t, changedAt-1, *store.ReadLatestDerivationL1Height())
}
