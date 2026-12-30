package derivation

import (
	"bytes"
	"context"
	"errors"
	"math/big"
	"testing"

	"github.com/go-kit/kit/metrics/generic"
	"github.com/morph-l2/go-ethereum"
	"github.com/morph-l2/go-ethereum/accounts/abi"
	"github.com/morph-l2/go-ethereum/common"
	"github.com/morph-l2/go-ethereum/common/hexutil"
	eth "github.com/morph-l2/go-ethereum/core/types"
	"github.com/stretchr/testify/require"
	tmlog "github.com/tendermint/tendermint/libs/log"

	"morph-l2/bindings/bindings"
	"morph-l2/bindings/predeploys"
	nodedb "morph-l2/node/db"
)

var (
	faultTestLocalStateRoot      = common.HexToHash("0xa1")
	faultTestLocalWithdrawalRoot = common.HexToHash("0xb2")
	faultTestWrongRoot           = common.HexToHash("0xdead")
)

// faultTestEnv is a derivation wired to the in-process RPC fake, with fault
// detection on. The fake serves both L1 and L2: the local last block of every
// batch is block 42 with state root faultTestLocalStateRoot, and the message
// passer answers faultTestLocalWithdrawalRoot.
type faultTestEnv struct {
	d     *Derivation
	db    *selectorCursorTestDB
	api   *selectorCursorEthAPI
	gauge *generic.Gauge

	// Rollup contract state served by eth_call.
	lastFinalized uint64
	lastCommitted uint64
	batchHashes   map[uint64]common.Hash
	// withdrawalRootErr, when set, is the JSON-RPC error the L2 node answers
	// messageRoot() with, as a node without the historical state does.
	withdrawalRootErr error
	// onCall, when set, runs before an eth_call is answered.
	onCall func(selector []byte)
}

// newFaultTestEnv builds an env whose L1 holds one commit tx per calldata.
// The detector starts initialized and empty; tests of initialization reset
// it to nil.
func newFaultTestEnv(t *testing.T, verifyMode string, calldatas ...[]byte) *faultTestEnv {
	t.Helper()
	d, db, api := newSelectorCursorTestEnv(t, verifyMode, calldatas)
	env := &faultTestEnv{
		d:           d,
		db:          db,
		api:         api,
		gauge:       generic.NewGauge("batch_root_exception"),
		batchHashes: make(map[uint64]common.Hash),
	}
	api.header.Root = faultTestLocalStateRoot

	passer, err := bindings.NewL2ToL1MessagePasser(predeploys.L2ToL1MessagePasserAddr, d.l1Client)
	require.NoError(t, err)
	d.L2ToL1MessagePasser = passer
	d.metrics.BatchStatus = env.gauge
	d.faultDetection = true
	d.faultDetector = newFaultDetector(nil, nil)
	db.faultyStored = true

	rollupABI := d.rollupABI
	passerABI, err := bindings.L2ToL1MessagePasserMetaData.GetAbi()
	require.NoError(t, err)
	word := func(v uint64) []byte { return common.BigToHash(new(big.Int).SetUint64(v)).Bytes() }
	api.call = func(data []byte) (hexutil.Bytes, error) {
		selector, args := data[:4], data[4:]
		if env.onCall != nil {
			env.onCall(selector)
		}
		switch {
		case bytes.Equal(selector, passerABI.Methods["messageRoot"].ID):
			if env.withdrawalRootErr != nil {
				return nil, env.withdrawalRootErr
			}
			return faultTestLocalWithdrawalRoot.Bytes(), nil
		case bytes.Equal(selector, rollupABI.Methods["lastFinalizedBatchIndex"].ID):
			return word(env.lastFinalized), nil
		case bytes.Equal(selector, rollupABI.Methods["lastCommittedBatchIndex"].ID):
			return word(env.lastCommitted), nil
		case bytes.Equal(selector, rollupABI.Methods["committedBatches"].ID):
			return env.batchHashes[new(big.Int).SetBytes(args).Uint64()].Bytes(), nil
		case bytes.Equal(selector, rollupABI.Methods["batchDataStore"].ID):
			// originTimestamp equals the fake L1 header time.
			return bytes.Join([][]byte{word(1), word(0), word(0), word(0)}, nil), nil
		}
		return nil, errors.New("unexpected eth_call")
	}
	return env
}

// faultTestCommitState packs a commitState call declaring the given roots for
// a batch ending at L2 block 42.
func faultTestCommitState(t *testing.T, stateRoot, withdrawalRoot common.Hash) []byte {
	t.Helper()
	calldata, err := newFixtureDerivation(t).rollupABI.Pack("commitState", modernBatchDataInput{
		Version:           1,
		ParentBatchHeader: buildV1ParentHeader(0, 41),
		LastBlockNumber:   42,
		PostStateRoot:     stateRoot,
		WithdrawalRoot:    withdrawalRoot,
	})
	require.NoError(t, err)
	return calldata
}

