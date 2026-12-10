package alpenglow

import (
	"encoding/binary"
	"errors"
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/morph-l2/go-ethereum/common"
	"github.com/morph-l2/go-ethereum/crypto"
	"github.com/morph-l2/go-ethereum/rlp"
	"github.com/stretchr/testify/require"
	tmlog "github.com/tendermint/tendermint/libs/log"
)

// mockExec is an execution layer that stores blocks and nothing else. A block
// is valid if its parent has been applied.
type mockExec struct {
	mu          sync.Mutex
	id          byte
	built       uint64
	genesis     common.Hash
	blocks      map[common.Hash]mockBlock
	validateErr error // what ValidateBlock returns
}

type mockBlock struct {
	Parent  common.Hash
	Number  uint64
	Salt    []byte // makes blocks of different builders distinct
	payload []byte
}

func newMockExec(id byte) *mockExec {
	genesis := common.HexToHash("0x6e")
	return &mockExec{id: id, genesis: genesis, blocks: map[common.Hash]mockBlock{genesis: {}}}
}

func (m *mockExec) GenesisHash() (common.Hash, error) { return m.genesis, nil }

func (m *mockExec) HasBlock(hash common.Hash) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	_, ok := m.blocks[hash]
	return ok
}

func (m *mockExec) BuildBlock(parent common.Hash) ([]byte, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	p, ok := m.blocks[parent]
	if !ok {
		return nil, errors.New("parent block not found")
	}
	m.built++
	return rlp.EncodeToBytes(&mockBlock{Parent: parent, Number: p.Number + 1, Salt: []byte{m.id, byte(m.built >> 8), byte(m.built)}})
}

func (m *mockExec) DecodeBlock(payload []byte) (common.Hash, common.Hash, uint64, error) {
	var b mockBlock
	if err := rlp.DecodeBytes(payload, &b); err != nil {
		return common.Hash{}, common.Hash{}, 0, err
	}
	return crypto.Keccak256Hash(payload), b.Parent, b.Number, nil
}

func (m *mockExec) ValidateBlock([]byte) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.validateErr
}

func (m *mockExec) ApplyBlock(payload []byte) error {
	var b mockBlock
	if err := rlp.DecodeBytes(payload, &b); err != nil {
		return err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if _, ok := m.blocks[b.Parent]; !ok {
		return errors.New("parent block not found")
	}
	b.payload = payload
	m.blocks[crypto.Keccak256Hash(payload)] = b
	return nil
}

func (m *mockExec) GetBlock(hash common.Hash) ([]byte, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	b, ok := m.blocks[hash]
	if !ok || b.payload == nil {
		return nil, errors.New("block not found")
	}
	return b.payload, nil
}

// chain returns the block hashes from the given block back to genesis, by number.
func (m *mockExec) chain(t *testing.T, head common.Hash) map[uint64]common.Hash {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := map[uint64]common.Hash{}
	for h := head; h != m.genesis; {
		b, ok := m.blocks[h]
		require.True(t, ok, "block %s is missing from the execution layer", h)
		out[b.Number] = h
		h = b.Parent
	}
	return out
}

type memStore struct {
	mu   sync.Mutex
	data map[string][]byte
}

func (s *memStore) ReadAlpenglow(key string) []byte {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.data[key]
}

func (s *memStore) WriteAlpenglow(key string, value []byte) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.data[key] = value
	return nil
}

func (s *memStore) DeleteAlpenglow(key string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.data, key)
	return nil
}

// memNet connects engines in a full mesh and delivers messages asynchronously.
type memNet struct {
	mu      sync.Mutex
	engines map[string]*Engine
	dropped []string // peers a node asked to disconnect, and why
}

type memPort struct {
	net *memNet
	id  string
}

func (p *memPort) others(except string) map[string]*Engine {
	p.net.mu.Lock()
	defer p.net.mu.Unlock()
	out := map[string]*Engine{}
	for id, e := range p.net.engines {
		if id != p.id && id != except {
			out[id] = e
		}
	}
	return out
}

func (p *memPort) Broadcast(msg Message, except string) {
	for _, e := range p.others(except) {
		go e.Deliver(p.id, msg)
	}
}

func (p *memPort) Send(peer string, msg Message) {
	if e := p.others("")[peer]; e != nil {
		go e.Deliver(p.id, msg)
	}
}

func (p *memPort) Disconnect(peer string, reason error) {
	p.net.mu.Lock()
	defer p.net.mu.Unlock()
	p.net.dropped = append(p.net.dropped, fmt.Sprintf("%s dropped %s: %v", p.id, peer, reason))
}

