package derivation

import (
	"context"
	"encoding/json"
	"math/big"
	"testing"

	"github.com/morph-l2/go-ethereum/common"
	"github.com/morph-l2/go-ethereum/common/hexutil"
	eth "github.com/morph-l2/go-ethereum/core/types"
	"github.com/morph-l2/go-ethereum/crypto"
	"github.com/morph-l2/go-ethereum/ethclient"
	"github.com/morph-l2/go-ethereum/rpc"
	"github.com/stretchr/testify/require"
	tmlog "github.com/tendermint/tendermint/libs/log"

	"morph-l2/bindings/bindings"
	nodedb "morph-l2/node/db"
	nodetypes "morph-l2/node/types"
)

const selectorCursorTestL1Height = uint64(42)

// selectorCursorTestDB is the smallest in-memory implementation needed to
// observe whether derivationBlock committed its L1 scan cursor. The L1 message
// methods are unused by these tests but are required by Database.
type selectorCursorTestDB struct {
	latestDerivation *uint64
	derivationBlocks map[uint64]*nodedb.DerivationL1Block
	batches          []*nodedb.DerivationBatch

	// Fault detection state; faultyStored mirrors the presence of the
	// persisted faulty batch list.
	faultyStored  bool
	faultyBatches []*nodedb.FaultyBatch
	localRoots    map[uint64]*nodedb.LocalBatchRoots
}

func newSelectorCursorTestDB() *selectorCursorTestDB {
	return &selectorCursorTestDB{
		derivationBlocks: make(map[uint64]*nodedb.DerivationL1Block),
		localRoots:       make(map[uint64]*nodedb.LocalBatchRoots),
	}
}

func (db *selectorCursorTestDB) ReadLatestDerivationL1Height() *uint64 {
	if db.latestDerivation == nil {
		return nil
	}
	value := *db.latestDerivation
	return &value
}

func (db *selectorCursorTestDB) WriteLatestDerivationL1Height(latest uint64) {
	db.latestDerivation = new(uint64)
	*db.latestDerivation = latest
}

func (db *selectorCursorTestDB) ReadDerivationL1BlockRange(from, to uint64) []*nodedb.DerivationL1Block {
	if from > to {
		return nil
	}
	blocks := make([]*nodedb.DerivationL1Block, 0, to-from+1)
	for height := from; height <= to; height++ {
		if block := db.derivationBlocks[height]; block != nil {
			copy := *block
			blocks = append(blocks, &copy)
		}
	}
	return blocks
}

func (db *selectorCursorTestDB) WriteDerivationL1Block(block *nodedb.DerivationL1Block) {
	copy := *block
	db.derivationBlocks[block.Number] = &copy
}

func (db *selectorCursorTestDB) DeleteDerivationL1BlocksFrom(height uint64) {
	for number := range db.derivationBlocks {
		if number >= height {
			delete(db.derivationBlocks, number)
		}
	}
}

func (db *selectorCursorTestDB) ReadDerivationBatches() []*nodedb.DerivationBatch {
	return append([]*nodedb.DerivationBatch(nil), db.batches...)
}

func (db *selectorCursorTestDB) WriteDerivationProgress(l1Height uint64, batches []*nodedb.DerivationBatch) {
	db.batches = append([]*nodedb.DerivationBatch(nil), batches...)
	db.WriteLatestDerivationL1Height(l1Height)
}

func (db *selectorCursorTestDB) ReadFaultyBatches() ([]*nodedb.FaultyBatch, bool) {
	return append([]*nodedb.FaultyBatch(nil), db.faultyBatches...), db.faultyStored
}

func (db *selectorCursorTestDB) ReadLocalBatchRoots() []*nodedb.LocalBatchRoots {
	all := make([]*nodedb.LocalBatchRoots, 0, len(db.localRoots))
	for _, roots := range db.localRoots {
		all = append(all, roots)
	}
	return all
}

func (db *selectorCursorTestDB) WriteDerivationProgressWithFaults(l1Height uint64, batches []*nodedb.DerivationBatch, update *nodedb.FaultDetectionUpdate) {
	if batches != nil {
		db.batches = append([]*nodedb.DerivationBatch(nil), batches...)
	}
	db.faultyStored = true
	db.faultyBatches = append([]*nodedb.FaultyBatch(nil), update.FaultyBatches...)
	for _, roots := range update.LocalRoots {
		db.localRoots[roots.BatchIndex] = roots
	}
	for _, batchIndex := range update.PrunedLocalRoots {
		delete(db.localRoots, batchIndex)
	}
	db.WriteLatestDerivationL1Height(l1Height)
}

