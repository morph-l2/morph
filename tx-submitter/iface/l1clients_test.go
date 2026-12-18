package iface

import (
	"context"
	"errors"
	"math/big"
	"testing"
	"time"

	"morph-l2/tx-submitter/utils"

	"github.com/morph-l2/go-ethereum"
	"github.com/morph-l2/go-ethereum/common"
	"github.com/morph-l2/go-ethereum/core/types"
	"github.com/morph-l2/go-ethereum/rpc"
	"github.com/stretchr/testify/require"
)

type fakeL1 struct {
	L1Client
	receipt *types.Receipt
	err     error
	calls   int
}

func (f *fakeL1) SendTransaction(context.Context, *types.Transaction) error {
	f.calls++
	return f.err
}

// fakeRPCErr mimics the JSON-RPC error returned by ethclient for a node rejection.
type fakeRPCErr struct{ msg string }

func (e *fakeRPCErr) Error() string  { return e.msg }
func (e *fakeRPCErr) ErrorCode() int { return -32000 }

func TestL1ClientsSendTransaction(t *testing.T) {
	netErr := errors.New("dial tcp 127.0.0.1:8545: connect: connection refused")
	nonceLow := &fakeRPCErr{"nonce too low: address 0xabc, tx: 5 state: 7"}
	known := &fakeRPCErr{"already known"}
	underpriced := &fakeRPCErr{"replacement transaction underpriced"}
	poolFull := &fakeRPCErr{"txpool is full"}

	send := func(clients ...*fakeL1) error {
		list := make([]L1Client, len(clients))
		for i, cl := range clients {
			list[i] = cl
		}
		c, err := NewL1Clients(list)
		require.NoError(t, err)
		return c.SendTransaction(context.Background(), nil)
	}

	// nonce too low is returned as-is and stops failover
	backup := &fakeL1{err: netErr}
	err := send(&fakeL1{err: nonceLow}, backup)
	require.Equal(t, nonceLow, err)
	require.Equal(t, 0, backup.calls)

	// already known counts as success
	backup = &fakeL1{err: netErr}
	require.NoError(t, send(&fakeL1{err: known}, backup))
	require.Equal(t, 0, backup.calls)
	require.NoError(t, send(&fakeL1{err: netErr}, &fakeL1{err: known}))

	// node-local rejections still fail over
	require.NoError(t, send(&fakeL1{err: underpriced}, &fakeL1{}))
	require.NoError(t, send(&fakeL1{err: poolFull}, &fakeL1{}))

	// a rejection is not masked by a later transport error
	require.Equal(t, underpriced, send(&fakeL1{err: underpriced}, &fakeL1{err: netErr}))
	require.Equal(t, poolFull, send(&fakeL1{err: netErr}, &fakeL1{err: poolFull}, &fakeL1{err: netErr}))

	// all transport errors: last one returned
	other := errors.New("i/o timeout")
	require.Equal(t, other, send(&fakeL1{err: netErr}, &fakeL1{err: other}))
}

func (f *fakeL1) TransactionReceipt(context.Context, common.Hash) (*types.Receipt, error) {
	f.calls++
	return f.receipt, f.err
}

func TestL1ClientsFailover(t *testing.T) {
	want := &types.Receipt{BlockNumber: nil, Status: 1}
	bad := &fakeL1{err: errors.New("rpc down")}
	empty := &fakeL1{err: ethereum.NotFound}
	nilRes := &fakeL1{}
	good := &fakeL1{receipt: want}

	c, err := NewL1Clients([]L1Client{bad, empty, nilRes, good})
	require.NoError(t, err)
	got, err := c.TransactionReceipt(context.Background(), common.Hash{})
	require.NoError(t, err)
	require.Equal(t, want, got)
	require.Equal(t, 1, bad.calls)
	require.Equal(t, 1, empty.calls)
	require.Equal(t, 1, nilRes.calls)

	// all NotFound -> NotFound preserved
	c, _ = NewL1Clients([]L1Client{&fakeL1{err: ethereum.NotFound}, &fakeL1{err: ethereum.NotFound}})
	_, err = c.TransactionReceipt(context.Background(), common.Hash{})
	require.ErrorIs(t, err, ethereum.NotFound)

	_, err = NewL1Clients(nil)
	require.Error(t, err)
}

