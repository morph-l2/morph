package hotstuff

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/morph-l2/go-ethereum/common"
	"github.com/morph-l2/go-ethereum/rlp"
	"github.com/stretchr/testify/require"
	tmlog "github.com/tendermint/tendermint/libs/log"
)

// A hidden QC disclosed after TC(1) updates the best parent for a future
// leader. It must not create a *new lock* on a replica that left view 1.
func TestLateProofDoesNotLockButSecondVoteDoes(t *testing.T) {
	vs, keys := committee(t)
	for _, late := range []bool{true, false} {
		exec := fakeExec{}
		e, err := NewEngine(DefaultConfig(), vs, keys[3], exec, t.TempDir(), tmlog.NewNopLogger())
		require.NoError(t, err)
		e.send = func(any) {}
		defer e.closeStore()
		now := time.Now()
		e.reset(now)
		cert := func(b statement) *certificate {
			c := &certificate{Block: b}
			for i := 0; i < 3; i++ {
				c.Signatures = append(c.Signatures, keys[i].sign(e.state.Domain, b, i))
			}
			return c
		}
		tc := cert(statement{Kind: timeout, View: 1})
		hidden := cert(statement{prepare, 1, 1, common.Hash{7}})
		if late {
			e.receive(tc, now)
		}
		e.receive(hidden, now)
		require.Equal(t, !late, e.state.Commit.Block.View == 1)
		raw, err := exec.BuildBlock(e.genesis.Hash)
		require.NoError(t, err)
		hash, _, _, _ := exec.DecodeBlock(raw)
		b := statement{propose, 2, 1, hash}
		p := &proposal{ballot{b, keys[1].sign(e.state.Domain, b, 1)}, certificate{Block: e.genesis}, *tc, raw}
		e.receive(p, now)
		require.Equal(t, late, e.state.Prepare.Block.View == 2)
	}
}

func TestMissingSigningStoreRefused(t *testing.T) {
	vs, k := committee(t)
	home := t.TempDir()
	start := func() error {
		e, err := NewEngine(DefaultConfig(), vs, k[0], fakeExec{}, home, tmlog.NewNopLogger())
		if err == nil {
			e.closeStore()
		}
		return err
	}
	require.NoError(t, start())
	require.NoError(t, os.Rename(filepath.Join(home, "hotstuff"), filepath.Join(home, "unmounted")))
	require.Error(t, start())
}

func TestBoundRepairDecode(t *testing.T) {
	data := make([][]byte, 33)
	for i := range data {
		data[i] = []byte{1}
	}
	raw, err := rlp.EncodeToBytes(response{data})
	require.NoError(t, err)
	var out response
	require.Error(t, rlp.DecodeBytes(raw, &out))
}