func faultTestBatchHash(batchIndex uint64) common.Hash {
	return common.BigToHash(new(big.Int).SetUint64(0xbb0000 + batchIndex))
}

func (env *faultTestEnv) rollupLog(topic common.Hash, batchIndex uint64, batchHash, txHash common.Hash) eth.Log {
	return eth.Log{
		Address:     env.api.rollupAddress,
		Topics:      []common.Hash{topic, common.BigToHash(new(big.Int).SetUint64(batchIndex)), batchHash},
		TxHash:      txHash,
		BlockHash:   env.api.header.Hash(),
		BlockNumber: selectorCursorTestL1Height,
	}
}

// commitLog is the CommitBatch log of the env's tx number txIndex.
func (env *faultTestEnv) commitLog(txIndex int, batchIndex uint64) eth.Log {
	return env.rollupLog(RollupEventTopicHash, batchIndex, faultTestBatchHash(batchIndex), env.api.txs[txIndex].Hash())
}

func (env *faultTestEnv) revertLog(batchIndex uint64) eth.Log {
	return env.rollupLog(revertBatchEventTopicHash, batchIndex, faultTestBatchHash(batchIndex), common.HexToHash("0x7e"))
}

func (env *faultTestEnv) finalizeLog(batchIndex uint64) eth.Log {
	return env.rollupLog(finalizeBatchEventTopicHash, batchIndex, faultTestBatchHash(batchIndex), common.HexToHash("0xf1"))
}

func (env *faultTestEnv) requireCursor(t *testing.T, want uint64) {
	t.Helper()
	cursor := env.db.ReadLatestDerivationL1Height()
	require.NotNil(t, cursor)
	require.Equal(t, want, *cursor)
}

func storedFaultyIndexes(db *selectorCursorTestDB) []uint64 {
	indexes := make([]uint64, 0, len(db.faultyBatches))
	for _, b := range db.faultyBatches {
		indexes = append(indexes, b.BatchIndex)
	}
	return indexes
}

func TestRollupEventTopicsMatchABI(t *testing.T) {
	rollupABI, err := bindings.RollupMetaData.GetAbi()
	require.NoError(t, err)
	require.Equal(t, rollupABI.Events["CommitBatch"].ID, RollupEventTopicHash)
	require.Equal(t, rollupABI.Events["RevertBatch"].ID, revertBatchEventTopicHash)
	require.Equal(t, rollupABI.Events["FinalizeBatch"].ID, finalizeBatchEventTopicHash)
}

func TestUnpackCommitRoots(t *testing.T) {
	d := newFixtureDerivation(t)
	input := modernBatchDataInput{
		Version:           1,
		ParentBatchHeader: buildV1ParentHeader(0, 41),
		LastBlockNumber:   42,
		PostStateRoot:     common.HexToHash("0x0a"),
		WithdrawalRoot:    common.HexToHash("0x0b"),
	}
	signature := struct {
		SignedSequencersBitmap *big.Int
		SequencerSets          []byte
		Signature              []byte
	}{SignedSequencersBitmap: big.NewInt(0)}

	pack := func(contractABI *abi.ABI, method string, args ...interface{}) []byte {
		calldata, err := contractABI.Pack(method, args...)
		require.NoError(t, err)
		return calldata
	}
	calldatas := map[string][]byte{
		"commitBatch":                        pack(d.rollupABI, "commitBatch", input),
		"commitState":                        pack(d.rollupABI, "commitState", input),
		"commitBatchWithProof":               pack(d.rollupABI, "commitBatchWithProof", input, []byte{}, []byte{}),
		"pre-submitter commitBatch":          pack(d.preSubmitterRollupABI, "commitBatch", input, signature),
		"pre-submitter commitState":          pack(d.preSubmitterRollupABI, "commitState", input, signature),
		"pre-submitter commitBatchWithProof": pack(d.preSubmitterRollupABI, "commitBatchWithProof", input, signature, []byte{}, []byte{}),
	}
	for name, calldata := range calldatas {
		t.Run(name, func(t *testing.T) {
			batch, ok := d.unpackCommitRoots(calldata)
			require.True(t, ok)
			require.Equal(t, uint64(42), batch.LastBlockNumber)
			require.Equal(t, common.HexToHash("0x0a"), batch.PostStateRoot)
			require.Equal(t, common.HexToHash("0x0b"), batch.WithdrawRoot)
		})
	}

	for name, calldata := range map[string][]byte{
		"unknown selector":      {0xde, 0xad, 0xbe, 0xef},
		"short calldata":        {0x01, 0x02},
		"malformed commitState": calldatas["commitState"][:40],
	} {
		t.Run(name, func(t *testing.T) {
			_, ok := d.unpackCommitRoots(calldata)
			require.False(t, ok)
		})
	}
}