func (db *selectorCursorTestDB) DeleteFaultDetectionState() {
	db.faultyStored = false
	db.faultyBatches = nil
	db.localRoots = make(map[uint64]*nodedb.LocalBatchRoots)
}

func (*selectorCursorTestDB) ReadLatestSyncedL1Height() *uint64 { return nil }

func (*selectorCursorTestDB) ReadL1MessagesInRange(uint64, uint64) []nodetypes.L1Message {
	return nil
}

func (*selectorCursorTestDB) ReadL1MessageByIndex(uint64) *nodetypes.L1Message { return nil }

func (*selectorCursorTestDB) WriteLatestSyncedL1Height(uint64) {}

func (*selectorCursorTestDB) WriteSyncedL1Messages([]nodetypes.L1Message, uint64) error {
	return nil
}

// selectorCursorEthAPI provides the exact JSON-RPC surface derivationBlock
// reaches before it either skips an unknown selector or aborts on malformed
// calldata.
type selectorCursorEthAPI struct {
	txs           []*eth.Transaction
	from          common.Address
	rollupAddress common.Address
	header        *eth.Header

	// logs, when set, replaces the default of one bare CommitBatch log per tx.
	logs []eth.Log
	// call, when set, answers eth_call; the default returns the word 1.
	call func(data []byte) (hexutil.Bytes, error)
}

func (api *selectorCursorEthAPI) BlockNumber(context.Context) (hexutil.Uint64, error) {
	return hexutil.Uint64(selectorCursorTestL1Height), nil
}

func (api *selectorCursorEthAPI) GetLogs(context.Context, map[string]interface{}) ([]eth.Log, error) {
	if api.logs != nil {
		return api.logs, nil
	}
	logs := make([]eth.Log, 0, len(api.txs))
	for _, tx := range api.txs {
		logs = append(logs, eth.Log{
			Address:     api.rollupAddress,
			Topics:      []common.Hash{RollupEventTopicHash},
			TxHash:      tx.Hash(),
			BlockHash:   api.header.Hash(),
			BlockNumber: selectorCursorTestL1Height,
		})
	}
	return logs, nil
}

func (api *selectorCursorEthAPI) Call(_ context.Context, args map[string]interface{}, _ string) (hexutil.Bytes, error) {
	if api.call != nil {
		for _, field := range []string{"input", "data"} {
			if encoded, ok := args[field].(string); ok {
				return api.call(hexutil.MustDecode(encoded))
			}
		}
	}
	// Rollup.lastCommittedBatchIndex() == 1.
	return common.LeftPadBytes([]byte{1}, 32), nil
}

func (api *selectorCursorEthAPI) GetTransactionByHash(_ context.Context, hash common.Hash) (json.RawMessage, error) {
	target := api.txs[0]
	for _, tx := range api.txs {
		if tx.Hash() == hash {
			target = tx
			break
		}
	}
	raw, err := target.MarshalJSON()
	if err != nil {
		return nil, err
	}
	var fields map[string]interface{}
	if err := json.Unmarshal(raw, &fields); err != nil {
		return nil, err
	}
	fields["blockNumber"] = hexutil.EncodeUint64(selectorCursorTestL1Height)
	fields["blockHash"] = api.header.Hash()
	fields["from"] = api.from
	return json.Marshal(fields)
}

func (api *selectorCursorEthAPI) GetBlockByNumber(context.Context, string, bool) (*eth.Header, error) {
	return api.header, nil
}

