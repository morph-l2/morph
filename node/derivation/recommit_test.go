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
	from             common.Address
	header           *eth.Header

	l1Head          uint64
	committed       map[uint64]common.Hash
	lastFinalized   uint64
	withdrawalFails bool
	logs            []eth.Log
	txs             map[common.Hash]*eth.Transaction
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
	}
	// Rollup.lastCommittedBatchIndex().
	return common.LeftPadBytes([]byte{byte(recommitTestBatchIndex)}, 32), nil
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
	fields["blockHash"] = api.header.Hash()
	fields["from"] = api.from
	return json.Marshal(fields)
}

func (api *recommitTestEthAPI) GetBlockByNumber(context.Context, string, bool) (*eth.Header, error) {
	return api.header, nil
}

// addCommit registers a commit transaction and its CommitBatch log, and makes
// batchHash the committed batch of batchIndex, as Rollup does on a commit.
func (api *recommitTestEthAPI) addCommit(t *testing.T, tx *eth.Transaction, l1Block, batchIndex uint64, batchHash common.Hash) eth.Log {
	t.Helper()
	api.mu.Lock()
	defer api.mu.Unlock()

	api.committed[batchIndex] = batchHash
	lg := eth.Log{
		Address: api.rollupAddress,
		Topics: []common.Hash{
			RollupEventTopicHash,
			common.BigToHash(new(big.Int).SetUint64(batchIndex)),
			batchHash,
		},
		TxHash:      tx.Hash(),
		BlockHash:   api.header.Hash(),
		BlockNumber: l1Block,
		Index:       uint(len(api.logs)),
	}
	api.txs[tx.Hash()] = tx
	api.logs = append(api.logs, lg)
	return lg
}

func (api *recommitTestEthAPI) setCommitted(batchIndex uint64, hash common.Hash) {
	api.mu.Lock()
	defer api.mu.Unlock()
	api.committed[batchIndex] = hash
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
		from:             crypto.PubkeyToAddress(key.PublicKey),
		header: &eth.Header{
			Number:     new(big.Int).SetUint64(recommitTestLastBlock),
			Root:       recommitTestLocalRoot,
			Difficulty: big.NewInt(0),
			GasLimit:   30_000_000,
			Time:       1,
			Extra:      []byte{},
		},
		l1Head:    100,
		committed: make(map[uint64]common.Hash),
		txs:       make(map[common.Hash]*eth.Transaction),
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
	env.d.refreshDivergentBatches(context.Background())
}

