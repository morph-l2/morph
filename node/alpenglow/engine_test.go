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
	mu      sync.Mutex
	id      byte
	built   uint64
	genesis common.Hash
	blocks  map[common.Hash]mockBlock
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

func (m *mockExec) ValidateBlock([]byte) error { return nil }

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

// memNet connects engines in a full mesh and delivers messages asynchronously.
type memNet struct {
	mu      sync.Mutex
	engines map[string]*Engine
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
	sealed := restarted.store.ReadAlpenglow(storeKeyHighWater)
	require.Len(t, sealed, 8, "the node recorded the slots it acted in")

	// The network moves on without it.
	c.waitFinalized(nodes[1].engine.Finalized().Number+8, nodes[1:]...)

	// It comes back with its stored state, abstains in the slots it may have
	// voted in before, catches up and takes part again.
	c.start(restarted)
	highWater := make(chan uint64, 1)
	restarted.engine.post(func() { highWater <- restarted.engine.highWater })
	require.GreaterOrEqual(t, <-highWater, binary.BigEndian.Uint64(sealed), "restored the slots it must abstain in")
	require.NotZero(t, restarted.engine.Finalized().Slot, "resumed from the stored finalized block")
	c.waitFinalized(nodes[1].engine.Finalized().Number+12, nodes...)
	c.requireSameChain(nodes...)
}
