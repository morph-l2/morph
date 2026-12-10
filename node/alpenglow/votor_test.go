package alpenglow

import (
	"fmt"
	"testing"

	"github.com/morph-l2/go-ethereum/common"
	"github.com/stretchr/testify/require"
)

// fakeEnv records what Votor does.
type fakeEnv struct {
	votes    []string
	timeouts []uint64
	reject   map[common.Hash]bool // blocks PrepareBlock refuses
}

func (e *fakeEnv) CastVote(typ VoteType, slot uint64, hash common.Hash) {
	if typ.forBlock() {
		e.votes = append(e.votes, fmt.Sprintf("%s %d %x", typ, slot, hash[31]))
	} else {
		e.votes = append(e.votes, fmt.Sprintf("%s %d", typ, slot))
	}
}

func (e *fakeEnv) ScheduleTimeouts(firstSlot uint64) { e.timeouts = append(e.timeouts, firstSlot) }

func (e *fakeEnv) PrepareBlock(b BlockInfo) bool { return !e.reject[b.Hash] }

// take returns the votes cast since the last call.
func (e *fakeEnv) take() []string {
	votes := e.votes
	e.votes = nil
	return votes
}

func newTestVotor() (*Votor, *fakeEnv) {
	env := &fakeEnv{reject: map[common.Hash]bool{}}
	return NewVotor(env, 0), env
}

func TestVotorNotarizesAndFinalizes(t *testing.T) {
	v, env := newTestVotor()

	v.OnParentReady(1, rootHash)
	require.Equal(t, []uint64{1}, env.timeouts)
	v.OnParentReady(1, blockB)
	require.Equal(t, []uint64{1}, env.timeouts, "timeouts are set on the first ParentReady only")

	v.OnBlock(BlockInfo{1, blockA, rootHash})
	require.Equal(t, []string{"notar 1 a1"}, env.take())
	v.OnBlock(BlockInfo{1, blockB, rootHash})
	require.Empty(t, env.take(), "one notarization vote per slot")

	v.OnBlockNotarized(1, blockA)
	require.Equal(t, []string{"final 1"}, env.take())
	v.OnBlockNotarized(1, blockA)
	require.Empty(t, env.take())

	// The next slot of the window builds on the block just notarized, even
	// after that block was finalized and older slots were pruned.
	v.Prune(1)
	v.OnBlock(BlockInfo{2, blockB, blockA})
	require.Equal(t, []string{"notar 2 b2"}, env.take())
	// The certificate may come before the block.
	v.OnBlockNotarized(3, common.Hash{3})
	v.OnBlock(BlockInfo{3, common.Hash{3}, blockB})
	require.Equal(t, []string{"notar 3 0", "final 3"}, env.take())
}

func TestVotorWaitsForTheParent(t *testing.T) {
	v, env := newTestVotor()

	// Blocks arrive out of order and before the window's parent is ready.
	v.OnBlock(BlockInfo{2, blockB, blockA})
	v.OnBlock(BlockInfo{1, blockA, rootHash})
	require.Empty(t, env.take())

	v.OnParentReady(1, rootHash)
	require.Equal(t, []string{"notar 1 a1", "notar 2 b2"}, env.take())

	// A block that does not extend what this node notarized is never voted for.
	v.OnBlock(BlockInfo{3, common.Hash{3}, blockA})
	v.CheckPendingBlocks()
	require.Empty(t, env.take())
}

func TestVotorWaitsForExecution(t *testing.T) {
	v, env := newTestVotor()
	env.reject[blockA] = true

	v.OnParentReady(1, rootHash)
	v.OnBlock(BlockInfo{1, blockA, rootHash})
	require.Empty(t, env.take(), "the block cannot be executed yet")

	delete(env.reject, blockA)
	v.CheckPendingBlocks()
	require.Equal(t, []string{"notar 1 a1"}, env.take())
}

func TestVotorSkipsOnTimeout(t *testing.T) {
	v, env := newTestVotor()
	v.OnParentReady(1, rootHash)
	v.OnBlock(BlockInfo{1, blockA, rootHash})
	require.Equal(t, []string{"notar 1 a1"}, env.take())

	v.OnTimeout(1)
	require.Empty(t, env.take(), "already voted in slot 1")

	// The block of slot 2 never arrives: the rest of the window is skipped.
	v.OnTimeout(2)
	require.Equal(t, []string{"skip 2", "skip 3", "skip 4"}, env.take())

	v.OnBlock(BlockInfo{2, blockB, blockA})
	v.OnTimeout(3)
	require.Empty(t, env.take(), "no notarization vote after a skip vote")
}

