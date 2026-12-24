package l1sequencer

import (
	"context"
	"math/big"
	"testing"

	"github.com/morph-l2/go-ethereum"
	"github.com/morph-l2/go-ethereum/common"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	tmlog "github.com/tendermint/tendermint/libs/log"

	"morph-l2/bindings/bindings"
)

var (
	seqA = common.HexToAddress("0x00000000000000000000000000000000000000a1")
	seqB = common.HexToAddress("0x00000000000000000000000000000000000000b2")
	seqC = common.HexToAddress("0x00000000000000000000000000000000000000c3")
)

// fakeL1 is a bind.ContractCaller that answers getSequencerHistory with
// whatever history the test sets, standing in for an L1 endpoint. Swapping the
// history between calls is how a test models reads landing on different nodes.
type fakeL1 struct {
	t       *testing.T
	history []bindings.L1SequencerHistoryRecord
}

func (f *fakeL1) CodeAt(context.Context, common.Address, *big.Int) ([]byte, error) {
	return []byte{0x01}, nil
}

func (f *fakeL1) CallContract(_ context.Context, _ ethereum.CallMsg, _ *big.Int) ([]byte, error) {
	parsed, err := bindings.L1SequencerMetaData.GetAbi()
	require.NoError(f.t, err)
	history := f.history
	if history == nil {
		history = []bindings.L1SequencerHistoryRecord{}
	}
	out, err := parsed.Methods["getSequencerHistory"].Outputs.Pack(history)
	require.NoError(f.t, err)
	return out, nil
}

func record(start uint64, addr common.Address) bindings.L1SequencerHistoryRecord {
	return bindings.L1SequencerHistoryRecord{StartL2Block: start, SequencerAddr: addr}
}

func newTestVerifier(t *testing.T, l1 *fakeL1) *SequencerVerifier {
	t.Helper()
	caller, err := bindings.NewL1SequencerCaller(common.HexToAddress("0x01"), l1)
	require.NoError(t, err)
	return &SequencerVerifier{caller: caller, logger: tmlog.NewNopLogger()}
}

func sequencerAt(t *testing.T, v *SequencerVerifier, height uint64) common.Address {
	t.Helper()
	addr, err := v.SequencerAtHeight(height)
	require.NoError(t, err, "no sequencer at height %d", height)
	return addr
}

// TestSyncHistoryIgnoresShorterRead is the regression test for a stale L1 view.
// Reads at the "finalized" tag can come from different nodes — a fallback
// endpoint after a failover, or another backend behind one provider — and the
// later read can be the older one. A shorter history used to replace the cache,
// so the rotated-out sequencer was trusted again for the heights the dropped
// record covered.
func TestSyncHistoryIgnoresShorterRead(t *testing.T) {
	l1 := &fakeL1{t: t, history: []bindings.L1SequencerHistoryRecord{record(0, seqA), record(100, seqB)}}
	v := newTestVerifier(t, l1)
	require.NoError(t, v.syncHistory())
	require.Equal(t, seqB, sequencerAt(t, v, 150))

	// A lagging node has not seen the rotation to seqB yet.
	l1.history = []bindings.L1SequencerHistoryRecord{record(0, seqA)}
	require.NoError(t, v.syncHistory())

	assert.Len(t, v.history, 2, "a shorter history must not replace the cache")
	assert.Equal(t, seqB, sequencerAt(t, v, 150), "the rotated-out sequencer must not be trusted again")
	ok, err := v.IsSequencerAt(seqA, 150)
	require.NoError(t, err)
	assert.False(t, ok)
	assert.Equal(t, seqA, sequencerAt(t, v, 50), "earlier heights are unaffected")
}

// TestSyncHistoryAcceptsLongerRead pins the normal path, including that a cached
// lookup for the open-ended last interval is recomputed once a new record bounds
// it.
func TestSyncHistoryAcceptsLongerRead(t *testing.T) {
	l1 := &fakeL1{t: t, history: []bindings.L1SequencerHistoryRecord{record(0, seqA), record(100, seqB)}}
	v := newTestVerifier(t, l1)
	require.NoError(t, v.syncHistory())
	require.Equal(t, seqB, sequencerAt(t, v, 500), "primes the cursor on the last interval")

	l1.history = append(l1.history, record(300, seqC))
	require.NoError(t, v.syncHistory())

	assert.Len(t, v.history, 3)
	assert.Equal(t, seqC, sequencerAt(t, v, 500), "the new record must take effect past its start height")
	assert.Equal(t, seqB, sequencerAt(t, v, 200))
}

// TestSyncHistoryEmptyReadKeepsCache: an endpoint so far behind that it predates
// the contract's first record returns nothing; that must not wipe the cache.
func TestSyncHistoryEmptyReadKeepsCache(t *testing.T) {
	l1 := &fakeL1{t: t, history: []bindings.L1SequencerHistoryRecord{record(0, seqA)}}
	v := newTestVerifier(t, l1)
	require.NoError(t, v.syncHistory())

	l1.history = nil
	require.NoError(t, v.syncHistory())

	assert.Len(t, v.history, 1)
	assert.Equal(t, seqA, sequencerAt(t, v, 10))
}