// A blobless commit is skipped by derivation in both verify modes; with fault
// detection on, its declared roots are still judged.
func TestFaultDetectionJudgesBloblessCommit(t *testing.T) {
	const batchIndex = uint64(7)
	nodeError := errors.New("missing trie node")

	tests := []struct {
		name              string
		stateRoot         common.Hash
		withdrawalRoot    common.Hash
		withdrawalRootErr error
		wantFaulty        bool
		wantCached        bool
	}{
		{
			name:           "both roots match",
			stateRoot:      faultTestLocalStateRoot,
			withdrawalRoot: faultTestLocalWithdrawalRoot,
			wantCached:     true,
		},
		{
			name:           "state root differs",
			stateRoot:      faultTestWrongRoot,
			withdrawalRoot: faultTestLocalWithdrawalRoot,
			wantFaulty:     true,
			wantCached:     true,
		},
		{
			name:           "withdrawal root differs",
			stateRoot:      faultTestLocalStateRoot,
			withdrawalRoot: faultTestWrongRoot,
			wantFaulty:     true,
			wantCached:     true,
		},
		{
			name:              "withdrawal root unavailable and state root matches: no verdict",
			stateRoot:         faultTestLocalStateRoot,
			withdrawalRoot:    faultTestWrongRoot,
			withdrawalRootErr: nodeError,
		},
		{
			name:              "withdrawal root unavailable and state root differs",
			stateRoot:         faultTestWrongRoot,
			withdrawalRoot:    faultTestLocalWithdrawalRoot,
			withdrawalRootErr: nodeError,
			wantFaulty:        true,
		},
	}

	for _, verifyMode := range []string{VerifyModeLayer1, VerifyModeLocal} {
		for _, test := range tests {
			t.Run(verifyMode+"/"+test.name, func(t *testing.T) {
				env := newFaultTestEnv(t, verifyMode, faultTestCommitState(t, test.stateRoot, test.withdrawalRoot))
				env.api.logs = []eth.Log{env.commitLog(0, batchIndex)}
				env.withdrawalRootErr = test.withdrawalRootErr

				env.d.derivationBlock(context.Background())

				env.requireCursor(t, selectorCursorTestL1Height)
				if test.wantFaulty {
					require.Equal(t, []*nodedb.FaultyBatch{{
						BatchIndex:       batchIndex,
						BatchHash:        faultTestBatchHash(batchIndex),
						L1BlockNumber:    selectorCursorTestL1Height,
						TxHash:           env.api.txs[0].Hash(),
						L1StateRoot:      test.stateRoot,
						L1WithdrawalRoot: test.withdrawalRoot,
					}}, env.db.faultyBatches)
					require.Equal(t, float64(batchIndex), env.gauge.Value())
				} else {
					require.Empty(t, env.db.faultyBatches)
					require.Equal(t, float64(0), env.gauge.Value())
				}
				require.Equal(t, env.db.faultyBatches, env.d.faultDetector.faultyBatches)

				if test.wantCached {
					require.Equal(t, &nodedb.LocalBatchRoots{
						BatchIndex:      batchIndex,
						LastBlockNumber: 42,
						StateRoot:       faultTestLocalStateRoot,
						WithdrawalRoot:  faultTestLocalWithdrawalRoot,
					}, env.db.localRoots[batchIndex])
				} else {
					require.Empty(t, env.db.localRoots, "only complete local roots are cached")
				}
			})
		}
	}
}

// A blobless recommit reuses the roots saved for its batch index when they
// are for the same last block, without reading the local chain again.
func TestFaultDetectionBloblessCommitReusesCachedRoots(t *testing.T) {
	const batchIndex = uint64(7)
	cachedState, cachedWithdrawal := common.HexToHash("0xc1"), common.HexToHash("0xc2")

	t.Run("same last block", func(t *testing.T) {
		env := newFaultTestEnv(t, VerifyModeLocal, faultTestCommitState(t, cachedState, cachedWithdrawal))
		env.api.logs = []eth.Log{env.commitLog(0, batchIndex)}
		env.d.faultDetector = newFaultDetector([]*nodedb.LocalBatchRoots{{
			BatchIndex: batchIndex, LastBlockNumber: 42, StateRoot: cachedState, WithdrawalRoot: cachedWithdrawal,
		}}, nil)

		env.d.derivationBlock(context.Background())

		env.requireCursor(t, selectorCursorTestL1Height)
		require.Empty(t, env.db.faultyBatches, "the commit matches the cached roots, not the ones the fake chain serves")
	})

	t.Run("different last block falls back to the local chain", func(t *testing.T) {
		env := newFaultTestEnv(t, VerifyModeLocal, faultTestCommitState(t, cachedState, cachedWithdrawal))
		env.api.logs = []eth.Log{env.commitLog(0, batchIndex)}
		env.d.faultDetector = newFaultDetector([]*nodedb.LocalBatchRoots{{
			BatchIndex: batchIndex, LastBlockNumber: 41, StateRoot: cachedState, WithdrawalRoot: cachedWithdrawal,
		}}, nil)

		env.d.derivationBlock(context.Background())

		env.requireCursor(t, selectorCursorTestL1Height)
		require.Equal(t, []uint64{batchIndex}, storedFaultyIndexes(env.db))
		require.Equal(t, uint64(42), env.db.localRoots[batchIndex].LastBlockNumber, "the cache entry is replaced")
	})
}

