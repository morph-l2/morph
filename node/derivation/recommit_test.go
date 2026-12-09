package derivation

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"math/big"
	"sync"
	"testing"

	"github.com/morph-l2/go-ethereum/accounts/abi"
	"github.com/morph-l2/go-ethereum/common"
	"github.com/morph-l2/go-ethereum/common/hexutil"
	eth "github.com/morph-l2/go-ethereum/core/types"
	"github.com/morph-l2/go-ethereum/crypto"
	"github.com/morph-l2/go-ethereum/ethclient"
	"github.com/morph-l2/go-ethereum/rpc"
	"github.com/stretchr/testify/require"
	tmlog "github.com/tendermint/tendermint/libs/log"

	"morph-l2/bindings/bindings"
	"morph-l2/bindings/predeploys"
	commonbatch "morph-l2/common/batch"
	nodetypes "morph-l2/node/types"
)

const (
	recommitTestBatchIndex = uint64(7)
	recommitTestLastBlock  = uint64(42)
	recommitTestStart      = uint64(10)
	recommitTestRange      = uint64(20)
	recommitTestHeldBlock  = uint64(12)
)

var (
	recommitTestLocalRoot       = common.HexToHash("0xaa01")
	recommitTestLocalWithdrawal = common.HexToHash("0xbb02")
	recommitTestWrongRoot       = common.HexToHash("0xdead")
)

// recommitTestEthAPI is one JSON-RPC endpoint that plays both L1 (logs,
// transactions, Rollup calls) and L2 (header at the batch tip, withdrawal
// root) for the recommit tests.
type recommitTestEthAPI struct {
	mu sync.Mutex

	rollupAddress    common.Address
	committedSel     []byte
	lastFinalizedSel []byte
	lastCommittedSel []byte
	batchDataSel     []byte
	from             common.Address

	l1Head          uint64
	committed       map[uint64]common.Hash
	committedAt     map[uint64]uint64 // batch index -> L1 block of its valid commit
	lastCommitted   uint64
	lastFinalized   uint64
	withdrawalFails bool
	logs            []eth.Log
	txs             map[common.Hash]*eth.Transaction
}

// recommitTestHeader is the header the fake serves for a block number, on
// both L1 and L2. L1 block n has timestamp n*12; every L2 block carries the
// local state root.
func recommitTestHeader(number uint64) *eth.Header {
	return &eth.Header{
		Number:     new(big.Int).SetUint64(number),
		Root:       recommitTestLocalRoot,
		Difficulty: big.NewInt(0),
		GasLimit:   30_000_000,
		Time:       number * 12,
		Extra:      []byte{},
	}
}

func (api *recommitTestEthAPI) BlockNumber(context.Context) (hexutil.Uint64, error) {
	api.mu.Lock()
	defer api.mu.Unlock()
	return hexutil.Uint64(api.l1Head), nil
}

func (api *recommitTestEthAPI) GetLogs(_ context.Context, query map[string]interface{}) ([]eth.Log, error) {
	api.mu.Lock()
	defer api.mu.Unlock()

	from := hexutil.MustDecodeUint64(query["fromBlock"].(string))
	to := hexutil.MustDecodeUint64(query["toBlock"].(string))
	out := make([]eth.Log, 0)
	for _, lg := range api.logs {
		if lg.BlockNumber < from || lg.BlockNumber > to {
			continue
		}
		out = append(out, lg)
	}
	return out, nil
}

func (api *recommitTestEthAPI) Call(_ context.Context, args map[string]interface{}, _ string) (hexutil.Bytes, error) {
	api.mu.Lock()
	defer api.mu.Unlock()

	to := common.HexToAddress(args["to"].(string))
	if to == predeploys.L2ToL1MessagePasserAddr {
		if api.withdrawalFails {
			return nil, errors.New("withdrawal root unavailable")
		}
		return recommitTestLocalWithdrawal.Bytes(), nil
	}
	input, _ := args["input"].(string)
	if input == "" {
		input, _ = args["data"].(string)
	}
	data := common.FromHex(input)
	switch {
	case len(data) >= 36 && bytes.Equal(data[:4], api.committedSel):
		index := new(big.Int).SetBytes(data[4:36]).Uint64()
		return api.committed[index].Bytes(), nil
	case len(data) >= 4 && bytes.Equal(data[:4], api.lastFinalizedSel):
		return common.BigToHash(new(big.Int).SetUint64(api.lastFinalized)).Bytes(), nil
	case len(data) >= 36 && bytes.Equal(data[:4], api.batchDataSel):
		// batchDataStore(index): (originTimestamp, finalizeTimestamp, blockNumber, submitter).
		index := new(big.Int).SetBytes(data[4:36]).Uint64()
		out := make([]byte, 0, 128)
		out = append(out, common.BigToHash(new(big.Int).SetUint64(api.committedAt[index]*12)).Bytes()...)
		out = append(out, make([]byte, 96)...)
		return out, nil
	case len(data) >= 4 && bytes.Equal(data[:4], api.lastCommittedSel):
		return common.BigToHash(new(big.Int).SetUint64(api.lastCommitted)).Bytes(), nil
	}
	return nil, errors.New("unexpected eth_call")
}