func TestDerivationBlockSelectorErrorControlsCursorAdvance(t *testing.T) {
	fixtureDerivation := newFixtureDerivation(t)
	rollupABI := fixtureDerivation.rollupABI
	input := modernBatchDataInput{Version: 1, ParentBatchHeader: buildV1ParentHeader(0, 41), LastBlockNumber: 42}
	commit, err := rollupABI.Pack("commitBatch", input)
	require.NoError(t, err)
	commitStateCalldata, err := rollupABI.Pack("commitState", input)
	require.NoError(t, err)
	input.Version = 2
	recommit, err := rollupABI.Pack("commitBatchWithProof", input, []byte{}, []byte{})
	require.NoError(t, err)

	corpus := loadCalldataFixtureCorpus(t)
	preSubmitterCommit, err := hexutil.Decode(corpus.Fixtures[2].Data)
	require.NoError(t, err)
	preSubmitterCommitWithProof, err := hexutil.Decode(corpus.Fixtures[3].Data)
	require.NoError(t, err)

	verifyModes := []string{VerifyModeLayer1, VerifyModeLocal}
	tests := []struct {
		name        string
		calldata    []byte
		wantAdvance bool
	}{
		{
			name:        "unknown selector is skipped and successful poll advances cursor",
			calldata:    []byte{0xde, 0xad, 0xbe, 0xef},
			wantAdvance: true,
		},
		{
			name:        "short calldata under 4 bytes is skipped and advances cursor",
			calldata:    []byte{0x01, 0x02, 0x03},
			wantAdvance: true,
		},
		{
			name:        "known commitBatch selector with malformed calldata aborts poll without cursor advance",
			calldata:    []byte{0x41, 0xf7, 0x56, 0xda},
			wantAdvance: false,
		},
		{
			name:        "known commitBatchWithProof selector with malformed calldata aborts poll without cursor advance",
			calldata:    []byte{0x15, 0x44, 0xba, 0x3a, 0x00, 0x01},
			wantAdvance: false,
		},
		{
			name:        "pre-submitter commitBatchWithProof selector with malformed calldata aborts poll",
			calldata:    []byte{0x4e, 0x8f, 0x1d, 0x67, 0xff},
			wantAdvance: false,
		},
		{
			name:        "current commitState without blobs advances cursor",
			calldata:    commitStateCalldata,
			wantAdvance: true,
		},
		{
			name:        "pre-upgrade commitState selector without blobs advances cursor",
			calldata:    []byte{0x1e, 0x88, 0x25, 0xbe},
			wantAdvance: true,
		},
		{
			name:        "V1 commitBatch without blobs advances cursor",
			calldata:    commit,
			wantAdvance: true,
		},
		{
			name:        "V2 commitBatchWithProof without blobs advances cursor",
			calldata:    recommit,
			wantAdvance: true,
		},
		{
			name:        "pre-submitter commitBatch without blobs advances cursor",
			calldata:    preSubmitterCommit,
			wantAdvance: true,
		},
		{
			name:        "pre-submitter commitBatchWithProof without blobs advances cursor",
			calldata:    preSubmitterCommitWithProof,
			wantAdvance: true,
		},
	}

	for _, verifyMode := range verifyModes {
		for _, test := range tests {
			t.Run(verifyMode+"/"+test.name, func(t *testing.T) {
				d, db := newSelectorCursorTestDerivation(t, verifyMode, test.calldata)

				d.derivationBlock(context.Background())

				cursor := db.ReadLatestDerivationL1Height()
				if test.wantAdvance {
					require.NotNil(t, cursor)
					require.Equal(t, selectorCursorTestL1Height, *cursor)
					require.Contains(t, db.derivationBlocks, selectorCursorTestL1Height,
						"a successful poll records the scanned L1 block before advancing")
					require.Empty(t, db.ReadDerivationBatches(),
						"skipped blobless commits must not record derived batches")
				} else {
					require.Nil(t, cursor)
					require.Empty(t, db.derivationBlocks,
						"an aborted poll must not record the range it did not commit")
				}
			})
		}
	}
}