// Events are handled in L1 log order, so a revert and a recommit in the same
// poll end with the verdict on the recommit.
func TestFaultDetectionHandlesEventsInLogOrder(t *testing.T) {
	faulty := faultTestCommitState(t, faultTestWrongRoot, faultTestLocalWithdrawalRoot)
	fine := faultTestCommitState(t, faultTestLocalStateRoot, faultTestLocalWithdrawalRoot)

	t.Run("faulty commit, revert, fine recommit", func(t *testing.T) {
		env := newFaultTestEnv(t, VerifyModeLocal, faulty, fine)
		env.api.logs = []eth.Log{env.commitLog(0, 7), env.revertLog(7), env.commitLog(1, 7)}

		env.d.derivationBlock(context.Background())

		env.requireCursor(t, selectorCursorTestL1Height)
		require.Empty(t, env.db.faultyBatches)
		require.Equal(t, float64(0), env.gauge.Value())
	})

	t.Run("revert drops the later records, recommit is judged again", func(t *testing.T) {
		env := newFaultTestEnv(t, VerifyModeLocal, faulty)
		env.d.faultDetector = newFaultDetector(nil, []*nodedb.FaultyBatch{
			testFaultyBatch(5, 10), testFaultyBatch(7, 11), testFaultyBatch(8, 12),
		})
		env.api.logs = []eth.Log{env.revertLog(7), env.revertLog(8), env.commitLog(0, 7)}

		env.d.derivationBlock(context.Background())

		require.Equal(t, []uint64{5, 7}, storedFaultyIndexes(env.db))
		require.Equal(t, env.api.txs[0].Hash(), env.db.faultyBatches[1].TxHash, "the record is the recommit, not the reverted commit")
		require.Equal(t, float64(5), env.gauge.Value(), "the gauge reports the lowest faulty batch")
	})

	t.Run("revert without a recommit", func(t *testing.T) {
		env := newFaultTestEnv(t, VerifyModeLocal, fine)
		env.d.faultDetector = newFaultDetector(nil, []*nodedb.FaultyBatch{
			testFaultyBatch(5, 10), testFaultyBatch(7, 11), testFaultyBatch(8, 12),
		})
		env.api.logs = []eth.Log{env.revertLog(7), env.revertLog(8)}

		env.d.derivationBlock(context.Background())

		env.requireCursor(t, selectorCursorTestL1Height)
		require.Equal(t, []uint64{5}, storedFaultyIndexes(env.db))
		require.Equal(t, float64(5), env.gauge.Value())
	})

	t.Run("finalize clears records and local roots up to the batch", func(t *testing.T) {
		env := newFaultTestEnv(t, VerifyModeLocal, fine)
		seeded := []*nodedb.LocalBatchRoots{testLocalRoots(5), testLocalRoots(6), testLocalRoots(7)}
		for _, roots := range seeded {
			env.db.localRoots[roots.BatchIndex] = roots
		}
		env.d.faultDetector = newFaultDetector(seeded, []*nodedb.FaultyBatch{testFaultyBatch(5, 10), testFaultyBatch(7, 11)})
		env.api.logs = []eth.Log{env.finalizeLog(5), env.finalizeLog(6)}

		env.d.derivationBlock(context.Background())

		require.Equal(t, []uint64{7}, storedFaultyIndexes(env.db))
		require.Equal(t, float64(7), env.gauge.Value())
		require.Len(t, env.db.localRoots, 1)
		require.Contains(t, env.db.localRoots, uint64(7))
	})
}

// A poll that aborts must leave no trace: the cursor stays, and so do the
// live detector and the persisted state.
func TestFaultDetectionAbortedPollChangesNothing(t *testing.T) {
	faulty := faultTestCommitState(t, faultTestWrongRoot, faultTestLocalWithdrawalRoot)

	t.Run("later log aborts the poll", func(t *testing.T) {
		malformed := []byte{0x15, 0x44, 0xba, 0x3a, 0xde, 0xad}
		env := newFaultTestEnv(t, VerifyModeLocal, faulty, malformed)
		env.api.logs = []eth.Log{env.commitLog(0, 7), env.commitLog(1, 8)}

		env.d.derivationBlock(context.Background())

		require.Nil(t, env.db.ReadLatestDerivationL1Height())
		require.Empty(t, env.db.faultyBatches)
		require.Empty(t, env.d.faultDetector.faultyBatches)
		require.Equal(t, float64(0), env.gauge.Value())
	})

	t.Run("transient failure reading the local withdrawal root", func(t *testing.T) {
		env := newFaultTestEnv(t, VerifyModeLocal, faulty)
		env.api.logs = []eth.Log{env.commitLog(0, 7)}
		caller, err := bindings.NewL2ToL1MessagePasserCaller(predeploys.L2ToL1MessagePasserAddr, failingContractCaller{})
		require.NoError(t, err)
		env.d.L2ToL1MessagePasser = &bindings.L2ToL1MessagePasser{L2ToL1MessagePasserCaller: *caller}

		env.d.derivationBlock(context.Background())

		require.Nil(t, env.db.ReadLatestDerivationL1Height(), "the poll is retried instead of recording a verdict on partial data")
		require.Empty(t, env.db.faultyBatches)
		require.Empty(t, env.d.faultDetector.faultyBatches)
	})
}