func (api *recommitTestEthAPI) GetTransactionByHash(_ context.Context, hash common.Hash) (json.RawMessage, error) {
	api.mu.Lock()
	defer api.mu.Unlock()

	tx, ok := api.txs[hash]
	if !ok {
		return json.RawMessage("null"), nil
	}
	raw, err := tx.MarshalJSON()
	if err != nil {
		return nil, err
	}
	var fields map[string]interface{}
	if err := json.Unmarshal(raw, &fields); err != nil {
		return nil, err
	}
	fields["blockNumber"] = hexutil.EncodeUint64(1)
	fields["blockHash"] = recommitTestHeader(1).Hash()
	fields["from"] = api.from
	return json.Marshal(fields)
}

func (api *recommitTestEthAPI) GetBlockByNumber(_ context.Context, number string, _ bool) (*eth.Header, error) {
	api.mu.Lock()
	defer api.mu.Unlock()
	if number == "latest" {
		return recommitTestHeader(api.l1Head), nil
	}
	return recommitTestHeader(hexutil.MustDecodeUint64(number)), nil
}

// addCommit registers a commit transaction and its CommitBatch log, and makes
// batchHash the committed batch of batchIndex, as Rollup does on a commit.
func (api *recommitTestEthAPI) addCommit(t *testing.T, tx *eth.Transaction, l1Block, batchIndex uint64, batchHash common.Hash) eth.Log {
	t.Helper()
	api.mu.Lock()
	defer api.mu.Unlock()

	api.committed[batchIndex] = batchHash
	api.committedAt[batchIndex] = l1Block
	if batchIndex > api.lastCommitted {
		api.lastCommitted = batchIndex
	}
	lg := eth.Log{
		Address: api.rollupAddress,
		Topics: []common.Hash{
			RollupEventTopicHash,
			common.BigToHash(new(big.Int).SetUint64(batchIndex)),
			batchHash,
		},
		TxHash:      tx.Hash(),
		BlockHash:   recommitTestHeader(l1Block).Hash(),
		BlockNumber: l1Block,
		Index:       uint(len(api.logs)),
	}
	api.txs[tx.Hash()] = tx
	api.logs = append(api.logs, lg)
	return lg
}

// revertFrom mimics Rollup.revertBatch: batchIndex and every later batch are
// no longer committed.
func (api *recommitTestEthAPI) revertFrom(batchIndex uint64) {
	api.mu.Lock()
	defer api.mu.Unlock()
	for index := range api.committed {
		if index >= batchIndex {
			api.committed[index] = common.Hash{}
		}
	}
	api.lastCommitted = batchIndex - 1
}

func (api *recommitTestEthAPI) setL1Head(head uint64) {
	api.mu.Lock()
	defer api.mu.Unlock()
	api.l1Head = head
}

func (api *recommitTestEthAPI) setLastFinalized(batchIndex uint64) {
	api.mu.Lock()
	defer api.mu.Unlock()
	api.lastFinalized = batchIndex
}

func (api *recommitTestEthAPI) setWithdrawalFails(fails bool) {
	api.mu.Lock()
	defer api.mu.Unlock()
	api.withdrawalFails = fails
}

type recommitTestEnv struct {
	d      *Derivation
	db     *selectorCursorTestDB
	api    *recommitTestEthAPI
	tags   *fakeTagL2Client
	abi    *abi.ABI
	nonce  uint64
	signer func(nonce uint64, calldata []byte) *eth.Transaction
}