func (p *memPort) Peers() []string {
	var ids []string
	for id := range p.others("") {
		ids = append(ids, id)
	}
	return ids
}

type testNode struct {
	id     string
	key    *SecretKey
	exec   *mockExec
	store  *memStore
	engine *Engine
}

type cluster struct {
	t     *testing.T
	vs    *ValidatorSet
	keys  []*SecretKey
	net   *memNet
	nodes []*testNode
}

func newCluster(t *testing.T, validators int) *cluster {
	stakes := make([]uint64, validators)
	for i := range stakes {
		stakes[i] = 1
	}
	vs, keys := newTestValidators(t, stakes...)
	c := &cluster{t: t, vs: vs, keys: keys, net: &memNet{engines: map[string]*Engine{}}}
	t.Cleanup(func() {
		for _, n := range c.nodes {
			c.stop(n)
		}
		// Honest nodes never send each other anything provably wrong.
		c.net.mu.Lock()
		defer c.net.mu.Unlock()
		require.Empty(t, c.net.dropped)
	})
	return c
}

// add creates a node and connects it. A nil key makes it an observer.
func (c *cluster) add(id string, key *SecretKey) *testNode {
	n := &testNode{id: id, key: key, exec: newMockExec(id[len(id)-1]), store: &memStore{data: map[string][]byte{}}}
	c.nodes = append(c.nodes, n)
	c.start(n)
	return n
}

func (c *cluster) validator(i int) *testNode { return c.add(fmt.Sprintf("validator-%d", i), c.keys[i]) }

func (c *cluster) start(n *testNode) {
	cfg := Config{BlockTime: 20 * time.Millisecond, Timeout: 200 * time.Millisecond, Standstill: time.Second}
	engine, err := NewEngine(cfg, c.vs, n.key, n.exec, n.store, tmlog.NewNopLogger())
	require.NoError(c.t, err)
	engine.SetNetwork(&memPort{net: c.net, id: n.id})
	require.NoError(c.t, engine.Start())
	n.engine = engine

	c.net.mu.Lock()
	peers := make(map[string]*Engine, len(c.net.engines))
	for id, e := range c.net.engines {
		peers[id] = e
	}
	c.net.engines[n.id] = engine
	c.net.mu.Unlock()
	for id, e := range peers {
		e.PeerAdded(n.id)
		engine.PeerAdded(id)
	}
}

func (c *cluster) stop(n *testNode) {
	if n.engine == nil {
		return
	}
	c.net.mu.Lock()
	delete(c.net.engines, n.id)
	c.net.mu.Unlock()
	n.engine.Stop()
	n.engine = nil
}

// waitFinalized waits until every given node has finalized a block at or above number.
func (c *cluster) waitFinalized(number uint64, nodes ...*testNode) {
	c.t.Helper()
	require.Eventually(c.t, func() bool {
		for _, n := range nodes {
			if n.engine.Finalized().Number < number {
				return false
			}
		}
		return true
	}, 30*time.Second, 10*time.Millisecond, "nodes did not finalize block %d", number)
}

// requireSameChain checks that the finalized chains of the nodes agree
// wherever they overlap, and that they all descend from genesis.
func (c *cluster) requireSameChain(nodes ...*testNode) {
	c.t.Helper()
	reference := map[uint64]common.Hash{}
	for _, n := range nodes {
		for number, hash := range n.exec.chain(c.t, n.engine.Finalized().Hash) {
			if known, ok := reference[number]; ok {
				require.Equal(c.t, known, hash, "%s finalized a different block %d", n.id, number)
			}
			reference[number] = hash
		}
	}
}

func TestEngineFinalizesBlocks(t *testing.T) {
	c := newCluster(t, 4)
	nodes := []*testNode{c.validator(0), c.validator(1), c.validator(2), c.validator(3)}

	c.waitFinalized(20, nodes...)
	c.requireSameChain(nodes...)

	root := nodes[0].engine.Finalized()
	require.NotEmpty(t, root.Proof)
	require.Greater(t, root.Slot, uint64(0))
}

func TestEngineToleratesOfflineValidator(t *testing.T) {
	// One of four validators never starts. The other three hold 75% of the
	// stake: not enough for one-round finality, enough for two rounds, and
	// enough to skip the windows the offline validator should have led.
	c := newCluster(t, 4)
	nodes := []*testNode{c.validator(0), c.validator(1), c.validator(2)}

	c.waitFinalized(12, nodes...)
	c.requireSameChain(nodes...)

	root := nodes[0].engine.Finalized()
	require.Len(t, root.Proof, 2, "finalized by a notarization and a finalization certificate")
	require.Greater(t, root.Slot, root.Number, "the offline validator's slots were skipped")
}