// failingContractCaller fails every call the way a dropped connection does:
// with an error that is not a JSON-RPC error response.
type failingContractCaller struct{}

func (failingContractCaller) CodeAt(context.Context, common.Address, *big.Int) ([]byte, error) {
	return nil, errors.New("connection refused")
}

func (failingContractCaller) CallContract(context.Context, ethereum.CallMsg, *big.Int) ([]byte, error) {
	return nil, errors.New("connection refused")
}

// With detection off nothing is compared and nothing is stored.
func TestFaultDetectionOff(t *testing.T) {
	for _, verifyMode := range []string{VerifyModeLayer1, VerifyModeLocal} {
		t.Run(verifyMode, func(t *testing.T) {
			env := newFaultTestEnv(t, verifyMode, faultTestCommitState(t, faultTestWrongRoot, faultTestWrongRoot))
			env.api.logs = []eth.Log{env.commitLog(0, 7)}
			env.d.faultDetection = false
			env.d.faultDetector = nil
			env.db.faultyStored = false
			lastCommitted := env.d.rollupABI.Methods["lastCommittedBatchIndex"].ID
			env.api.call = func(data []byte) (hexutil.Bytes, error) {
				if !bytes.Equal(data[:4], lastCommitted) {
					t.Errorf("unexpected eth_call %x with fault detection off", data[:4])
				}
				return common.LeftPadBytes([]byte{1}, 32), nil
			}

			env.d.derivationBlock(context.Background())

			env.requireCursor(t, selectorCursorTestL1Height)
			require.False(t, env.db.faultyStored)
			require.Empty(t, env.db.localRoots)
			require.Nil(t, env.d.faultDetector)
			require.Equal(t, float64(0), env.gauge.Value())
		})
	}
}

// The first poll that reaches the L1 head with detection on builds the state
// from the Rollup contract at that poll's last block.
func TestFaultDetectionInitialization(t *testing.T) {
	fine := faultTestCommitState(t, faultTestLocalStateRoot, faultTestLocalWithdrawalRoot)
	faulty := faultTestCommitState(t, faultTestWrongRoot, faultTestLocalWithdrawalRoot)

	// Rollup at the snapshot: finalized up to 4, committed up to 6. Batch 5
	// was committed faulty, reverted and recommitted fine; batch 6 is faulty.
	// Batch 4 is finalized and batch 5's first commit is no longer standing,
	// so neither may be judged.
	newEnv := func(t *testing.T) *faultTestEnv {
		env := newFaultTestEnv(t, VerifyModeLocal, faulty, fine, faulty)
		env.d.faultDetector = nil
		env.db.faultyStored = false
		env.lastFinalized, env.lastCommitted = 4, 6
		env.batchHashes[4] = faultTestBatchHash(4)
		env.batchHashes[5] = faultTestBatchHash(5)
		env.batchHashes[6] = faultTestBatchHash(6)
		revertedCommit := env.commitLog(0, 5)
		revertedCommit.Topics[2] = common.HexToHash("0x0ddba7c4")
		finalizedCommit := env.commitLog(0, 4)
		env.api.logs = []eth.Log{finalizedCommit, revertedCommit, env.commitLog(1, 5), env.commitLog(2, 6)}
		return env
	}

	t.Run("judges every unfinalized batch as committed at the snapshot", func(t *testing.T) {
		env := newEnv(t)

		env.d.derivationBlock(context.Background())

		env.requireCursor(t, selectorCursorTestL1Height)
		require.True(t, env.db.faultyStored)
		require.Equal(t, []uint64{6}, storedFaultyIndexes(env.db))
		require.Equal(t, env.api.txs[2].Hash(), env.db.faultyBatches[0].TxHash)
		require.Equal(t, float64(6), env.gauge.Value())
		require.Len(t, env.db.localRoots, 2)
		require.Contains(t, env.db.localRoots, uint64(5))
		require.Contains(t, env.db.localRoots, uint64(6))
		require.NotNil(t, env.d.faultDetector)
	})

	t.Run("nothing unfinalized yields an empty initialized state", func(t *testing.T) {
		env := newEnv(t)
		env.lastFinalized = 6

		env.d.derivationBlock(context.Background())

		env.requireCursor(t, selectorCursorTestL1Height)
		require.True(t, env.db.faultyStored)
		require.Empty(t, env.db.faultyBatches)
		require.NotNil(t, env.d.faultDetector)
	})

	t.Run("waits until the poll reaches the L1 head", func(t *testing.T) {
		env := newEnv(t)
		env.d.startHeight = selectorCursorTestL1Height - 2
		env.d.fetchBlockRange = 1

		// First poll covers [40, 41], below the L1 head at 42.
		env.d.derivationBlock(context.Background())
		env.requireCursor(t, selectorCursorTestL1Height-1)
		require.False(t, env.db.faultyStored)
		require.Nil(t, env.d.faultDetector)

		env.d.derivationBlock(context.Background())
		env.requireCursor(t, selectorCursorTestL1Height)
		require.True(t, env.db.faultyStored)
		require.Equal(t, []uint64{6}, storedFaultyIndexes(env.db))
	})

	t.Run("snapshot block replaced during initialization aborts the poll", func(t *testing.T) {
		env := newEnv(t)
		// The L1 block changes after the poll recorded its hash, while
		// initialization is reading the contract.
		lastFinalized := env.d.rollupABI.Methods["lastFinalizedBatchIndex"].ID
		env.onCall = func(selector []byte) {
			if bytes.Equal(selector, lastFinalized) {
				env.api.header.Extra = []byte("reorged")
			}
		}

		env.d.derivationBlock(context.Background())

		require.Nil(t, env.db.ReadLatestDerivationL1Height())
		require.False(t, env.db.faultyStored)
		require.Nil(t, env.d.faultDetector)
	})
}