func (env *recommitTestEnv) divergentIndexes() []uint64 {
	var out []uint64
	for _, b := range env.db.ReadDerivationDivergentBatches() {
		out = append(out, b.BatchIndex)
	}
	return out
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
			require.Equal(t, env.api.header.Hash(), env.tags.calls[0].safe)
			require.Nil(t, env.d.FirstDivergentBatch())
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
// blocks are fixed by the blob. The batch is recorded with everything a
// challenger needs.
func TestDerivationBlockDivergentCommitIsRecordedAndDoesNotStop(t *testing.T) {
	for _, verifyMode := range []string{VerifyModeLayer1, VerifyModeLocal} {
		t.Run(verifyMode, func(t *testing.T) {
			env := newRecommitTestEnv(t, verifyMode)
			batchHash := common.HexToHash("0x1111")
			tx := env.commit(t, recommitTestHeldBlock, recommitTestBatchIndex, batchHash,
				recommitTestWrongRoot, recommitTestLocalWithdrawal)

			env.poll()

			env.requirePassed(t)
			require.Len(t, env.tags.calls, 1, "safe advances: the blocks are not in question")

			first := env.d.FirstDivergentBatch()
			require.NotNil(t, first)
			require.Equal(t, recommitTestBatchIndex, first.BatchIndex)
			require.Equal(t, batchHash, common.Hash(first.BatchHash))
			require.Equal(t, tx.Hash(), common.Hash(first.TxHash))
			require.Equal(t, recommitTestHeldBlock, first.L1BlockNumber)
			require.Equal(t, recommitTestLastBlock, first.LastL2BlockNumber)
			require.Equal(t, recommitTestWrongRoot, common.Hash(first.L1StateRoot))
			require.Equal(t, recommitTestLocalRoot, common.Hash(first.LocalStateRoot))
			require.Equal(t, recommitTestLocalWithdrawal, common.Hash(first.L1WithdrawalRoot))
			require.Equal(t, recommitTestLocalWithdrawal, common.Hash(first.LocalWithdrawalRoot))
		})
	}
}

func TestDerivationBlockWrongWithdrawalRootAloneIsDivergent(t *testing.T) {
	env := newRecommitTestEnv(t, VerifyModeLayer1)
	env.commit(t, recommitTestHeldBlock, recommitTestBatchIndex, common.HexToHash("0x1111"),
		recommitTestLocalRoot, recommitTestWrongRoot)

	env.poll()

	first := env.d.FirstDivergentBatch()
	require.NotNil(t, first)
	require.Equal(t, recommitTestWrongRoot, common.Hash(first.L1WithdrawalRoot))
	require.Equal(t, recommitTestLocalWithdrawal, common.Hash(first.LocalWithdrawalRoot))
}

// When the verifier cannot reach a verdict nothing is recorded. Layer1 mode
// retries the poll; local mode goes on.
func TestDerivationBlockNoVerdictIsNotDivergence(t *testing.T) {
	t.Run(VerifyModeLayer1, func(t *testing.T) {
		env := newRecommitTestEnv(t, VerifyModeLayer1)
		env.commit(t, recommitTestHeldBlock, recommitTestBatchIndex, common.HexToHash("0x1111"),
			recommitTestWrongRoot, recommitTestLocalWithdrawal)
		env.api.setWithdrawalFails(true)

		env.poll()

		require.Nil(t, env.cursor(), "the poll is retried until the verifier can run")
		require.Nil(t, env.d.FirstDivergentBatch())

		env.api.setWithdrawalFails(false)
		env.poll()
		env.requirePassed(t)
		require.NotNil(t, env.d.FirstDivergentBatch())
	})

	t.Run(VerifyModeLocal, func(t *testing.T) {
		env := newRecommitTestEnv(t, VerifyModeLocal)
		env.commit(t, recommitTestHeldBlock, recommitTestBatchIndex, common.HexToHash("0x1111"),
			recommitTestWrongRoot, recommitTestLocalWithdrawal)
		env.api.setWithdrawalFails(true)

		env.poll()

		env.requirePassed(t)
		require.Nil(t, env.d.FirstDivergentBatch())
	})
}

// The batch to challenge is the first divergent one, not each one seen.
func TestDerivationBlockReportsFirstDivergentBatch(t *testing.T) {
	env := newRecommitTestEnv(t, VerifyModeLayer1)
	env.commit(t, 12, 7, common.HexToHash("0x1111"), recommitTestWrongRoot, recommitTestLocalWithdrawal)
	env.commit(t, 14, 8, common.HexToHash("0x2222"), recommitTestWrongRoot, recommitTestLocalWithdrawal)
	env.commit(t, 16, 9, common.HexToHash("0x3333"), recommitTestLocalRoot, recommitTestLocalWithdrawal)

	env.poll()

	env.requirePassed(t)
	require.Equal(t, []uint64{7, 8}, env.divergentIndexes())
	require.Equal(t, uint64(7), env.d.FirstDivergentBatch().BatchIndex)
}

// A commit of batch index i means every earlier commit at or above i was
// reverted. A corrected recommit therefore clears the batch and all that
// followed it.
func TestDerivationBlockCorrectedRecommitClearsDivergentBatches(t *testing.T) {
	env := newRecommitTestEnv(t, VerifyModeLayer1)
	env.commit(t, 12, 7, common.HexToHash("0x1111"), recommitTestWrongRoot, recommitTestLocalWithdrawal)
	env.commit(t, 14, 8, common.HexToHash("0x2222"), recommitTestWrongRoot, recommitTestLocalWithdrawal)
	env.poll()
	require.Equal(t, []uint64{7, 8}, env.divergentIndexes())

	// Second range of the cursor: batch 7 is committed again with matching roots.
	env.commit(t, 35, 7, common.HexToHash("0x7777"), recommitTestLocalRoot, recommitTestLocalWithdrawal)
	env.api.setCommitted(8, common.Hash{})
	env.poll()

	require.Nil(t, env.d.FirstDivergentBatch())
}

func TestDerivationBlockRecommitThatStillDivergesReplacesEntry(t *testing.T) {
	env := newRecommitTestEnv(t, VerifyModeLayer1)
	env.commit(t, 12, 7, common.HexToHash("0x1111"), recommitTestWrongRoot, recommitTestLocalWithdrawal)
	env.commit(t, 14, 8, common.HexToHash("0x2222"), recommitTestWrongRoot, recommitTestLocalWithdrawal)
	env.poll()

	recommitHash := common.HexToHash("0x7777")
	recommit := env.commit(t, 35, 7, recommitHash, recommitTestLocalRoot, recommitTestWrongRoot)
	env.api.setCommitted(8, common.Hash{})
	env.poll()

	require.Equal(t, []uint64{7}, env.divergentIndexes())
	first := env.d.FirstDivergentBatch()
	require.Equal(t, recommitHash, common.Hash(first.BatchHash), "the entry now points at the commit that is valid on L1")
	require.Equal(t, recommit.Hash(), common.Hash(first.TxHash))
	require.Equal(t, uint64(35), first.L1BlockNumber)
}

// A reverted commit can no longer be challenged. It is dropped as soon as
// Rollup stops reporting its batch hash, before any recommit is seen.
func TestRefreshDivergentBatchesDropsRevertedCommit(t *testing.T) {
	env := newRecommitTestEnv(t, VerifyModeLayer1)
	env.commit(t, 12, 7, common.HexToHash("0x1111"), recommitTestWrongRoot, recommitTestLocalWithdrawal)
	env.poll()
	require.Equal(t, []uint64{7}, env.divergentIndexes())

	env.api.setCommitted(7, common.Hash{})
	env.d.refreshDivergentBatches(context.Background())

	require.Nil(t, env.d.FirstDivergentBatch())
}

// A finalized batch is past its challenge window. The batch to challenge
// moves on to the next divergent batch that is still open.
func TestRefreshDivergentBatchesSkipsFinalizedBatch(t *testing.T) {
	env := newRecommitTestEnv(t, VerifyModeLayer1)
	env.commit(t, 12, 7, common.HexToHash("0x1111"), recommitTestWrongRoot, recommitTestLocalWithdrawal)
	env.commit(t, 14, 8, common.HexToHash("0x2222"), recommitTestWrongRoot, recommitTestLocalWithdrawal)
	env.poll()
	require.Equal(t, uint64(7), env.d.FirstDivergentBatch().BatchIndex)

	env.api.setLastFinalized(7)
	env.d.refreshDivergentBatches(context.Background())

	require.Equal(t, []uint64{8}, env.divergentIndexes())
	require.Equal(t, uint64(8), env.d.FirstDivergentBatch().BatchIndex)
}

// The list lives in the database: a node restarted while a batch is still to
// be challenged keeps reporting it.
func TestDivergentBatchesSurviveRestart(t *testing.T) {
	env := newRecommitTestEnv(t, VerifyModeLayer1)
	env.commit(t, 12, 7, common.HexToHash("0x1111"), recommitTestWrongRoot, recommitTestLocalWithdrawal)
	env.poll()

	restarted := newRecommitTestEnv(t, VerifyModeLayer1)
	restarted.d.db = env.db

	first := restarted.d.FirstDivergentBatch()
	require.NotNil(t, first)
	require.Equal(t, uint64(7), first.BatchIndex)
}

func TestRewindAndResetDropsDivergentBatchesFromRewoundBlocks(t *testing.T) {
	env := newRecommitTestEnv(t, VerifyModeLayer1)
	env.commit(t, 12, 7, common.HexToHash("0x1111"), recommitTestWrongRoot, recommitTestLocalWithdrawal)
	env.commit(t, 14, 8, common.HexToHash("0x2222"), recommitTestWrongRoot, recommitTestLocalWithdrawal)
	env.poll()

	env.d.rewindAndReset(14)

	require.Equal(t, []uint64{7}, env.divergentIndexes())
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
