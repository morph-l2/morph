package alpenglow

import (
	"testing"

	"github.com/morph-l2/go-ethereum/common"
	"github.com/stretchr/testify/require"
)

var (
	rootHash = common.HexToHash("0x01")
	blockA   = common.HexToHash("0xa1")
	blockB   = common.HexToHash("0xb2")
)

// poolFixture is a Pool over five validators with 20% of the stake each, so
// that each vote moves a tally by exactly one threshold step.
type poolFixture struct {
	t       *testing.T
	pool    *Pool
	vs      *ValidatorSet
	keys    []*SecretKey
	parents map[common.Hash]common.Hash
}

func newPoolFixture(t *testing.T, self int) *poolFixture {
	vs, keys := newTestValidators(t, 1, 1, 1, 1, 1)
	f := &poolFixture{t: t, vs: vs, keys: keys, parents: map[common.Hash]common.Hash{}}
	f.pool = NewPool(vs, testChain, self, 0, rootHash, func(h common.Hash) (common.Hash, bool) {
		parent, ok := f.parents[h]
		return parent, ok
	})
	return f
}

func signedVote(keys []*SecretKey, validator int, typ VoteType, slot uint64, hash common.Hash) *Vote {
	return &Vote{
		Type: typ, Slot: slot, BlockHash: hash, Validator: uint16(validator),
		Signature: keys[validator].Sign(signBytes(testChain, byte(typ), slot, hash)),
	}
}

// vote adds a vote that must be stored and returns what it produced.
func (f *poolFixture) vote(validator int, typ VoteType, slot uint64, hash common.Hash) ([]*Certificate, []Event) {
	f.t.Helper()
	added, certs, events, err := f.pool.AddVote(signedVote(f.keys, validator, typ, slot, hash), true)
	require.NoError(f.t, err)
	require.True(f.t, added)
	return certs, events
}

func certTypes(certs []*Certificate) []CertType {
	var types []CertType
	for _, c := range certs {
		types = append(types, c.Type)
	}
	return types
}

func TestPoolFastFinalization(t *testing.T) {
	f := newPoolFixture(t, -1)
	require.Equal(t, []Event{{EvParentReady, 1, rootHash}}, f.pool.Start())

	for v := 0; v < 2; v++ {
		certs, events := f.vote(v, VoteNotar, 1, blockA)
		require.Empty(t, certs)
		require.Empty(t, events)
	}

	// 60%: notarized, not yet final.
	certs, events := f.vote(2, VoteNotar, 1, blockA)
	require.Equal(t, []CertType{CertNotar}, certTypes(certs))
	require.Equal(t, []Event{{EvBlockNotarized, 1, blockA}}, events)
	require.Nil(t, f.pool.FinalityProof(1))

	// 80%: fast-finalized after a single round of votes.
	certs, events = f.vote(3, VoteNotar, 1, blockA)
	require.Equal(t, []CertType{CertFastFinal}, certTypes(certs))
	require.Equal(t, []Event{{EvFinalized, 1, blockA}}, events)
	require.Equal(t, []CertType{CertFastFinal}, certTypes(f.pool.FinalityProof(1)))
}

func TestPoolSlowFinalization(t *testing.T) {
	f := newPoolFixture(t, -1)

	// The finalization votes arrive first: a finalization certificate alone
	// does not say which block is final.
	for v := 0; v < 2; v++ {
		f.vote(v, VoteFinal, 1, common.Hash{})
	}
	certs, events := f.vote(2, VoteFinal, 1, common.Hash{})
	require.Equal(t, []CertType{CertFinal}, certTypes(certs))
	require.Empty(t, events)

	for v := 0; v < 2; v++ {
		f.vote(v, VoteNotar, 1, blockA)
	}
	certs, events = f.vote(2, VoteNotar, 1, blockA)
	require.Equal(t, []CertType{CertNotar}, certTypes(certs))
	require.Equal(t, []Event{{EvBlockNotarized, 1, blockA}, {EvFinalized, 1, blockA}}, events)
	require.Equal(t, []CertType{CertNotar, CertFinal}, certTypes(f.pool.FinalityProof(1)))
}

func TestPoolStoresVotesPerDefinition12(t *testing.T) {
	f := newPoolFixture(t, -1)
	add := func(typ VoteType, hash common.Hash) bool {
		added, _, _, err := f.pool.AddVote(signedVote(f.keys, 0, typ, 1, hash), true)
		require.NoError(t, err)
		return added
	}

	require.True(t, add(VoteNotar, blockA))
	require.False(t, add(VoteNotar, blockA), "duplicate")
	require.False(t, add(VoteNotar, blockB), "second notarization vote of the slot")
	require.False(t, add(VoteSkip, common.Hash{}), "skip vote after a notarization vote")

	for i := byte(1); i <= 3; i++ {
		require.True(t, add(VoteNotarFallback, common.Hash{i}))
	}
	require.False(t, add(VoteNotarFallback, common.Hash{1}), "duplicate notar-fallback")
	require.False(t, add(VoteNotarFallback, common.Hash{4}), "fourth notar-fallback")

	require.True(t, add(VoteSkipFallback, common.Hash{}))
	require.False(t, add(VoteSkipFallback, common.Hash{}))
	require.True(t, add(VoteFinal, common.Hash{}))
	require.False(t, add(VoteFinal, common.Hash{}))

	// A bad signature or a malformed vote is an error, not a silent drop.
	bad := signedVote(f.keys, 1, VoteNotar, 1, blockA)
	bad.Validator = 2
	_, _, _, err := f.pool.AddVote(bad, true)
	require.ErrorContains(t, err, "invalid signature")
	_, _, _, err = f.pool.AddVote(signedVote(f.keys, 1, VoteSkip, 1, blockA), true)
	require.ErrorContains(t, err, "malformed")
}