// A commit derivation has just processed is judged against the header it
// advanced safe to, and always refreshes the cached roots.
func TestFaultDetectionDerivedCommit(t *testing.T) {
	env := newFaultTestEnv(t, VerifyModeLayer1, []byte{0x00})
	lastHeader := &eth.Header{Number: big.NewInt(42), Root: faultTestLocalStateRoot}
	lg := env.rollupLog(RollupEventTopicHash, 7, faultTestBatchHash(7), common.HexToHash("0x77"))

	faults := newFaultDetector([]*nodedb.LocalBatchRoots{{
		BatchIndex: 7, LastBlockNumber: 42, StateRoot: common.HexToHash("0x57a1e"), WithdrawalRoot: common.HexToHash("0x57a1e"),
	}}, nil)
	batchInfo := &BatchInfo{root: faultTestLocalStateRoot, withdrawalRoot: faultTestLocalWithdrawalRoot}
	require.NoError(t, env.d.checkDerivedCommit(context.Background(), faults, lg, batchInfo, lastHeader))
	require.Empty(t, faults.faultyBatches)
	require.Equal(t, faultTestLocalStateRoot, faults.cachedRoots(7).StateRoot, "stale cached roots are overwritten")
	require.Equal(t, faultTestLocalWithdrawalRoot, faults.cachedRoots(7).WithdrawalRoot)

	batchInfo = &BatchInfo{root: faultTestLocalStateRoot, withdrawalRoot: faultTestWrongRoot}
	require.NoError(t, env.d.checkDerivedCommit(context.Background(), faults, lg, batchInfo, lastHeader))
	require.Equal(t, []*nodedb.FaultyBatch{{
		BatchIndex:       7,
		BatchHash:        faultTestBatchHash(7),
		L1BlockNumber:    selectorCursorTestL1Height,
		TxHash:           common.HexToHash("0x77"),
		L1StateRoot:      faultTestLocalStateRoot,
		L1WithdrawalRoot: faultTestWrongRoot,
	}}, faults.faultyBatches)
}

// Moving the L1 cursor back drops the fault records of commits above the new
// cursor in the same write; local roots are kept.
func TestFaultDetectionCursorRewind(t *testing.T) {
	records := func() []*nodedb.FaultyBatch {
		return []*nodedb.FaultyBatch{testFaultyBatch(1, 100), testFaultyBatch(2, 150), testFaultyBatch(3, 151)}
	}

	t.Run("rewindAndReset", func(t *testing.T) {
		db := newSelectorCursorTestDB()
		gauge := generic.NewGauge("batch_root_exception")
		d := newBlockLossTestDerivation(db)
		d.metrics.BatchStatus = gauge
		roots := []*nodedb.LocalBatchRoots{testLocalRoots(1), testLocalRoots(2), testLocalRoots(3)}
		d.faultDetector = newFaultDetector(roots, records())
		db.WriteDerivationProgressWithFaults(200, nil, &nodedb.FaultDetectionUpdate{FaultyBatches: records(), LocalRoots: roots})

		// Rewinding to 151 replays from 151: only that commit is dropped.
		d.rewindAndReset(151)
		require.Equal(t, uint64(150), *db.ReadLatestDerivationL1Height())
		require.Equal(t, []uint64{1, 2}, storedFaultyIndexes(db))
		require.Equal(t, []uint64{1, 2}, faultyIndexes(d.faultDetector))
		require.Len(t, db.localRoots, 3)
		require.Equal(t, float64(1), gauge.Value())

		d.rewindAndReset(100)
		require.Empty(t, db.faultyBatches)
		require.True(t, db.faultyStored)
		require.Equal(t, float64(0), gauge.Value())
	})

	t.Run("rewindAndReset without fault detection state", func(t *testing.T) {
		db := newSelectorCursorTestDB()
		d := newBlockLossTestDerivation(db)
		db.WriteLatestDerivationL1Height(200)

		d.rewindAndReset(151)
		require.Equal(t, uint64(150), *db.ReadLatestDerivationL1Height())
		require.False(t, db.faultyStored)
	})

	t.Run("reset-l1-height", func(t *testing.T) {
		db := newSelectorCursorTestDB()
		db.WriteDerivationProgressWithFaults(200, nil, &nodedb.FaultDetectionUpdate{FaultyBatches: records()})

		resetDerivationCursor(db, tmlog.NewNopLogger(), 150)
		require.Equal(t, uint64(150), *db.ReadLatestDerivationL1Height())
		require.Equal(t, []uint64{1, 2}, storedFaultyIndexes(db))
	})

	t.Run("reset-l1-height without fault detection state", func(t *testing.T) {
		db := newSelectorCursorTestDB()
		db.WriteLatestDerivationL1Height(200)

		resetDerivationCursor(db, tmlog.NewNopLogger(), 150)
		require.Equal(t, uint64(150), *db.ReadLatestDerivationL1Height())
		require.False(t, db.faultyStored)
	})
}

