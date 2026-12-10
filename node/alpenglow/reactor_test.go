package alpenglow

import (
	"fmt"
	"net"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	tmconfig "github.com/tendermint/tendermint/config"
	"github.com/tendermint/tendermint/crypto/ed25519"
	tmlog "github.com/tendermint/tendermint/libs/log"
	"github.com/tendermint/tendermint/p2p"
)

func freePort(t *testing.T) int {
	l, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	defer l.Close()
	return l.Addr().(*net.TCPAddr).Port
}

// TestReactorOverTCP runs four validators that talk through real p2p
// switches, the way the node wires them, instead of the in-memory network.
func TestReactorOverTCP(t *testing.T) {
	const n = 4
	vs, keys := newTestValidators(t, 1, 1, 1, 1)

	nodeKeys := make([]*p2p.NodeKey, n)
	addrs := make([]string, n)
	ports := make([]int, n)
	for i := range nodeKeys {
		nodeKeys[i] = &p2p.NodeKey{PrivKey: ed25519.GenPrivKey()}
		ports[i] = freePort(t)
		addrs[i] = fmt.Sprintf("%s@127.0.0.1:%d", nodeKeys[i].ID(), ports[i])
	}

	engines := make([]*Engine, n)
	for i := 0; i < n; i++ {
		cfg := tmconfig.DefaultConfig()
		cfg.SetRoot(t.TempDir())
		cfg.Moniker = fmt.Sprintf("node-%d", i)
		cfg.P2P.ListenAddress = fmt.Sprintf("tcp://127.0.0.1:%d", ports[i])
		cfg.P2P.AllowDuplicateIP = true
		cfg.P2P.AddrBookStrict = false
		var peers []string
		for j, addr := range addrs {
			if j != i {
				peers = append(peers, addr)
			}
		}
		cfg.P2P.PersistentPeers = strings.Join(peers, ",")

		engine, err := NewEngine(
			Config{BlockTime: 50 * time.Millisecond, Timeout: 500 * time.Millisecond, Standstill: 2 * time.Second},
			vs, keys[i], newMockExec(byte(i)), &memStore{data: map[string][]byte{}}, tmlog.NewNopLogger())
		require.NoError(t, err)
		reactor := NewReactor(engine)
		p2pNode, err := NewP2P(cfg, nodeKeys[i], "alpenglow-test", reactor, tmlog.NewNopLogger())
		require.NoError(t, err)
		engine.SetNetwork(reactor)
		require.NoError(t, engine.Start())
		require.NoError(t, p2pNode.Start())
		t.Cleanup(func() {
			require.NoError(t, p2pNode.Stop())
			engine.Stop()
		})
		engines[i] = engine
	}

	require.Eventually(t, func() bool {
		for _, e := range engines {
			if e.Finalized().Number < 8 {
				return false
			}
		}
		return true
	}, 60*time.Second, 50*time.Millisecond, "validators did not finalize blocks over p2p")

	// Every node finalized the same chain: compare the lowest finalized block they all have.
	lowest := engines[0].Finalized()
	for _, e := range engines[1:] {
		if root := e.Finalized(); root.Number < lowest.Number {
			lowest = root
		}
	}
	for i, e := range engines {
		exec := e.exec.(*mockExec)
		chain := exec.chain(t, e.Finalized().Hash)
		require.Equal(t, lowest.Hash, chain[lowest.Number], "node %d finalized a different block %d", i, lowest.Number)
	}
}

func TestMessageEncoding(t *testing.T) {
	msgs := []Message{
		&Proposal{Slot: 7, Payload: []byte("payload"), Signature: []byte("sig")},
		&Vote{Type: VoteSkipFallback, Slot: 9, Validator: 1999, Signature: []byte("sig")},
		&Certificate{Type: CertNotarFallback, Slot: 3, BlockHash: blockA, Signers: []byte{0x05}, Fallback: []byte{0x02}, Signature: []byte("sig")},
		&RepairRequest{Hash: blockB, Max: 64},
		&RepairResponse{Payloads: [][]byte{[]byte("one"), []byte("two")}},
	}
	for _, msg := range msgs {
		chID, bz, err := encodeMessage(msg)
		require.NoError(t, err)
		decoded, err := decodeMessage(chID, bz)
		require.NoError(t, err)
		require.Equal(t, msg, decoded)
	}

	_, err := decodeMessage(VoteChannel, []byte{0xff})
	require.Error(t, err)
	_, err = decodeMessage(RepairChannel, nil)
	require.Error(t, err)
	_, err = decodeMessage(RepairChannel, []byte{9})
	require.Error(t, err)
	_, err = decodeMessage(0x01, []byte{0xc0})
	require.Error(t, err)
}