func TestEngineObserverCatchesUp(t *testing.T) {
	c := newCluster(t, 4)
	validators := []*testNode{c.validator(0), c.validator(1), c.validator(2), c.validator(3)}
	c.waitFinalized(15, validators...)

	// The observer starts from genesis, learns of the latest finalization
	// from its peers and fetches the blocks it is missing.
	observer := c.add("observer-9", nil)
	target := validators[0].engine.Finalized().Number + 10
	c.waitFinalized(target, append(validators, observer)...)
	c.requireSameChain(append(validators, observer)...)
}

func TestEngineValidatorRestart(t *testing.T) {
	c := newCluster(t, 4)
	nodes := []*testNode{c.validator(0), c.validator(1), c.validator(2), c.validator(3)}
	c.waitFinalized(8, nodes...)

	restarted := nodes[0]
	c.stop(restarted)
	voted := restarted.store.ReadAlpenglow(storeKeyVoted)
	require.Len(t, voted, 8, "the node recorded the slots it voted in")

	// The network moves on without it.
	c.waitFinalized(nodes[1].engine.Finalized().Number+8, nodes[1:]...)

	// It comes back with its stored state, catches up and takes part again.
	c.start(restarted)
	votedUpTo := make(chan uint64, 1)
	restarted.engine.post(func() { votedUpTo <- restarted.engine.votedUpTo })
	require.GreaterOrEqual(t, <-votedUpTo, binary.BigEndian.Uint64(voted))
	require.NotZero(t, restarted.engine.Finalized().Slot, "resumed from the stored finalized block")
	c.waitFinalized(nodes[1].engine.Finalized().Number+12, nodes...)
	c.requireSameChain(nodes...)
}

// TestEngineFullRestart stops every validator and starts them again, several
// times and not all at the same instant. Each time the validators come back
// knowing only what they stored: the chain has to pick up where it stopped.
func TestEngineFullRestart(t *testing.T) {
	c := newCluster(t, 4)
	nodes := []*testNode{c.validator(0), c.validator(1), c.validator(2), c.validator(3)}
	c.waitFinalized(6, nodes...)

	for round := 0; round < 4; round++ {
		// Two validators stop first; the other two keep voting for a moment
		// without being able to finalize anything.
		c.stop(nodes[0])
		c.stop(nodes[1])
		time.Sleep(time.Duration(round) * 150 * time.Millisecond)
		c.stop(nodes[2])
		c.stop(nodes[3])

		var before uint64
		for _, n := range nodes {
			c.start(n)
			if number := n.engine.Finalized().Number; number > before {
				before = number
			}
		}
		c.waitFinalized(before+8, nodes...)
		c.requireSameChain(nodes...)
	}
}

// bareEngine is an engine that is not started: the test drives it directly,
// one call at a time, as its loop would.
type bareEngine struct {
	*Engine
	exec *mockExec
	net  *memNet
	keys []*SecretKey
}

func newBareEngine(t *testing.T) *bareEngine {
	vs, keys := newTestValidators(t, 1, 1, 1, 1)
	exec := newMockExec(0)
	engine, err := NewEngine(DefaultConfig(), vs, keys[0], exec, &memStore{data: map[string][]byte{}}, tmlog.NewNopLogger())
	require.NoError(t, err)
	net := &memNet{engines: map[string]*Engine{}}
	engine.SetNetwork(&memPort{net: net, id: "self"})
	return &bareEngine{Engine: engine, exec: exec, net: net, keys: keys}
}

// build makes a block on parent and stores it in the engine as proposed in
// slot. The parent need not have been executed.
func (b *bareEngine) build(t *testing.T, slot uint64, parent common.Hash) common.Hash {
	number := uint64(1)
	if p := b.blocks[parent]; p != nil {
		number = p.number + 1
	}
	payload, err := rlp.EncodeToBytes(&mockBlock{Parent: parent, Number: number, Salt: []byte{byte(slot)}})
	require.NoError(t, err)
	hash, _, _, err := b.exec.DecodeBlock(payload)
	require.NoError(t, err)
	b.storeBlock(hash, parent, number, slot, payload)
	return hash
}

// vote makes a validator's vote for this engine's chain.
func (b *bareEngine) vote(validator int, typ VoteType, slot uint64) *Vote {
	return &Vote{
		Type: typ, Slot: slot, Validator: uint16(validator),
		Signature: b.keys[validator].Sign(signBytes(b.chain, byte(typ), slot, common.Hash{})),
	}
}