func (f *fakeL1) TransactionByHash(context.Context, common.Hash) (*types.Transaction, bool, error) {
	f.calls++
	return nil, false, f.err
}

func (f *fakeL1) EstimateGas(context.Context, ethereum.CallMsg) (uint64, error) {
	f.calls++
	if f.err != nil {
		return 0, f.err
	}
	return 21000, nil
}

func (f *fakeL1) CallContract(context.Context, ethereum.CallMsg, *big.Int) ([]byte, error) {
	f.calls++
	return nil, f.err
}

// A later client's transport error must not mask an earlier node verdict.
func TestL1ClientsPreferVerdict(t *testing.T) {
	netErr := errors.New("dial tcp 127.0.0.1:8545: connect: connection refused")
	httpErr := rpc.HTTPError{StatusCode: 429, Status: "429 Too Many Requests"}
	revert := &fakeRPCErr{"execution reverted: only active submitter allowed"}
	ctx := context.Background()

	mk := func(clients ...*fakeL1) *L1Clients {
		list := make([]L1Client, len(clients))
		for i, cl := range clients {
			list[i] = cl
		}
		c, err := NewL1Clients(list)
		require.NoError(t, err)
		return c
	}

	// NotFound wins over a later transport error, in either position.
	_, err := mk(&fakeL1{err: ethereum.NotFound}, &fakeL1{err: netErr}).TransactionReceipt(ctx, common.Hash{})
	require.ErrorIs(t, err, ethereum.NotFound)
	_, err = mk(&fakeL1{err: netErr}, &fakeL1{err: ethereum.NotFound}, &fakeL1{err: httpErr}).TransactionReceipt(ctx, common.Hash{})
	require.ErrorIs(t, err, ethereum.NotFound)
	_, _, err = mk(&fakeL1{}, &fakeL1{err: httpErr}).TransactionByHash(ctx, common.Hash{})
	require.ErrorIs(t, err, ethereum.NotFound)
	// only transport errors: last one returned, not NotFound
	_, err = mk(&fakeL1{err: netErr}, &fakeL1{err: httpErr}).TransactionReceipt(ctx, common.Hash{})
	require.Equal(t, httpErr, err)

	// A revert wins over a later transport error.
	_, err = mk(&fakeL1{err: revert}, &fakeL1{err: netErr}).EstimateGas(ctx, ethereum.CallMsg{})
	require.Equal(t, revert, err)
	_, err = mk(&fakeL1{err: netErr}, &fakeL1{err: revert}, &fakeL1{err: httpErr}).CallContract(ctx, ethereum.CallMsg{}, nil)
	require.Equal(t, revert, err)
	// a later healthy node still succeeds for a call
	_, err = mk(&fakeL1{err: revert}, &fakeL1{}).CallContract(ctx, ethereum.CallMsg{}, nil)
	require.NoError(t, err)
	// HTTP status errors are transport errors, not node verdicts
	_, err = mk(&fakeL1{err: httpErr}, &fakeL1{err: netErr}).EstimateGas(ctx, ethereum.CallMsg{})
	require.Equal(t, netErr, err)
}