func TestPoolParentReady(t *testing.T) {
	f := newPoolFixture(t, -1)
	skip := func(slot uint64) []Event {
		var events []Event
		for v := 0; v < 3; v++ {
			_, events = f.vote(v, VoteSkip, slot, common.Hash{})
		}
		return events
	}
	notarize := func(slot uint64, hash common.Hash) []Event {
		var events []Event
		for v := 0; v < 3; v++ {
			_, events = f.vote(v, VoteNotar, slot, hash)
		}
		return events
	}

	// Slot 2 is notarized; it becomes a parent for slot 5 only once slots 3 and 4 are skipped.
	require.Equal(t, []Event{{EvBlockNotarized, 2, blockA}}, notarize(2, blockA))
	require.Empty(t, skip(4))
	require.Equal(t, []Event{{EvParentReady, 5, blockA}}, skip(3))

	// Slot 2 is also skipped, by the two validators that did not notarize it and
	// a skip-fallback vote. That does not make the root a parent while slot 1 is open...
	f.vote(3, VoteSkip, 2, common.Hash{})
	f.vote(4, VoteSkip, 2, common.Hash{})
	certs, events := f.vote(0, VoteSkipFallback, 2, common.Hash{})
	require.Equal(t, []CertType{CertSkip}, certTypes(certs))
	require.Empty(t, events)
	// ...and does once slot 1 is skipped too.
	require.Equal(t, []Event{{EvParentReady, 5, rootHash}}, skip(1))

	// Skipping the whole next window carries both parents over to slot 9.
	for slot := uint64(5); slot < 8; slot++ {
		require.Empty(t, skip(slot))
	}
	require.ElementsMatch(t, []Event{{EvParentReady, 9, blockA}, {EvParentReady, 9, rootHash}}, skip(8))

	// A new root replaces every older parent.
	require.Equal(t, []Event{{EvParentReady, 13, blockB}}, f.pool.SetRoot(12, blockB))
	added, _, _, err := f.pool.AddVote(signedVote(f.keys, 4, VoteSkip, 12, common.Hash{}), true)
	require.NoError(t, err)
	require.False(t, added, "votes at or below the root are dropped")
}

func TestPoolSafeToNotar(t *testing.T) {
	t.Run("40% of the stake notarized another block", func(t *testing.T) {
		f := newPoolFixture(t, 0)
		f.vote(0, VoteSkip, 1, common.Hash{})
		_, events := f.vote(1, VoteNotar, 1, blockA)
		require.Empty(t, events)

		// The block is not stored yet: it has to be repaired first.
		_, events = f.vote(2, VoteNotar, 1, blockA)
		require.Equal(t, []Event{{EvNeedBlock, 1, blockA}}, events)
		// It is asked for again for as long as it is missing: a request can fail.
		require.Equal(t, []Event{{EvNeedBlock, 1, blockA}}, f.pool.Recheck())

		f.parents[blockA] = rootHash
		require.Equal(t, []Event{{EvSafeToNotar, 1, blockA}}, f.pool.Recheck())
		require.Empty(t, f.pool.Recheck(), "emitted once")
	})

	t.Run("skip and notar votes reach 60% together", func(t *testing.T) {
		f := newPoolFixture(t, 0)
		f.parents[blockA] = rootHash
		f.vote(0, VoteSkip, 1, common.Hash{})
		_, events := f.vote(1, VoteNotar, 1, blockA)
		require.Empty(t, events, "20% notar + 20% skip")
		_, events = f.vote(2, VoteSkip, 1, common.Hash{})
		require.Equal(t, []Event{{EvSafeToNotar, 1, blockA}}, events)
	})

	t.Run("not for the block this node notarized, nor before it voted", func(t *testing.T) {
		f := newPoolFixture(t, 0)
		f.parents[blockA] = rootHash
		f.vote(1, VoteNotar, 1, blockA)
		_, events := f.vote(2, VoteNotar, 1, blockA)
		require.Empty(t, events, "this node has not voted in the slot")
		_, events = f.vote(0, VoteNotar, 1, blockA)
		require.Equal(t, []Event{{EvBlockNotarized, 1, blockA}}, events)
	})

	t.Run("past the first slot the parent must be certified", func(t *testing.T) {
		f := newPoolFixture(t, 0)
		f.parents[blockB] = blockA // blockB sits in slot 2, its parent in slot 1
		f.vote(0, VoteSkip, 2, common.Hash{})
		f.vote(1, VoteNotar, 2, blockB)
		_, events := f.vote(2, VoteNotar, 2, blockB)
		require.Empty(t, events)

		f.vote(1, VoteNotar, 1, blockA)
		f.vote(2, VoteNotar, 1, blockA)
		_, events = f.vote(3, VoteNotar, 1, blockA)
		require.Equal(t, []Event{{EvBlockNotarized, 1, blockA}, {EvSafeToNotar, 2, blockB}}, events)
	})
}

