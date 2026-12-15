package hotstuff

import (
	"errors"
	"testing"
	"time"

	"github.com/morph-l2/go-ethereum/common"
	"github.com/morph-l2/go-ethereum/crypto"
	"github.com/morph-l2/go-ethereum/rlp"
	"github.com/stretchr/testify/require"
	tmlog "github.com/tendermint/tendermint/libs/log"
)

func committee(t *testing.T) (*ValidatorSet, []*SecretKey) {
	v := &ValidatorSet{}
	keys := make([]*SecretKey, 4)
	for i := range keys {
		k, err := GenerateKey()
		require.NoError(t, err)
		keys[i] = k
		v.keys = append(v.keys, k.PublicKey())
	}
	return v, keys
}

func TestProofBindsCommitteePhaseAndBlock(t *testing.T) {
	v, k := committee(t)
	d := v.domain(common.Hash{1})
	b := statement{prepare, 2, 1, common.Hash{2}}
	c := certificate{Block: b}
	for i := 0; i < 3; i++ {
		c.Signatures = append(c.Signatures, k[i].sign(d, b, i))
	}
	require.True(t, v.verify(d, c))
	require.False(t, v.verify(v.domain(common.Hash{3}), c))
	for _, change := range []func(*certificate){func(x *certificate) { x.Block.Kind = commit }, func(x *certificate) { x.Block.Hash[0]++ }, func(x *certificate) { x.Block.View++ }, func(x *certificate) { x.Signatures = x.Signatures[:2] }, func(x *certificate) { x.Signatures[2] = x.Signatures[1] }} {
		x := c
		x.Signatures = append([]signature(nil), c.Signatures...)
		change(&x)
		require.False(t, v.verify(d, x))
	}
}

type fakeExec map[common.Hash][]byte
type testBlock struct {
	Parent common.Hash
	Height uint64
	Nonce  uint64
}

func (f fakeExec) GenesisHash() (common.Hash, error) { return common.Hash{1}, nil }

func (f fakeExec) HasBlock(h common.Hash) bool { return h == (common.Hash{1}) || f[h] != nil }

func (f fakeExec) BuildBlock(p common.Hash) ([]byte, error) {
	if !f.HasBlock(p) {
		return nil, errors.New("no parent")
	}
	var prev testBlock
	if f[p] != nil {
		if err := rlp.DecodeBytes(f[p], &prev); err != nil {
			return nil, err
		}
	}
	return rlp.EncodeToBytes(testBlock{p, prev.Height + 1, 0})
}

func (f fakeExec) DecodeBlock(raw []byte) (common.Hash, common.Hash, uint64, error) {
	var b testBlock
	err := rlp.DecodeBytes(raw, &b)
	return crypto.Keccak256Hash(raw), b.Parent, b.Height, err
}

func (f fakeExec) ValidateBlock(raw []byte) error { return nil }

func (f fakeExec) ApplyBlock(raw []byte) error {
	h, p, _, err := f.DecodeBlock(raw)
	if err != nil || !f.HasBlock(p) {
		return errors.New("invalid")
	}
	f[h] = raw
	return nil
}

func (f fakeExec) GetBlock(h common.Hash) ([]byte, error) { return f[h], nil }

// Drive the same engine as the reactor with deterministic delivery. In a
// partition the two halves retain their own execution layers and votes.
func TestPipelineQuorumFailoverAndRestart(t *testing.T) {
	vs, keys := committee(t)
	var nodes [4]*Engine
	var homes [4]string
	var execs [4]fakeExec
	type envelope struct {
		from int
		msg  any
	}
	var queue []envelope
	start := func(i int) {
		e, err := NewEngine(Config{BlockTime: time.Millisecond, Timeout: 100 * time.Millisecond}, vs, keys[i], execs[i], homes[i], tmlog.NewNopLogger())
		require.NoError(t, err)
		nodes[i] = e
		e.send = func(m any) { queue = append(queue, envelope{i, m}) }
	}
	for i := range nodes {
		homes[i] = t.TempDir()
		execs[i] = make(fakeExec)
		start(i)
	}
	defer func() {
		for _, e := range nodes {
			e.closeStore()
		}
	}()
	now := time.Now()
	run := func(rounds int, groups [4]int, hold bool) {
		for j := 0; j < rounds; j++ {
			now = now.Add(5 * time.Millisecond)
			for _, e := range nodes {
				e.step(now)
			}
			msgs := queue
			queue = nil
			for _, m := range msgs {
				if vote, ok := m.msg.(*ballot); ok && hold && vote.Block.Kind == commit {
					continue
				}
				for i, e := range nodes {
					if i != m.from && groups[i] == groups[m.from] {
						if req, ok := m.msg.(*request); ok {
							if resp := e.repair(req); resp != nil {
								nodes[m.from].receive(resp, now)
							}
						} else {
							e.receive(m.msg, now)
						}
					}
				}
			}
		}
	}
	full := [4]int{}
	run(12, full, true)
	require.Greater(t, nodes[0].state.High.Block.Height, uint64(1), "pipeline must advance before commit votes arrive")
	require.Zero(t, nodes[0].state.Final.Block.Height)
	run(16, full, false)
	// Deliveries from the final connected round may already have formed a QC.
	// Apply it before measuring progress in the disconnected network.
	for _, e := range nodes {
		e.step(now)
	}
	root := nodes[0].state.Final.Block
	require.Greater(t, root.Height, uint64(1))
	queue = nil
	run(80, [4]int{0, 0, 1, 1}, false)
	require.Equal(t, root, nodes[0].state.Final.Block, "no quorum with two validators")
	for i, e := range nodes {
		prior := e.state
		e.closeStore()
		start(i)
		require.Equal(t, prior.View, nodes[i].state.View)
		require.Equal(t, prior.High.Block, nodes[i].state.High.Block)
		nodes[i].resend()
	}
	run(135, [4]int{0, 1, 1, 1}, false)
	require.Greater(t, nodes[1].state.Final.Block.Height, root.Height, "majority must pass a missing leader")
	for _, e := range nodes {
		e.resend()
	}
	run(100, full, false)
	for i, e := range nodes {
		require.Greater(t, e.state.Final.Block.Height, root.Height)
		require.True(t, execs[i].HasBlock(root.Hash))
	}
}
