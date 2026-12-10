package iface

import (
	"context"
	"errors"
	"math/big"
	"testing"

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
	// a later healthy node still succeeds
	gas, err := mk(&fakeL1{err: revert}, &fakeL1{}).EstimateGas(ctx, ethereum.CallMsg{})
	require.NoError(t, err)
	require.Equal(t, uint64(21000), gas)
	// HTTP status errors are transport errors, not node verdicts
	_, err = mk(&fakeL1{err: httpErr}, &fakeL1{err: netErr}).EstimateGas(ctx, ethereum.CallMsg{})
	require.Equal(t, netErr, err)
}
