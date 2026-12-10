package iface

import (
	"context"
	"errors"
	"testing"

	"github.com/morph-l2/go-ethereum"
	"github.com/morph-l2/go-ethereum/common"
	"github.com/morph-l2/go-ethereum/core/types"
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