// A restart restores the persisted state and sets the gauge from it.
func TestLoadFaultDetector(t *testing.T) {
	t.Run("restores persisted state", func(t *testing.T) {
		db := newSelectorCursorTestDB()
		db.WriteDerivationProgressWithFaults(200, nil, &nodedb.FaultDetectionUpdate{
			FaultyBatches: []*nodedb.FaultyBatch{testFaultyBatch(4, 100), testFaultyBatch(6, 150)},
			LocalRoots:    []*nodedb.LocalBatchRoots{testLocalRoots(4), testLocalRoots(5)},
		})
		gauge := generic.NewGauge("batch_root_exception")
		d := newBlockLossTestDerivation(db)
		d.metrics.BatchStatus = gauge

		d.loadFaultDetector()

		require.Equal(t, []uint64{4, 6}, faultyIndexes(d.faultDetector))
		require.Equal(t, testLocalRoots(5), d.faultDetector.cachedRoots(5))
		require.Equal(t, float64(4), gauge.Value())
	})

	t.Run("nothing persisted", func(t *testing.T) {
		gauge := generic.NewGauge("batch_root_exception")
		d := newBlockLossTestDerivation(newSelectorCursorTestDB())
		d.metrics.BatchStatus = gauge

		d.loadFaultDetector()

		require.Nil(t, d.faultDetector)
		require.Equal(t, float64(0), gauge.Value())
	})
}

// A derived commit whose roots diverge still advances safe and reports the
// batch; a subsequent RevertBatch and fine commitState clear the report while
// keeping safe at the derived height.
func TestFaultDetectionDerivedCommitInLoopAndRevertRecovery(t *testing.T) {
	fine := faultTestCommitState(t, faultTestLocalStateRoot, faultTestLocalWithdrawalRoot)
	env := newFaultTestEnv(t, VerifyModeLocal, fine)
	env.d.tagAdvancer = newTagAdvancer(&fakeTagL2Client{unsafe: 100}, env.d.metrics, env.d.logger)

	lastHeader := &eth.Header{Number: big.NewInt(42), Root: faultTestLocalStateRoot}
	commitLg := env.rollupLog(RollupEventTopicHash, 7, faultTestBatchHash(7), common.HexToHash("0x7701"))
	faults := env.d.faultDetector.clone()
	batchInfo := &BatchInfo{
		batchIndex:      7,
		lastBlockNumber: 42,
		root:            faultTestWrongRoot,
		withdrawalRoot:  faultTestLocalWithdrawalRoot,
	}
	env.d.tagAdvancer.advanceSafe(context.Background(), batchInfo.batchIndex, lastHeader)
	require.NoError(t, env.d.checkDerivedCommit(context.Background(), faults, commitLg, batchInfo, lastHeader))
	env.d.commitProgress(selectorCursorTestL1Height, nil, faults)

	_, safeNum := env.d.tagAdvancer.Safe()
	require.Equal(t, uint64(42), safeNum, "divergent root must not hold safe back")
	require.Equal(t, float64(7), env.gauge.Value())
	require.Equal(t, []uint64{7}, storedFaultyIndexes(env.db))
	require.NotNil(t, env.d.faultDetector.cachedRoots(7))

	env.db.latestDerivation = nil
	env.api.logs = []eth.Log{env.revertLog(7), env.commitLog(0, 7)}
	env.d.derivationBlock(context.Background())

	require.Empty(t, env.db.faultyBatches)
	require.Equal(t, float64(0), env.gauge.Value())
	_, safeNumAfter := env.d.tagAdvancer.Safe()
	require.Equal(t, uint64(42), safeNumAfter)
}