func newRecommitTestEnv(t *testing.T, verifyMode string) *recommitTestEnv {
	t.Helper()

	key, err := crypto.GenerateKey()
	require.NoError(t, err)
	rollupAddress := common.HexToAddress("0x1000000000000000000000000000000000000001")
	rollupABI, err := bindings.RollupMetaData.GetAbi()
	require.NoError(t, err)

	api := &recommitTestEthAPI{
		rollupAddress:    rollupAddress,
		committedSel:     rollupABI.Methods["committedBatches"].ID,
		lastFinalizedSel: rollupABI.Methods["lastFinalizedBatchIndex"].ID,
		lastCommittedSel: rollupABI.Methods["lastCommittedBatchIndex"].ID,
		batchDataSel:     rollupABI.Methods["batchDataStore"].ID,
		from:             crypto.PubkeyToAddress(key.PublicKey),
		l1Head:           100,
		lastFinalized:    recommitTestBatchIndex - 1,
		committed:        make(map[uint64]common.Hash),
		committedAt:      make(map[uint64]uint64),
		txs:              make(map[common.Hash]*eth.Transaction),
	}
	server := rpc.NewServer()
	require.NoError(t, server.RegisterName("eth", api))
	rpcClient := rpc.DialInProc(server)
	t.Cleanup(rpcClient.Close)
	t.Cleanup(server.Stop)
	client := ethclient.NewClient(rpcClient)

	rollup, err := bindings.NewRollup(rollupAddress, client)
	require.NoError(t, err)
	msgPasser, err := bindings.NewL2ToL1MessagePasser(predeploys.L2ToL1MessagePasserAddr, client)
	require.NoError(t, err)

	db := newSelectorCursorTestDB()
	logger := tmlog.NewNopLogger()
	metrics := newDiscardMetrics()
	tags := &fakeTagL2Client{unsafe: 1_000}

	d := newFixtureDerivation(t)
	d.ctx = context.Background()
	d.db = db
	d.l1Client = client
	d.RollupContractAddress = rollupAddress
	d.confirmations = rpc.LatestBlockNumber
	d.l2Client = nodetypes.NewRetryableClient(nil, client, logger)
	d.L2ToL1MessagePasser = msgPasser
	d.logger = logger
	d.rollup = rollup
	d.metrics = metrics
	d.tagAdvancer = newTagAdvancer(tags, metrics, logger)
	d.startHeight = recommitTestStart
	d.fetchBlockRange = recommitTestRange
	d.verifyMode = verifyMode
	d.reorgCheckDepth = 10

	return &recommitTestEnv{
		d:    d,
		db:   db,
		api:  api,
		tags: tags,
		abi:  rollupABI,
		signer: func(nonce uint64, calldata []byte) *eth.Transaction {
			unsigned := eth.NewTransaction(nonce, rollupAddress, big.NewInt(0), 100_000, big.NewInt(1), calldata)
			tx, err := eth.SignTx(unsigned, eth.NewEIP155Signer(big.NewInt(1)), key)
			require.NoError(t, err)
			return tx
		},
	}
}

func recommitTestInput(lastBlock uint64, postStateRoot, withdrawalRoot common.Hash) bindings.IRollupBatchDataInput {
	return recommitTestInputAt(recommitTestBatchIndex, lastBlock, postStateRoot, withdrawalRoot)
}

func recommitTestInputAt(batchIndex, lastBlock uint64, postStateRoot, withdrawalRoot common.Hash) bindings.IRollupBatchDataInput {
	parent := commonbatch.BatchHeaderV1{
		BatchHeaderV0: commonbatch.BatchHeaderV0{
			BatchIndex:           batchIndex - 1,
			TotalL1MessagePopped: 3,
		},
		LastBlockNumber: 30,
	}
	return bindings.IRollupBatchDataInput{
		Version:           1,
		ParentBatchHeader: parent.Bytes(),
		LastBlockNumber:   lastBlock,
		PrevStateRoot:     common.HexToHash("0x01"),
		PostStateRoot:     postStateRoot,
		WithdrawalRoot:    withdrawalRoot,
	}
}