func TestEngineRetriesABlockItCannotJudgeYet(t *testing.T) {
	e := newBareEngine(t)
	hash := e.build(t, 1, e.chain)
	info := BlockInfo{Slot: 1, Hash: hash, Parent: e.chain}

	// The node has not synced the L1 data the block refers to: it does not
	// vote, and it does not write the block off either.
	e.exec.validateErr = fmt.Errorf("%w: L1 message 7 is not synced yet", ErrNotReady)
	require.False(t, e.PrepareBlock(info))
	require.False(t, e.exec.HasBlock(hash), "not executed before it is validated")

	e.exec.validateErr = nil
	require.True(t, e.PrepareBlock(info))
	require.True(t, e.exec.HasBlock(hash))

	// A block that is plainly invalid is not looked at again.
	bad := e.build(t, 2, hash)
	e.exec.validateErr = errors.New("unknown L1 message")
	require.False(t, e.PrepareBlock(BlockInfo{Slot: 2, Hash: bad, Parent: hash}))
	e.exec.validateErr = nil
	require.False(t, e.PrepareBlock(BlockInfo{Slot: 2, Hash: bad, Parent: hash}))
	require.False(t, e.exec.HasBlock(bad))
}

func TestEngineDropsPeersThatSendInvalidMessages(t *testing.T) {
	e := newBareEngine(t)
	dropped := func() int {
		e.net.mu.Lock()
		defer e.net.mu.Unlock()
		return len(e.net.dropped)
	}

	// A vote signed by someone other than the validator it names.
	forged := e.vote(1, VoteSkip, 1)
	forged.Validator = 2
	e.handle("peer", forged)
	require.Equal(t, 1, dropped())

	// A proposal that the slot's leader did not sign.
	payload, err := e.exec.BuildBlock(e.chain)
	require.NoError(t, err)
	hash, _, _, err := e.exec.DecodeBlock(payload)
	require.NoError(t, err)
	leader := e.vs.Leader(e.chain, 1)
	wrong := e.keys[(leader+1)%len(e.keys)]
	e.handle("peer", &Proposal{Slot: 1, Payload: payload, Signature: wrong.Sign(signBytes(e.chain, kindProposal, 1, hash))})
	require.Equal(t, 2, dropped())
	require.Empty(t, e.blocks, "the block is not stored")

	// A certificate without the stake it claims.
	e.handle("peer", &Certificate{Type: CertSkip, Slot: 1, Signers: newBitmap(4), Fallback: newBitmap(4), Signature: forged.Signature})
	require.Equal(t, 3, dropped())

	// Valid messages, and ones that are merely stale or too far ahead, drop nobody.
	e.handle("peer", e.vote(1, VoteSkip, 1))
	require.Len(t, e.pool.slots[1].voters, 1, "the valid vote is counted")
	e.handle("peer", e.vote(1, VoteSkip, MaxSlotLookahead+1))
	e.handle("peer", &Proposal{Slot: 1 + proposalLookahead, Payload: []byte("not even a block"), Signature: nil})
	require.Equal(t, 3, dropped())
}

func TestEngineForgetsBlocksOfFinalizedSlots(t *testing.T) {
	e := newBareEngine(t)
	a := e.build(t, 1, e.chain)
	b := e.build(t, 2, a)

	// A block whose claimed height is absurd: it can never be executed, and
	// its height says nothing about when it may be dropped. Its slot does.
	junk, err := rlp.EncodeToBytes(&mockBlock{Parent: a, Number: 1 << 60, Salt: []byte("junk")})
	require.NoError(t, err)
	junkHash, _, number, err := e.exec.DecodeBlock(junk)
	require.NoError(t, err)
	e.storeBlock(junkHash, a, number, 2, junk)
	later := e.build(t, 3, b)

	e.pendingFinal = &Event{Kind: EvFinalized, Slot: 2, Hash: b}
	e.advanceFinal()

	require.Equal(t, uint64(2), e.Finalized().Slot)
	require.Equal(t, b, e.Finalized().Hash)
	require.True(t, e.exec.HasBlock(a), "ancestors of the finalized block are executed with it")
	require.NotContains(t, e.blocks, junkHash)
	require.NotContains(t, e.blocks, a)
	require.Contains(t, e.blocks, later, "blocks of open slots are kept")
}

// A network of one validator is the simplest development setup: its own vote
// is every certificate.
func TestEngineSingleValidator(t *testing.T) {
	c := newCluster(t, 1)
	node := c.validator(0)
	c.waitFinalized(10, node)
	require.Equal(t, node.engine.Finalized().Slot, node.engine.Finalized().Number, "no slot is skipped")

	// It also comes back from a restart on its own.
	c.stop(node)
	c.start(node)
	c.waitFinalized(node.engine.Finalized().Number+10, node)
}