// When the local chain has not reached the batch's last block yet, the commit
// is not flagged as faulty and no roots are cached, while any earlier faulty
// record at or above that batch index is cleared.
func TestFaultDetectionMissingLocalHeader(t *testing.T) {
	faulty := faultTestCommitState(t, faultTestWrongRoot, faultTestLocalWithdrawalRoot)
	env := newFaultTestEnv(t, VerifyModeLocal, faulty)
	env.d.faultDetector = newFaultDetector(nil, []*nodedb.FaultyBatch{testFaultyBatch(7, 10)})
	env.api.header = nil

	faults := env.d.faultDetector.clone()
	err := env.d.judgeCommit(context.Background(), faults, batchCommit{
		batchIndex:      7,
		batchHash:       faultTestBatchHash(7),
		l1BlockNumber:   selectorCursorTestL1Height,
		txHash:          common.HexToHash("0x7702"),
		lastBlockNumber: 42,
		stateRoot:       faultTestWrongRoot,
		withdrawalRoot:  faultTestLocalWithdrawalRoot,
	}, nil)
	require.NoError(t, err)
	require.Empty(t, faults.faultyBatches, "old faulty record at index 7 is cleared and no new fault is queued")
	require.Nil(t, faults.cachedRoots(7), "missing local block must not cache roots")
}

// l1BlockAtTime binary-searches across blocks, and backfillFaults pages over
// multiple fetchBlockRange windows while keeping the latest recommit log.
func TestFaultDetectionBackfillPaginationAndBinarySearch(t *testing.T) {
	faulty := faultTestCommitState(t, faultTestWrongRoot, faultTestLocalWithdrawalRoot)
	fine := faultTestCommitState(t, faultTestLocalStateRoot, faultTestLocalWithdrawalRoot)
	env := newFaultTestEnv(t, VerifyModeLocal, faulty, fine)
	env.d.faultDetector = nil
	env.db.faultyStored = false
	env.d.fetchBlockRange = 2
	env.lastFinalized, env.lastCommitted = 4, 5
	env.batchHashes[5] = faultTestBatchHash(5)

	// Two logs with the same (index, hash): the later recommit wins.
	firstSameHash := env.commitLog(0, 5)
	secondSameHash := env.commitLog(1, 5)
	env.api.logs = []eth.Log{firstSameHash, secondSameHash}

	found, err := env.d.l1BlockAtTime(context.Background(), 1, selectorCursorTestL1Height)
	require.NoError(t, err)
	require.Equal(t, uint64(0), found)

	foundFuture, err := env.d.l1BlockAtTime(context.Background(), 999, selectorCursorTestL1Height)
	require.NoError(t, err)
	require.Equal(t, selectorCursorTestL1Height, foundFuture, "timestamp above all blocks returns upTo")

	env.d.derivationBlock(context.Background())
	require.True(t, env.db.faultyStored)
	require.Empty(t, env.db.faultyBatches, "the later fine recommit overwrote the earlier log")
}

// Starting with fault detection disabled clears any persisted state left by an
// earlier run so re-enabling later initializes from scratch.
func TestFaultDetectionDisabledStartupClearsPersistedState(t *testing.T) {
	db := newSelectorCursorTestDB()
	db.WriteDerivationProgressWithFaults(100, nil, &nodedb.FaultDetectionUpdate{
		FaultyBatches: []*nodedb.FaultyBatch{testFaultyBatch(5, 90)},
		LocalRoots:    []*nodedb.LocalBatchRoots{testLocalRoots(5)},
	})
	require.True(t, db.faultyStored)
	require.NotEmpty(t, db.faultyBatches)

	db.DeleteFaultDetectionState()
	d := newBlockLossTestDerivation(db)
	d.loadFaultDetector()

	require.False(t, db.faultyStored)
	require.Empty(t, db.faultyBatches)
	require.Empty(t, db.localRoots)
	require.Nil(t, d.faultDetector)
}

// When the last remaining faulty batch is finalized without being reverted,
// the gauge resets from that batch index back to 0 and its cached roots are pruned.
func TestFaultDetectionFinalizeLastFaultyResetsGaugeToZero(t *testing.T) {
	fine := faultTestCommitState(t, faultTestLocalStateRoot, faultTestLocalWithdrawalRoot)
	env := newFaultTestEnv(t, VerifyModeLocal, fine)
	env.d.faultDetector = newFaultDetector(
		[]*nodedb.LocalBatchRoots{testLocalRoots(7)},
		[]*nodedb.FaultyBatch{testFaultyBatch(7, 10)},
	)
	env.d.reportFirstFaultyBatch()
	require.Equal(t, float64(7), env.gauge.Value())

	env.api.logs = []eth.Log{env.finalizeLog(7)}
	env.d.derivationBlock(context.Background())

	require.Empty(t, env.db.faultyBatches)
	require.Empty(t, env.db.localRoots)
	require.Equal(t, float64(0), env.gauge.Value(), "gauge must reset to 0 once the last faulty batch is finalized")
}