// commit adds a commitState transaction for batchIndex in L1 block l1Block.
func (env *recommitTestEnv) commit(t *testing.T, l1Block, batchIndex uint64, batchHash, postStateRoot, withdrawalRoot common.Hash) *eth.Transaction {
	t.Helper()
	calldata, err := env.abi.Pack("commitState",
		recommitTestInputAt(batchIndex, recommitTestLastBlock, postStateRoot, withdrawalRoot))
	require.NoError(t, err)
	tx := env.signer(env.nonce, calldata)
	env.nonce++
	env.api.addCommit(t, tx, l1Block, batchIndex, batchHash)
	return tx
}

// poll runs one iteration of the derivation loop body.
func (env *recommitTestEnv) poll() {
	env.d.derivationBlock(context.Background())
	env.d.watchDivergentBatch(context.Background())
}

// held is the batch the divergent batch watch currently reports.
func (env *recommitTestEnv) held() *DivergentBatch {
	return env.d.divergence.held
}

func (env *recommitTestEnv) requireHeldBatch(t *testing.T, batchIndex uint64) {
	t.Helper()
	require.NotNil(t, env.held())
	require.Equal(t, batchIndex, env.held().BatchIndex)
}

func (env *recommitTestEnv) cursor() *uint64 {
	return env.db.ReadLatestDerivationL1Height()
}

func (env *recommitTestEnv) requirePassed(t *testing.T) {
	t.Helper()
	cursor := env.cursor()
	require.NotNil(t, cursor)
	require.Equal(t, recommitTestStart+recommitTestRange, *cursor)
}

func TestUnpackCommitState(t *testing.T) {
	env := newRecommitTestEnv(t, VerifyModeLayer1)
	tx := env.commit(t, recommitTestHeldBlock, recommitTestBatchIndex, common.HexToHash("0x1111"),
		recommitTestLocalRoot, recommitTestLocalWithdrawal)

	batch, matched, err := env.d.unpackCommitState(tx.Data())
	require.NoError(t, err)
	require.True(t, matched)
	require.Equal(t, recommitTestLastBlock, batch.LastBlockNumber)
	require.Equal(t, recommitTestLocalRoot, batch.PostStateRoot)
	require.Equal(t, recommitTestLocalWithdrawal, batch.WithdrawRoot)

	// UnPackData keeps its contract: commitState carries no batch data.
	_, err = env.d.UnPackData(tx.Data())
	require.ErrorIs(t, err, nodetypes.ErrNotCommitBatchTx)

	// The pre-upgrade commitState selector is recognized as well; with no
	// arguments it is a known method with malformed calldata.
	_, matched, err = env.d.unpackCommitState([]byte{0x1e, 0x88, 0x25, 0xbe})
	require.True(t, matched)
	require.Error(t, err)

	_, matched, err = env.d.unpackCommitState([]byte{0xde, 0xad, 0xbe, 0xef})
	require.False(t, matched)
	require.NoError(t, err)
}

func TestRootOnlyRecommitOutline(t *testing.T) {
	env := newRecommitTestEnv(t, VerifyModeLayer1)
	input := recommitTestInput(recommitTestLastBlock, recommitTestLocalRoot, recommitTestLocalWithdrawal)

	commitState, err := env.abi.Pack("commitState", input)
	require.NoError(t, err)
	withProof, err := env.abi.Pack("commitBatchWithProof", input, []byte{0x01}, []byte{0x02})
	require.NoError(t, err)
	commitBatch, err := env.abi.Pack("commitBatch", input)
	require.NoError(t, err)

	for name, calldata := range map[string][]byte{
		"commitState":                       commitState,
		"commitBatchWithProof without blob": withProof,
	} {
		t.Run(name, func(t *testing.T) {
			outline, isRecommit, err := env.d.rootOnlyRecommitOutline(env.signer(0, calldata), 55)
			require.NoError(t, err)
			require.True(t, isRecommit)
			require.Equal(t, recommitTestBatchIndex, outline.batchIndex)
			require.Equal(t, uint64(31), outline.firstBlockNumber)
			require.Equal(t, recommitTestLastBlock, outline.lastBlockNumber)
			require.Equal(t, recommitTestLocalRoot, outline.root)
			require.Equal(t, recommitTestLocalWithdrawal, outline.withdrawalRoot)
			require.Equal(t, uint64(55), outline.l1BlockNumber)
			require.Empty(t, outline.blobHashes)
		})
	}

	for name, calldata := range map[string][]byte{
		"commitBatch":      commitBatch,
		"unknown selector": {0xde, 0xad, 0xbe, 0xef},
	} {
		t.Run(name, func(t *testing.T) {
			outline, isRecommit, err := env.d.rootOnlyRecommitOutline(env.signer(0, calldata), 55)
			require.NoError(t, err)
			require.False(t, isRecommit)
			require.Nil(t, outline)
		})
	}
}