// An estimateGas revert is final: a later node's success or an earlier
// non-revert JSON-RPC error must not mask it, or the caller would sign the tx
// (or rough-estimate its gas) although a node simulated it reverting.
func TestL1ClientsEstimateGasRevertFinal(t *testing.T) {
	ctx := context.Background()
	netErr := errors.New("dial tcp 127.0.0.1:8545: connect: connection refused")
	revert := &fakeRPCErr{"execution reverted: batch already committed"}
	failing := &fakeRPCErr{"gas required exceeds allowance (0) or always failing transaction"}
	rateLimit := &fakeRPCErr{"limit exceeded"}
	headerMissing := &fakeRPCErr{"header not found"}

	mk := func(clients ...*fakeL1) *L1Clients {
		list := make([]L1Client, len(clients))
		for i, cl := range clients {
			list[i] = cl
		}
		c, err := NewL1Clients(list)
		require.NoError(t, err)
		return c
	}

	// revert, then a healthy node: the revert is returned, the backup not asked.
	backup := &fakeL1{}
	_, err := mk(&fakeL1{err: revert}, backup).EstimateGas(ctx, ethereum.CallMsg{})
	require.Equal(t, revert, err)
	require.True(t, utils.IsExecutionRevertErr(err))
	require.Equal(t, 0, backup.calls)

	backup = &fakeL1{}
	_, err = mk(&fakeL1{err: failing}, backup).EstimateGas(ctx, ethereum.CallMsg{})
	require.Equal(t, failing, err)
	require.Equal(t, 0, backup.calls)

	// a non-revert JSON-RPC error does not mask a later revert.
	_, err = mk(&fakeL1{err: rateLimit}, &fakeL1{err: revert}).EstimateGas(ctx, ethereum.CallMsg{})
	require.Equal(t, revert, err)
	_, err = mk(&fakeL1{err: netErr}, &fakeL1{err: headerMissing}, &fakeL1{err: revert}).EstimateGas(ctx, ethereum.CallMsg{})
	require.Equal(t, revert, err)

	// non-revert errors still fail over to a healthy node.
	gas, err := mk(&fakeL1{err: rateLimit}, &fakeL1{}).EstimateGas(ctx, ethereum.CallMsg{})
	require.NoError(t, err)
	require.Equal(t, uint64(21000), gas)
	gas, err = mk(&fakeL1{err: netErr}, &fakeL1{}).EstimateGas(ctx, ethereum.CallMsg{})
	require.NoError(t, err)
	require.Equal(t, uint64(21000), gas)

	// without a revert, a JSON-RPC error still wins over a later transport error.
	_, err = mk(&fakeL1{err: rateLimit}, &fakeL1{err: netErr}).EstimateGas(ctx, ethereum.CallMsg{})
	require.Equal(t, rateLimit, err)

	// a revert is a node answer: it does not cool the client down.
	c := mk(&fakeL1{err: revert}, &fakeL1{})
	_, _ = c.EstimateGas(ctx, ethereum.CallMsg{})
	require.Equal(t, []int{0, 1}, c.order())
}

func (f *fakeL1) BlockNumber(context.Context) (uint64, error) {
	f.calls++
	if f.err != nil {
		return 0, f.err
	}
	return 100, nil
}

// fakeClock is a manually advanced clock for cooldown tests.
type fakeClock struct{ t time.Time }

func (c *fakeClock) now() time.Time          { return c.t }
func (c *fakeClock) advance(d time.Duration) { c.t = c.t.Add(d) }

func newCooldownClients(t *testing.T, clients ...*fakeL1) (*L1Clients, *fakeClock) {
	list := make([]L1Client, len(clients))
	for i, cl := range clients {
		list[i] = cl
	}
	c, err := NewL1Clients(list)
	require.NoError(t, err)
	clk := &fakeClock{t: time.Unix(1_700_000_000, 0)}
	c.now = clk.now
	return c, clk
}

// A client failing with a transport error (e.g. hanging until the request
// timeout) is not tried first again until its cooldown ends, so a sequence of
// calls (like the per-block reorg backfill) waits on it only once.
func TestL1ClientsCooldownSkipsFailingClient(t *testing.T) {
	ctx := context.Background()
	bad := &fakeL1{err: errors.New("Post \"http://a\": context deadline exceeded (Client.Timeout exceeded while awaiting headers)")}
	good := &fakeL1{}
	c, clk := newCooldownClients(t, bad, good)

	for i := 0; i < 20; i++ {
		n, err := c.BlockNumber(ctx)
		require.NoError(t, err)
		require.Equal(t, uint64(100), n)
	}
	require.Equal(t, 1, bad.calls, "failing client is tried once, then cooled down")
	require.Equal(t, 20, good.calls)

	// Cooldown ends after 30s: the preferred client is tried first again.
	clk.advance(baseClientCooldown - time.Second)
	_, _ = c.BlockNumber(ctx)
	require.Equal(t, 1, bad.calls)
	clk.advance(2 * time.Second)
	_, _ = c.BlockNumber(ctx)
	require.Equal(t, 2, bad.calls)

	// Second consecutive failure doubles the cooldown.
	clk.advance(2*baseClientCooldown - time.Second)
	_, _ = c.BlockNumber(ctx)
	require.Equal(t, 2, bad.calls)
	clk.advance(2 * time.Second)
	_, _ = c.BlockNumber(ctx)
	require.Equal(t, 3, bad.calls)

	// Once it answers again its failure count is reset.
	bad.err = nil
	clk.advance(maxClientCooldown)
	_, _ = c.BlockNumber(ctx)
	require.Equal(t, 4, bad.calls)
	_, _ = c.BlockNumber(ctx)
	require.Equal(t, 5, bad.calls, "recovered client is preferred again")
	require.Equal(t, clientHealth{}, c.health[0])
}