func TestVotorFallbackVotes(t *testing.T) {
	t.Run("notar-fallback rules out the finalization vote", func(t *testing.T) {
		v, env := newTestVotor()
		v.OnParentReady(1, rootHash)
		v.OnBlock(BlockInfo{1, blockA, rootHash})
		env.take()

		v.OnSafeToNotar(1, blockB)
		require.Equal(t, []string{"skip 2", "skip 3", "skip 4", "notar-fallback 1 b2"}, env.take())
		v.OnBlockNotarized(1, blockA)
		require.Empty(t, env.take())
	})

	t.Run("skip-fallback rules out the finalization vote", func(t *testing.T) {
		v, env := newTestVotor()
		v.OnParentReady(1, rootHash)
		v.OnBlock(BlockInfo{1, blockA, rootHash})
		env.take()

		v.OnSafeToSkip(1)
		require.Equal(t, []string{"skip 2", "skip 3", "skip 4", "skip-fallback 1"}, env.take())
		v.OnBlockNotarized(1, blockA)
		require.Empty(t, env.take())
	})

	t.Run("no fallback vote after the finalization vote", func(t *testing.T) {
		v, env := newTestVotor()
		v.OnParentReady(1, rootHash)
		v.OnBlock(BlockInfo{1, blockA, rootHash})
		v.OnBlockNotarized(1, blockA)
		require.Equal(t, []string{"notar 1 a1", "final 1"}, env.take())

		v.OnSafeToNotar(1, blockB)
		v.OnSafeToSkip(1)
		require.Equal(t, []string{"skip 2", "skip 3", "skip 4"}, env.take())
	})
}

func TestVotorResumesFromRestoredVotes(t *testing.T) {
	restore := func(v *Votor, typ VoteType, slot uint64, hash common.Hash) {
		v.Restore(&Vote{Type: typ, Slot: slot, BlockHash: hash})
	}

	t.Run("a notarization vote is not repeated and can still be finalized", func(t *testing.T) {
		v, env := newTestVotor()
		restore(v, VoteNotar, 1, blockA)

		v.OnParentReady(1, rootHash)
		v.OnBlock(BlockInfo{1, blockB, rootHash})
		require.Empty(t, env.take(), "already voted in slot 1 before the restart")

		v.OnBlockNotarized(1, blockA)
		require.Equal(t, []string{"final 1"}, env.take())
		// The next slot still builds on the block notarized before the restart.
		v.OnBlock(BlockInfo{2, blockB, blockA})
		require.Equal(t, []string{"notar 2 b2"}, env.take())
	})

	t.Run("a finalization vote is not repeated and rules out fallback votes", func(t *testing.T) {
		v, env := newTestVotor()
		restore(v, VoteNotar, 1, blockA)
		restore(v, VoteFinal, 1, common.Hash{})

		v.OnBlockNotarized(1, blockA)
		v.OnSafeToNotar(1, blockB)
		v.OnSafeToSkip(1)
		require.Equal(t, []string{"skip 2", "skip 3", "skip 4"}, env.take())
	})

	t.Run("a skip or fallback vote still rules out the finalization vote", func(t *testing.T) {
		for _, typ := range []VoteType{VoteSkipFallback, VoteNotarFallback} {
			v, env := newTestVotor()
			restore(v, VoteNotar, 1, blockA)
			restore(v, typ, 1, blockB)
			v.OnBlockNotarized(1, blockA)
			require.Empty(t, env.take(), typ.String())
		}

		v, env := newTestVotor()
		restore(v, VoteSkip, 1, common.Hash{})
		v.OnParentReady(1, rootHash)
		v.OnBlock(BlockInfo{1, blockA, rootHash})
		v.OnBlockNotarized(1, blockA)
		require.Empty(t, env.take())
	})
}

func TestVotorTimeoutsForAWindowJoinedMidway(t *testing.T) {
	// The node starts with slot 5 finalized: it never saw the parent of
	// that window become ready, so nothing has set the window's timeouts.
	env := &fakeEnv{reject: map[common.Hash]bool{}}
	v := NewVotor(env, 5)

	v.EnsureTimeouts(5)
	v.EnsureTimeouts(5)
	require.Equal(t, []uint64{5}, env.timeouts, "scheduled once")

	// When they fire, the rest of the window is skipped; the finalized slot is left alone.
	v.OnTimeout(5)
	v.OnTimeout(6)
	require.Equal(t, []string{"skip 6", "skip 7", "skip 8"}, env.take())

	// A block left waiting in a slot is dropped once that slot is finalized.
	v.OnBlock(BlockInfo{9, blockA, blockB})
	v.Prune(9)
	v.OnParentReady(9, blockB)
	v.CheckPendingBlocks()
	require.Empty(t, env.take())
}