// A recommit whose roots match the local chain is verified from calldata
// alone, in both modes: there is no blob to fetch or rebuild.
func TestDerivationBlockRootOnlyRecommitMatchingRoots(t *testing.T) {
	for _, verifyMode := range []string{VerifyModeLayer1, VerifyModeLocal} {
		t.Run(verifyMode, func(t *testing.T) {
			env := newRecommitTestEnv(t, verifyMode)
			env.commit(t, recommitTestHeldBlock, recommitTestBatchIndex, common.HexToHash("0x1111"),
				recommitTestLocalRoot, recommitTestLocalWithdrawal)

			env.poll()

			env.requirePassed(t)
			require.Len(t, env.tags.calls, 1)
			require.Equal(t, recommitTestHeader(recommitTestLastBlock).Hash(), env.tags.calls[0].safe)
			require.Nil(t, env.held())
		})
	}
}

// Before this change a blob-less commitBatchWithProof was treated as a batch
// to derive and failed on the missing blob on every poll.
func TestDerivationBlockBloblessCommitBatchWithProof(t *testing.T) {
	for _, verifyMode := range []string{VerifyModeLayer1, VerifyModeLocal} {
		t.Run(verifyMode, func(t *testing.T) {
			env := newRecommitTestEnv(t, verifyMode)
			calldata, err := env.abi.Pack("commitBatchWithProof",
				recommitTestInput(recommitTestLastBlock, recommitTestLocalRoot, recommitTestLocalWithdrawal),
				[]byte{0x01}, []byte{0x02})
			require.NoError(t, err)
			env.api.addCommit(t, env.signer(0, calldata), recommitTestHeldBlock, recommitTestBatchIndex, common.HexToHash("0x1111"))

			env.poll()

			env.requirePassed(t)
		})
	}
}

// A commit whose roots diverge does not stop derivation in either mode: the
// blocks are fixed by the blob. The watch reports it with everything a
// challenger needs.
func TestDivergentCommitDoesNotStopDerivationAndIsReported(t *testing.T) {
	for _, verifyMode := range []string{VerifyModeLayer1, VerifyModeLocal} {
		t.Run(verifyMode, func(t *testing.T) {
			env := newRecommitTestEnv(t, verifyMode)
			batchHash := common.HexToHash("0x1111")
			tx := env.commit(t, recommitTestHeldBlock, recommitTestBatchIndex, batchHash,
				recommitTestWrongRoot, recommitTestLocalWithdrawal)

			env.poll()

			env.requirePassed(t)
			require.Len(t, env.tags.calls, 1, "safe advances: the blocks are not in question")

			held := env.held()
			require.NotNil(t, held)
			require.Equal(t, DivergentBatch{
				BatchIndex:          recommitTestBatchIndex,
				BatchHash:           batchHash,
				TxHash:              tx.Hash(),
				L1BlockNumber:       recommitTestHeldBlock,
				LastL2BlockNumber:   recommitTestLastBlock,
				L1StateRoot:         recommitTestWrongRoot,
				LocalStateRoot:      recommitTestLocalRoot,
				L1WithdrawalRoot:    recommitTestLocalWithdrawal,
				LocalWithdrawalRoot: recommitTestLocalWithdrawal,
			}, *held)
		})
	}
}

// Either root being wrong is reported.
func TestDivergentWatchReportsWrongWithdrawalRootAlone(t *testing.T) {
	env := newRecommitTestEnv(t, VerifyModeLayer1)
	env.commit(t, recommitTestHeldBlock, recommitTestBatchIndex, common.HexToHash("0x1111"),
		recommitTestLocalRoot, recommitTestWrongRoot)

	env.poll()

	env.requireHeldBatch(t, recommitTestBatchIndex)
	require.Equal(t, recommitTestWrongRoot, env.held().L1WithdrawalRoot)
	require.Equal(t, recommitTestLocalWithdrawal, env.held().LocalWithdrawalRoot)
}