func TestDerivationBlockMultiLogBloblessSequence(t *testing.T) {
	rollupABI := newFixtureDerivation(t).rollupABI
	input := modernBatchDataInput{Version: 2, ParentBatchHeader: buildV1ParentHeader(0, 41), LastBlockNumber: 42}
	recommitWithProof, err := rollupABI.Pack("commitBatchWithProof", input, []byte{}, []byte{})
	require.NoError(t, err)
	commitStateCalldata, err := rollupABI.Pack("commitState", input)
	require.NoError(t, err)
	malformedWithProof := []byte{0x15, 0x44, 0xba, 0x3a, 0xde, 0xad}

	for _, verifyMode := range []string{VerifyModeLayer1, VerifyModeLocal} {
		t.Run(verifyMode+"/multiple_blobless_recommits_advance_cursor", func(t *testing.T) {
			d, db := newMultiTxSelectorCursorTestDerivation(t, verifyMode, [][]byte{recommitWithProof, commitStateCalldata})
			d.derivationBlock(context.Background())
			cursor := db.ReadLatestDerivationL1Height()
			require.NotNil(t, cursor)
			require.Equal(t, selectorCursorTestL1Height, *cursor)
			require.Empty(t, db.ReadDerivationBatches())
		})

		t.Run(verifyMode+"/blobless_recommit_followed_by_malformed_tx_aborts_poll", func(t *testing.T) {
			d, db := newMultiTxSelectorCursorTestDerivation(t, verifyMode, [][]byte{recommitWithProof, malformedWithProof})
			d.derivationBlock(context.Background())
			require.Nil(t, db.ReadLatestDerivationL1Height())
			require.Empty(t, db.derivationBlocks)
		})
	}
}

func newSelectorCursorTestDerivation(
	t *testing.T,
	verifyMode string,
	calldata []byte,
) (*Derivation, *selectorCursorTestDB) {
	t.Helper()
	return newMultiTxSelectorCursorTestDerivation(t, verifyMode, [][]byte{calldata})
}

func newMultiTxSelectorCursorTestDerivation(
	t *testing.T,
	verifyMode string,
	calldatas [][]byte,
) (*Derivation, *selectorCursorTestDB) {
	t.Helper()
	d, db, _ := newSelectorCursorTestEnv(t, verifyMode, calldatas)
	return d, db
}

// newSelectorCursorTestEnv also returns the fake L1/L2 RPC backend, so a test
// can adjust what it serves before running a poll.
func newSelectorCursorTestEnv(
	t *testing.T,
	verifyMode string,
	calldatas [][]byte,
) (*Derivation, *selectorCursorTestDB, *selectorCursorEthAPI) {
	t.Helper()

	key, err := crypto.GenerateKey()
	require.NoError(t, err)
	from := crypto.PubkeyToAddress(key.PublicKey)
	rollupAddress := common.HexToAddress("0x1000000000000000000000000000000000000001")
	signer := eth.NewEIP155Signer(big.NewInt(1))
	txs := make([]*eth.Transaction, 0, len(calldatas))
	for idx, calldata := range calldatas {
		unsigned := eth.NewTransaction(
			uint64(idx),
			rollupAddress,
			big.NewInt(0),
			100_000,
			big.NewInt(1),
			calldata,
		)
		tx, err := eth.SignTx(unsigned, signer, key)
		require.NoError(t, err)
		txs = append(txs, tx)
	}

	header := &eth.Header{
		Number:     new(big.Int).SetUint64(selectorCursorTestL1Height),
		Difficulty: big.NewInt(0),
		GasLimit:   30_000_000,
		Time:       1,
		Extra:      []byte{},
	}
	api := &selectorCursorEthAPI{
		txs:           txs,
		from:          from,
		rollupAddress: rollupAddress,
		header:        header,
	}
	server := rpc.NewServer()
	require.NoError(t, server.RegisterName("eth", api))
	rpcClient := rpc.DialInProc(server)
	t.Cleanup(rpcClient.Close)
	t.Cleanup(server.Stop)
	l1Client := ethclient.NewClient(rpcClient)

	rollup, err := bindings.NewRollup(rollupAddress, l1Client)
	require.NoError(t, err)
	db := newSelectorCursorTestDB()
	logger := tmlog.NewNopLogger()
	d := newFixtureDerivation(t)
	d.ctx = context.Background()
	d.db = db
	d.l1Client = l1Client
	d.RollupContractAddress = rollupAddress
	d.confirmations = rpc.LatestBlockNumber
	d.l2Client = nodetypes.NewRetryableClient(nil, l1Client, logger)
	d.logger = logger
	d.rollup = rollup
	d.metrics = newDiscardMetrics()
	d.startHeight = selectorCursorTestL1Height
	d.fetchBlockRange = 100
	d.verifyMode = verifyMode
	d.reorgCheckDepth = 10

	return d, db, api
}