func TestL1ClientsCooldownCapped(t *testing.T) {
	bad := &fakeL1{err: errors.New("connection refused")}
	c, _ := newCooldownClients(t, bad, &fakeL1{})
	for i := 1; i <= 10; i++ {
		c.mark(context.Background(), 0, bad.err)
		got := c.health[0].downUntil.Sub(c.clock())
		require.LessOrEqual(t, got, maxClientCooldown)
		require.Greater(t, got, time.Duration(0))
	}
	require.Equal(t, maxClientCooldown, c.health[0].downUntil.Sub(c.clock()))
}

// A node answer (NotFound, JSON-RPC error) means the node is reachable, so it
// must not be cooled down: a node missing a receipt is exactly what failover
// to the next client is for.
func TestL1ClientsNodeAnswerNoCooldown(t *testing.T) {
	ctx := context.Background()
	want := &types.Receipt{Status: 1}
	missing := &fakeL1{err: ethereum.NotFound}
	good := &fakeL1{receipt: want}
	c, _ := newCooldownClients(t, missing, good)
	for i := 0; i < 3; i++ {
		got, err := c.TransactionReceipt(ctx, common.Hash{})
		require.NoError(t, err)
		require.Equal(t, want, got)
	}
	require.Equal(t, 3, missing.calls)

	revert := &fakeL1{err: &fakeRPCErr{"execution reverted"}}
	c, _ = newCooldownClients(t, revert, &fakeL1{})
	for i := 0; i < 3; i++ {
		_, err := c.CallContract(ctx, ethereum.CallMsg{}, nil)
		require.NoError(t, err)
	}
	require.Equal(t, 3, revert.calls)

	// "notifications not supported" fails locally on HTTP clients.
	require.False(t, isTransportErr(rpc.ErrNotificationsUnsupported))
}

// With every client cooling down they are all still tried, in configured
// order, and the usual error selection applies.
func TestL1ClientsAllCoolingStillTried(t *testing.T) {
	ctx := context.Background()
	a := &fakeL1{err: errors.New("a down")}
	b := &fakeL1{err: errors.New("b down")}
	c, _ := newCooldownClients(t, a, b)

	_, err := c.BlockNumber(ctx)
	require.EqualError(t, err, "b down")
	_, err = c.BlockNumber(ctx)
	require.EqualError(t, err, "b down")
	require.Equal(t, 2, a.calls)
	require.Equal(t, 2, b.calls)

	// a recovers while still in cooldown: it is still reached and clears it,
	// which puts it back in front of b (still cooling down).
	a.err = nil
	_, err = c.BlockNumber(ctx)
	require.NoError(t, err)
	require.Equal(t, clientHealth{}, c.health[0])
	require.Equal(t, []int{0, 1}, c.order())
	require.Equal(t, 2, b.calls)
}

// A failure caused by the caller's own context says nothing about the node.
func TestL1ClientsCallerCancelNoCooldown(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	a := &fakeL1{err: context.Canceled}
	b := &fakeL1{err: context.Canceled}
	c, _ := newCooldownClients(t, a, b)
	_, err := c.BlockNumber(ctx)
	require.ErrorIs(t, err, context.Canceled)
	require.Equal(t, []int{0, 1}, c.order())
	require.Equal(t, clientHealth{}, c.health[0])
}

// SendTransaction uses the same cooldown ordering.
func TestL1ClientsSendTransactionCooldown(t *testing.T) {
	ctx := context.Background()
	bad := &fakeL1{err: errors.New("i/o timeout")}
	good := &fakeL1{}
	c, _ := newCooldownClients(t, bad, good)
	for i := 0; i < 3; i++ {
		require.NoError(t, c.SendTransaction(ctx, nil))
	}
	require.Equal(t, 1, bad.calls)
	require.Equal(t, 3, good.calls)

	// A rejection keeps the node preferred.
	rej := &fakeL1{err: &fakeRPCErr{"replacement transaction underpriced"}}
	c, _ = newCooldownClients(t, rej, &fakeL1{})
	for i := 0; i < 3; i++ {
		require.NoError(t, c.SendTransaction(ctx, nil))
	}
	require.Equal(t, 3, rej.calls)
}