// When the verifier cannot reach a verdict nothing is reported, and the
// watch does not walk past the commit: it is judged on a later round.
func TestNoVerdictIsNotDivergence(t *testing.T) {
	t.Run(VerifyModeLayer1, func(t *testing.T) {
		env := newRecommitTestEnv(t, VerifyModeLayer1)
		env.commit(t, recommitTestHeldBlock, recommitTestBatchIndex, common.HexToHash("0x1111"),
			recommitTestWrongRoot, recommitTestLocalWithdrawal)
		env.api.setWithdrawalFails(true)

		env.poll()

		require.Nil(t, env.cursor(), "layer1 retries the poll until the verifier can run")
		require.Nil(t, env.held())
		require.Equal(t, recommitTestHeldBlock, env.d.divergence.nextL1Block)

		env.api.setWithdrawalFails(false)
		env.poll()
		env.requirePassed(t)
		env.requireHeldBatch(t, recommitTestBatchIndex)
	})

	t.Run(VerifyModeLocal, func(t *testing.T) {
		env := newRecommitTestEnv(t, VerifyModeLocal)
		env.commit(t, recommitTestHeldBlock, recommitTestBatchIndex, common.HexToHash("0x1111"),
			recommitTestWrongRoot, recommitTestLocalWithdrawal)
		env.api.setWithdrawalFails(true)

		env.poll()

		env.requirePassed(t)
		require.Nil(t, env.held())
		require.Equal(t, recommitTestHeldBlock, env.d.divergence.nextL1Block)
	})
}

// The watch stops on the first divergent batch and does not look at the ones
// after it.
func TestDivergentWatchStopsOnFirstDivergentBatch(t *testing.T) {
	env := newRecommitTestEnv(t, VerifyModeLayer1)
	env.commit(t, 12, 7, common.HexToHash("0x1111"), recommitTestLocalRoot, recommitTestLocalWithdrawal)
	env.commit(t, 14, 8, common.HexToHash("0x2222"), recommitTestWrongRoot, recommitTestLocalWithdrawal)
	env.commit(t, 16, 9, common.HexToHash("0x3333"), recommitTestWrongRoot, recommitTestLocalWithdrawal)

	env.poll()

	env.requireHeldBatch(t, 8)
	require.Equal(t, uint64(14), env.d.divergence.nextL1Block, "the walk waits on the held commit")
	require.Equal(t, uint64(8), env.d.divergence.nextBatchIndex)
}

// Once the held batch is reverted the watch moves on. The recommits further
// ahead are judged in turn.
func TestDivergentWatchMovesOnAfterRevert(t *testing.T) {
	t.Run("reverted and not committed again", func(t *testing.T) {
		env := newRecommitTestEnv(t, VerifyModeLayer1)
		env.commit(t, 12, 7, common.HexToHash("0x1111"), recommitTestWrongRoot, recommitTestLocalWithdrawal)
		env.commit(t, 14, 8, common.HexToHash("0x2222"), recommitTestWrongRoot, recommitTestLocalWithdrawal)
		env.poll()
		env.requireHeldBatch(t, 7)

		env.api.revertFrom(7)
		env.poll()

		require.Nil(t, env.held(), "the reverted commits are not open to a challenge")
	})

	t.Run("committed again with matching roots", func(t *testing.T) {
		env := newRecommitTestEnv(t, VerifyModeLayer1)
		env.commit(t, 12, 7, common.HexToHash("0x1111"), recommitTestWrongRoot, recommitTestLocalWithdrawal)
		env.commit(t, 14, 8, common.HexToHash("0x2222"), recommitTestWrongRoot, recommitTestLocalWithdrawal)
		env.poll()
		env.requireHeldBatch(t, 7)

		env.api.revertFrom(7)
		env.commit(t, 35, 7, common.HexToHash("0x7777"), recommitTestLocalRoot, recommitTestLocalWithdrawal)
		env.commit(t, 37, 8, common.HexToHash("0x8888"), recommitTestLocalRoot, recommitTestLocalWithdrawal)
		env.poll()

		require.Nil(t, env.held())
		require.Equal(t, uint64(101), env.d.divergence.nextL1Block, "the walk reached the confirmed L1 height")
	})

	t.Run("committed again with roots that still diverge", func(t *testing.T) {
		env := newRecommitTestEnv(t, VerifyModeLayer1)
		env.commit(t, 12, 7, common.HexToHash("0x1111"), recommitTestWrongRoot, recommitTestLocalWithdrawal)
		env.poll()

		env.api.revertFrom(7)
		recommitHash := common.HexToHash("0x7777")
		recommit := env.commit(t, 35, 7, recommitHash, recommitTestLocalRoot, recommitTestWrongRoot)
		env.poll()

		env.requireHeldBatch(t, 7)
		require.Equal(t, recommitHash, env.held().BatchHash, "the report points at the commit that is valid on L1")
		require.Equal(t, recommit.Hash(), env.held().TxHash)
		require.Equal(t, uint64(35), env.held().L1BlockNumber)
	})
}