func TestPoolSafeToSkip(t *testing.T) {
	f := newPoolFixture(t, 0)
	f.vote(0, VoteNotar, 1, blockA)
	_, events := f.vote(1, VoteNotar, 1, blockB)
	require.Empty(t, events, "20% of the stake outside the largest block")
	// skip(20%) + notar(40%) - max notar(20%) = 40%.
	_, events = f.vote(2, VoteSkip, 1, common.Hash{})
	require.Equal(t, []Event{{EvSafeToSkip, 1, common.Hash{}}}, events)
}

func TestPoolCertificateExchange(t *testing.T) {
	sender := newPoolFixture(t, -1)
	receiver := NewPool(sender.vs, testChain, -1, 0, rootHash, func(common.Hash) (common.Hash, bool) { return common.Hash{}, false })

	// A skip certificate mixing skip and skip-fallback votes.
	sender.vote(0, VoteNotar, 1, blockA)
	sender.vote(0, VoteSkipFallback, 1, common.Hash{})
	sender.vote(1, VoteSkip, 1, common.Hash{})
	certs, _ := sender.vote(2, VoteSkip, 1, common.Hash{})
	require.Equal(t, []CertType{CertSkip}, certTypes(certs))
	skip := certs[0]

	// A notar-fallback certificate mixing notarization and notar-fallback votes.
	sender.vote(3, VoteNotar, 1, blockA)
	certs, _ = sender.vote(1, VoteNotarFallback, 1, blockA)
	require.Equal(t, []CertType{CertNotarFallback}, certTypes(certs))
	notarFallback := certs[0]

	for _, cert := range []*Certificate{skip, notarFallback} {
		added, _, err := receiver.AddCert(cert)
		require.NoError(t, err)
		require.True(t, added)
		added, _, err = receiver.AddCert(cert)
		require.NoError(t, err)
		require.False(t, added, "already stored")
	}

	tamper := func(change func(c *Certificate)) error {
		c := *skip
		c.Slot = 2 // a slot the receiver holds no certificate for
		c.Signers = append([]byte(nil), skip.Signers...)
		c.Fallback = append([]byte(nil), skip.Fallback...)
		change(&c)
		_, _, err := receiver.AddCert(&c)
		return err
	}
	require.ErrorContains(t, tamper(func(c *Certificate) {}), "invalid signature", "signed for another slot")
	require.ErrorContains(t, tamper(func(c *Certificate) { c.Type = CertFinal }), "must not carry fallback signers")
	require.ErrorContains(t, tamper(func(c *Certificate) { bitmap(c.Signers).set(4) }), "invalid signature", "claims a signer who did not sign")
	require.ErrorContains(t, tamper(func(c *Certificate) { c.Signers = newBitmap(5); c.Fallback = newBitmap(5) }), "below its stake threshold")
	require.ErrorContains(t, tamper(func(c *Certificate) { bitmap(c.Fallback).set(1) }), "inconsistent", "a validator in both bitmaps")
	require.ErrorContains(t, tamper(func(c *Certificate) { c.BlockHash = blockA }), "malformed")
}

func TestPoolAcceptsVotesRelativeToTheFrontier(t *testing.T) {
	f := newPoolFixture(t, 0)
	add := func(validator int, slot uint64, verify bool) bool {
		added, _, _, err := f.pool.AddVote(signedVote(f.keys, validator, VoteSkip, slot, common.Hash{}), verify)
		require.NoError(t, err)
		return added
	}

	require.True(t, add(4, MaxSlotLookahead, true))
	require.False(t, add(4, MaxSlotLookahead+1, true), "too far past anything certified")

	// Slots advance on skip certificates without anything being finalized.
	// The horizon follows them, or the node would one day stop accepting votes.
	const frontier = MaxSlotLookahead
	for v := 1; v <= 3; v++ {
		f.vote(v, VoteSkip, frontier, common.Hash{})
	}
	require.Equal(t, uint64(frontier), f.pool.Frontier())
	require.True(t, add(1, frontier+MaxSlotLookahead, true))
	require.False(t, add(1, frontier+MaxSlotLookahead+1, true))

	// The node's own votes are kept wherever they are: forgetting one could
	// let the node contradict it.
	require.True(t, add(0, frontier+MaxSlotLookahead+1, false))
	require.Len(t, f.pool.OwnVotesAt(frontier+MaxSlotLookahead+1), 1)
}
