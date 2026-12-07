package derivation

import (
	"context"
	"encoding/json"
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

	rollupAddress common.Address
	committedSel  []byte
	from          common.Address
	header        *eth.Header

	l1Head         uint64
	committedBatch common.Hash
	logs           []eth.Log
	txs            map[common.Hash]*eth.Transaction

	// batchLogQueries counts eth_getLogs calls that filter on a batch index,
	// which only the corrected-commit look-ahead issues.
	batchLogQueries int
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
	var batchTopic *common.Hash
	if topics, ok := query["topics"].([]interface{}); ok && len(topics) > 1 {
		if alternatives, ok := topics[1].([]interface{}); ok && len(alternatives) == 1 {
			h := common.HexToHash(alternatives[0].(string))
			batchTopic = &h
		}
	}
	if batchTopic != nil {
		api.batchLogQueries++
	}

	out := make([]eth.Log, 0)
	for _, lg := range api.logs {
		if lg.BlockNumber < from || lg.BlockNumber > to {
			continue
		}
		if batchTopic != nil && lg.Topics[1] != *batchTopic {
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
		return recommitTestLocalWithdrawal.Bytes(), nil
	}
	input, _ := args["input"].(string)
	if input == "" {
		input, _ = args["data"].(string)
	}
	data := common.FromHex(input)
	if len(data) >= 4 && string(data[:4]) == string(api.committedSel) {
		return api.committedBatch.Bytes(), nil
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

// addCommit registers a commit transaction and its CommitBatch log and
// returns the batch hash carried by the log.
func (api *recommitTestEthAPI) addCommit(t *testing.T, tx *eth.Transaction, l1Block uint64, batchHash common.Hash) eth.Log {
	t.Helper()
	api.mu.Lock()
	defer api.mu.Unlock()

	lg := eth.Log{
		Address: api.rollupAddress,
		Topics: []common.Hash{
			RollupEventTopicHash,
			common.BigToHash(new(big.Int).SetUint64(recommitTestBatchIndex)),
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

func (api *recommitTestEthAPI) setCommitted(hash common.Hash) {
	api.mu.Lock()
	defer api.mu.Unlock()
	api.committedBatch = hash
}

func (api *recommitTestEthAPI) setL1Head(head uint64) {
	api.mu.Lock()
	defer api.mu.Unlock()
	api.l1Head = head
}

func (api *recommitTestEthAPI) batchQueries() int {
	api.mu.Lock()
	defer api.mu.Unlock()
	return api.batchLogQueries
}

type recommitTestEnv struct {
	d      *Derivation
	db     *selectorCursorTestDB
	api    *recommitTestEthAPI
	tags   *fakeTagL2Client
	abi    *abi.ABI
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
		rollupAddress: rollupAddress,
		committedSel:  rollupABI.Methods["committedBatches"].ID,
		from:          crypto.PubkeyToAddress(key.PublicKey),
		header: &eth.Header{
			Number:     new(big.Int).SetUint64(recommitTestLastBlock),
			Root:       recommitTestLocalRoot,
			Difficulty: big.NewInt(0),
			GasLimit:   30_000_000,
			Time:       1,
			Extra:      []byte{},
		},
		l1Head: 100,
		txs:    make(map[common.Hash]*eth.Transaction),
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
	parent := commonbatch.BatchHeaderV1{
		BatchHeaderV0: commonbatch.BatchHeaderV0{
			BatchIndex:           recommitTestBatchIndex - 1,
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

func (env *recommitTestEnv) commitStateTx(t *testing.T, nonce uint64, lastBlock uint64, postStateRoot, withdrawalRoot common.Hash) *eth.Transaction {
	t.Helper()
	calldata, err := env.abi.Pack("commitState", recommitTestInput(lastBlock, postStateRoot, withdrawalRoot))
	require.NoError(t, err)
	return env.signer(nonce, calldata)
}

func (env *recommitTestEnv) cursor() *uint64 {
	return env.db.ReadLatestDerivationL1Height()
}

func (env *recommitTestEnv) requireHeld(t *testing.T) {
	t.Helper()
	require.Nil(t, env.cursor(), "the L1 cursor must stay on the batch whose roots diverge")
	require.Empty(t, env.tags.calls, "safe must not advance past a batch that is held")
}

func (env *recommitTestEnv) requirePassed(t *testing.T) {
	t.Helper()
	cursor := env.cursor()
	require.NotNil(t, cursor)
	require.Equal(t, recommitTestStart+recommitTestRange, *cursor)
}

func TestUnpackCommitState(t *testing.T) {
	env := newRecommitTestEnv(t, VerifyModeLayer1)
	tx := env.commitStateTx(t, 0, recommitTestLastBlock, recommitTestLocalRoot, recommitTestLocalWithdrawal)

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
			tx := env.commitStateTx(t, 0, recommitTestLastBlock, recommitTestLocalRoot, recommitTestLocalWithdrawal)
			env.api.addCommit(t, tx, recommitTestHeldBlock, common.HexToHash("0x1111"))

			env.d.derivationBlock(context.Background())

			env.requirePassed(t)
			require.Len(t, env.tags.calls, 1)
			require.Equal(t, env.api.header.Hash(), env.tags.calls[0].safe)
			require.Zero(t, env.api.batchQueries())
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
			env.api.addCommit(t, env.signer(0, calldata), recommitTestHeldBlock, common.HexToHash("0x1111"))

			env.d.derivationBlock(context.Background())

			env.requirePassed(t)
		})
	}
}

// Local mode keeps root verification advisory: diverging roots do not hold
// the cursor and no look-ahead is started.
func TestDerivationBlockLocalModeDoesNotHoldOnDivergingRoots(t *testing.T) {
	env := newRecommitTestEnv(t, VerifyModeLocal)
	tx := env.commitStateTx(t, 0, recommitTestLastBlock, recommitTestWrongRoot, recommitTestLocalWithdrawal)
	env.api.addCommit(t, tx, recommitTestHeldBlock, common.HexToHash("0x1111"))
	env.api.setCommitted(common.HexToHash("0x2222"))

	env.d.derivationBlock(context.Background())

	env.requirePassed(t)
	require.Zero(t, env.api.batchQueries())
}

func TestDerivationBlockLayer1HoldsUntilCorrectedCommit(t *testing.T) {
	heldHash := common.HexToHash("0x1111")
	correctedHash := common.HexToHash("0x2222")

	t.Run("held commit is still the valid one", func(t *testing.T) {
		env := newRecommitTestEnv(t, VerifyModeLayer1)
		held := env.commitStateTx(t, 0, recommitTestLastBlock, recommitTestWrongRoot, recommitTestLocalWithdrawal)
		env.api.addCommit(t, held, recommitTestHeldBlock, heldHash)
		env.api.setCommitted(heldHash)

		env.d.derivationBlock(context.Background())

		env.requireHeld(t)
		require.Zero(t, env.api.batchQueries(), "nothing to scan while the chain still reports the held commit")
	})

	t.Run("reverted and not committed again", func(t *testing.T) {
		env := newRecommitTestEnv(t, VerifyModeLayer1)
		held := env.commitStateTx(t, 0, recommitTestLastBlock, recommitTestWrongRoot, recommitTestLocalWithdrawal)
		env.api.addCommit(t, held, recommitTestHeldBlock, heldHash)
		env.api.setCommitted(common.Hash{})

		env.d.derivationBlock(context.Background())

		env.requireHeld(t)
		require.Zero(t, env.api.batchQueries())
	})

	t.Run("wrong withdrawal root alone holds", func(t *testing.T) {
		env := newRecommitTestEnv(t, VerifyModeLayer1)
		held := env.commitStateTx(t, 0, recommitTestLastBlock, recommitTestLocalRoot, recommitTestWrongRoot)
		env.api.addCommit(t, held, recommitTestHeldBlock, heldHash)
		env.api.setCommitted(heldHash)

		env.d.derivationBlock(context.Background())

		env.requireHeld(t)
	})

	t.Run("committed again with matching roots", func(t *testing.T) {
		env := newRecommitTestEnv(t, VerifyModeLayer1)
		held := env.commitStateTx(t, 0, recommitTestLastBlock, recommitTestWrongRoot, recommitTestLocalWithdrawal)
		env.api.addCommit(t, held, recommitTestHeldBlock, heldHash)
		// Far ahead of the main cursor's first range, several scan chunks away.
		corrected := env.commitStateTx(t, 1, recommitTestLastBlock, recommitTestLocalRoot, recommitTestLocalWithdrawal)
		env.api.addCommit(t, corrected, 77, correctedHash)
		env.api.setCommitted(correctedHash)

		env.d.derivationBlock(context.Background())

		env.requirePassed(t)
		require.Len(t, env.tags.calls, 1)
		require.Nil(t, env.d.recommitScan, "the look-ahead is dropped once the batch passes")
		require.Greater(t, env.api.batchQueries(), 1, "the look-ahead is chunked by fetchBlockRange")
	})

	t.Run("committed again with roots that still diverge", func(t *testing.T) {
		env := newRecommitTestEnv(t, VerifyModeLayer1)
		held := env.commitStateTx(t, 0, recommitTestLastBlock, recommitTestWrongRoot, recommitTestLocalWithdrawal)
		env.api.addCommit(t, held, recommitTestHeldBlock, heldHash)
		stillWrong := env.commitStateTx(t, 1, recommitTestLastBlock, recommitTestLocalRoot, recommitTestWrongRoot)
		env.api.addCommit(t, stillWrong, 77, correctedHash)
		env.api.setCommitted(correctedHash)

		env.d.derivationBlock(context.Background())
		env.requireHeld(t)
		queries := env.api.batchQueries()
		require.NotZero(t, queries)

		// The chain still reports the commit that was already rejected.
		env.d.derivationBlock(context.Background())
		env.requireHeld(t)
		require.Equal(t, queries, env.api.batchQueries(), "a rejected commit is not scanned for again")

		// A third commit with matching roots releases the batch.
		finalHash := common.HexToHash("0x3333")
		final := env.commitStateTx(t, 2, recommitTestLastBlock, recommitTestLocalRoot, recommitTestLocalWithdrawal)
		env.api.addCommit(t, final, 90, finalHash)
		env.api.setCommitted(finalHash)

		env.d.derivationBlock(context.Background())
		env.requirePassed(t)
	})

	t.Run("committed again over a different block range", func(t *testing.T) {
		env := newRecommitTestEnv(t, VerifyModeLayer1)
		held := env.commitStateTx(t, 0, recommitTestLastBlock, recommitTestWrongRoot, recommitTestLocalWithdrawal)
		env.api.addCommit(t, held, recommitTestHeldBlock, heldHash)
		otherRange := env.commitStateTx(t, 1, recommitTestLastBlock+1, recommitTestLocalRoot, recommitTestLocalWithdrawal)
		env.api.addCommit(t, otherRange, 77, correctedHash)
		env.api.setCommitted(correctedHash)

		env.d.derivationBlock(context.Background())

		env.requireHeld(t)
	})

	t.Run("corrected commit not yet inside the confirmed range", func(t *testing.T) {
		env := newRecommitTestEnv(t, VerifyModeLayer1)
		held := env.commitStateTx(t, 0, recommitTestLastBlock, recommitTestWrongRoot, recommitTestLocalWithdrawal)
		env.api.addCommit(t, held, recommitTestHeldBlock, heldHash)
		corrected := env.commitStateTx(t, 1, recommitTestLastBlock, recommitTestLocalRoot, recommitTestLocalWithdrawal)
		env.api.addCommit(t, corrected, 120, correctedHash)
		env.api.setCommitted(correctedHash)

		env.d.derivationBlock(context.Background())
		env.requireHeld(t)
		require.NotNil(t, env.d.recommitScan)
		require.Equal(t, uint64(100), env.d.recommitScan.scannedTo)
		queries := env.api.batchQueries()

		env.api.setL1Head(130)
		env.d.derivationBlock(context.Background())
		env.requirePassed(t)
		require.Less(t, env.api.batchQueries()-queries, queries,
			"the second poll resumes after the blocks already scanned")
	})
}

// A recommit is processed after batches committed later may already have
// moved safe past it. It must not pull safe back.
func TestDerivationBlockRecommitDoesNotMoveSafeBackwards(t *testing.T) {
	env := newRecommitTestEnv(t, VerifyModeLocal)
	ahead := headerAt(recommitTestLastBlock+8, 0x01)
	env.d.tagAdvancer.advanceSafe(context.Background(), recommitTestBatchIndex+1, ahead)
	require.Len(t, env.tags.calls, 1)

	tx := env.commitStateTx(t, 0, recommitTestLastBlock, recommitTestLocalRoot, recommitTestLocalWithdrawal)
	env.api.addCommit(t, tx, recommitTestHeldBlock, common.HexToHash("0x1111"))

	env.d.derivationBlock(context.Background())

	env.requirePassed(t)
	require.Len(t, env.tags.calls, 1, "safe stays where the later batch put it")
	safeHash, safeNum := env.d.tagAdvancer.Safe()
	require.Equal(t, ahead.Hash(), safeHash)
	require.Equal(t, recommitTestLastBlock+8, safeNum)
}

func TestRewindAndResetDropsRecommitScan(t *testing.T) {
	env := newRecommitTestEnv(t, VerifyModeLayer1)
	env.d.recommitScan = &recommitScan{batchIndex: recommitTestBatchIndex, scannedTo: 50}

	env.d.rewindAndReset(20)

	require.Nil(t, env.d.recommitScan)
}