// A finalized batch is past its challenge window. The watch moves on to the
// next divergent batch that is still open.
func TestDivergentWatchMovesOnAfterFinalization(t *testing.T) {
	env := newRecommitTestEnv(t, VerifyModeLayer1)
	env.commit(t, 12, 7, common.HexToHash("0x1111"), recommitTestWrongRoot, recommitTestLocalWithdrawal)
	env.commit(t, 14, 8, common.HexToHash("0x2222"), recommitTestWrongRoot, recommitTestLocalWithdrawal)
	env.poll()
	env.requireHeldBatch(t, 7)

	env.api.setLastFinalized(7)
	env.poll()

	env.requireHeldBatch(t, 8)
}

// The report does not depend on the main cursor: a node whose derivation
// starts after the wrong commit still names it.
func TestDivergentWatchIsIndependentOfMainCursor(t *testing.T) {
	env := newRecommitTestEnv(t, VerifyModeLayer1)
	env.d.startHeight = 60
	env.commit(t, 12, 7, common.HexToHash("0x1111"), recommitTestWrongRoot, recommitTestLocalWithdrawal)
	env.commit(t, 14, 8, common.HexToHash("0x2222"), recommitTestWrongRoot, recommitTestLocalWithdrawal)

	env.poll()

	require.Equal(t, uint64(80), *env.cursor(), "the main cursor never saw the commits at L1 blocks 12 and 14")
	env.requireHeldBatch(t, 7)
}

// The walk starts at the commit of the first unfinalized batch, located from
// the commit timestamp Rollup records.
func TestDivergentWatchStartsAtFirstUnfinalizedCommit(t *testing.T) {
	env := newRecommitTestEnv(t, VerifyModeLayer1)
	env.commit(t, 12, 6, common.HexToHash("0x0606"), recommitTestWrongRoot, recommitTestLocalWithdrawal)
	env.commit(t, 33, 7, common.HexToHash("0x1111"), recommitTestLocalRoot, recommitTestLocalWithdrawal)

	start, err := env.d.divergenceWatchStart(context.Background(), nil, 6, 100)
	require.NoError(t, err)
	require.Equal(t, uint64(33), start)

	// Nothing open: the walk starts above the confirmed height.
	start, err = env.d.divergenceWatchStart(context.Background(), nil, 7, 100)
	require.NoError(t, err)
	require.Equal(t, uint64(101), start)

	env.poll()
	require.Nil(t, env.held(), "batch 6 is finalized and is not reported")
}

// Blocks at or below baseHeight are not verified anywhere in derivation.
func TestDivergentWatchSkipsBatchesBelowBaseHeight(t *testing.T) {
	env := newRecommitTestEnv(t, VerifyModeLayer1)
	env.d.baseHeight = recommitTestLastBlock
	env.commit(t, 12, 7, common.HexToHash("0x1111"), recommitTestWrongRoot, recommitTestLocalWithdrawal)

	env.poll()

	require.Nil(t, env.held())
}

func TestRewindAndResetRestartsDivergentWatch(t *testing.T) {
	env := newRecommitTestEnv(t, VerifyModeLayer1)
	env.commit(t, 12, 7, common.HexToHash("0x1111"), recommitTestWrongRoot, recommitTestLocalWithdrawal)
	env.poll()
	env.requireHeldBatch(t, 7)

	env.d.rewindAndReset(20)
	require.Equal(t, divergenceWatch{}, env.d.divergence)

	env.poll()
	env.requireHeldBatch(t, 7)
}

// A recommit is processed after batches committed later may already have
// moved safe past it. It must not pull safe back.
func TestDerivationBlockRecommitDoesNotMoveSafeBackwards(t *testing.T) {
	env := newRecommitTestEnv(t, VerifyModeLocal)
	ahead := headerAt(recommitTestLastBlock+8, 0x01)
	env.d.tagAdvancer.advanceSafe(context.Background(), recommitTestBatchIndex+1, ahead)
	require.Len(t, env.tags.calls, 1)

	env.commit(t, recommitTestHeldBlock, recommitTestBatchIndex, common.HexToHash("0x1111"),
		recommitTestLocalRoot, recommitTestLocalWithdrawal)

	env.poll()

	env.requirePassed(t)
	require.Len(t, env.tags.calls, 1, "safe stays where the later batch put it")
	safeHash, safeNum := env.d.tagAdvancer.Safe()
	require.Equal(t, ahead.Hash(), safeHash)
	require.Equal(t, recommitTestLastBlock+8, safeNum)
}

// nextBatchIndex is where the watch stands, in batch indexes. It is the batch
// reported while one is held, and it tells the other states apart: moving,
// waiting for a recommit, and unable to judge the next commit.
func TestDivergentWatchPosition(t *testing.T) {
	t.Run("moves past commits that match", func(t *testing.T) {
		env := newRecommitTestEnv(t, VerifyModeLayer1)
		env.commit(t, 12, 7, common.HexToHash("0x1111"), recommitTestLocalRoot, recommitTestLocalWithdrawal)
		env.commit(t, 14, 8, common.HexToHash("0x2222"), recommitTestLocalRoot, recommitTestLocalWithdrawal)

		env.poll()

		require.Nil(t, env.held())
		require.Equal(t, uint64(9), env.d.divergence.nextBatchIndex)
	})

	t.Run("stands on the divergent batch and equals the reported one", func(t *testing.T) {
		env := newRecommitTestEnv(t, VerifyModeLayer1)
		env.commit(t, 12, 7, common.HexToHash("0x1111"), recommitTestLocalRoot, recommitTestLocalWithdrawal)
		env.commit(t, 14, 8, common.HexToHash("0x2222"), recommitTestWrongRoot, recommitTestLocalWithdrawal)
		env.commit(t, 16, 9, common.HexToHash("0x3333"), recommitTestLocalRoot, recommitTestLocalWithdrawal)

		env.poll()

		env.requireHeldBatch(t, 8)
		require.Equal(t, env.held().BatchIndex, env.d.divergence.nextBatchIndex)
	})

	t.Run("stays while the reverted batch is not committed again, then moves on", func(t *testing.T) {
		env := newRecommitTestEnv(t, VerifyModeLayer1)
		env.commit(t, 12, 7, common.HexToHash("0x1111"), recommitTestWrongRoot, recommitTestLocalWithdrawal)
		env.poll()

		env.api.revertFrom(7)
		env.poll()
		require.Nil(t, env.held(), "nothing to challenge")
		require.Equal(t, uint64(7), env.d.divergence.nextBatchIndex, "batch 7 is still to be verified")

		// The recommit lands in a new L1 block, above what the walk has seen.
		env.api.setL1Head(120)
		env.commit(t, 105, 7, common.HexToHash("0x7777"), recommitTestLocalRoot, recommitTestLocalWithdrawal)
		env.poll()
		require.Nil(t, env.held())
		require.Equal(t, uint64(8), env.d.divergence.nextBatchIndex)
	})

	t.Run("stays on a commit it cannot judge, without reporting it", func(t *testing.T) {
		env := newRecommitTestEnv(t, VerifyModeLocal)
		env.commit(t, 12, 7, common.HexToHash("0x1111"), recommitTestLocalRoot, recommitTestLocalWithdrawal)
		env.commit(t, 14, 8, common.HexToHash("0x2222"), recommitTestWrongRoot, recommitTestLocalWithdrawal)
		env.api.setWithdrawalFails(true)

		env.poll()

		require.Nil(t, env.held())
		require.Equal(t, uint64(7), env.d.divergence.nextBatchIndex)
	})

	t.Run("steps over a batch that was finalized without a challenge", func(t *testing.T) {
		env := newRecommitTestEnv(t, VerifyModeLayer1)
		env.commit(t, 12, 7, common.HexToHash("0x1111"), recommitTestWrongRoot, recommitTestLocalWithdrawal)
		env.poll()
		require.Equal(t, uint64(7), env.d.divergence.nextBatchIndex)

		env.api.setLastFinalized(7)
		env.poll()

		require.Nil(t, env.held())
		require.Equal(t, uint64(8), env.d.divergence.nextBatchIndex)
	})
}
