package iface

import (
	"context"
	"errors"
	"fmt"
	"math/big"
	"strings"
	"sync"
	"time"

	"morph-l2/tx-submitter/utils"

	"github.com/morph-l2/go-ethereum"
	"github.com/morph-l2/go-ethereum/common"
	"github.com/morph-l2/go-ethereum/core"
	"github.com/morph-l2/go-ethereum/core/types"
	"github.com/morph-l2/go-ethereum/log"
	"github.com/morph-l2/go-ethereum/rpc"
)

// L1Clients wraps several L1 RPC clients. Every call is tried against the
// clients in order; when a client returns an error (including ethereum.NotFound
// for transaction/receipt lookups) the next client is tried. If all clients
// fail, the error from the last client is returned, except that a node verdict
// wins over later transport errors: ethereum.NotFound for transaction/receipt
// lookups, and a JSON-RPC error (e.g. execution reverted) for EstimateGas and
// CallContract. EstimateGas returns a contract revert at once, and
// SendTransaction has its own error selection, see their docs.
//
// A client whose call fails with a transport error (dial/timeout/HTTP status)
// is put in cooldown and moved behind the healthy clients, so a node that hangs
// until the request timeout is not waited on again by every following call.
// The cooldown doubles on each consecutive transport failure, up to
// maxClientCooldown, and is cleared once the client answers again (a result,
// ethereum.NotFound or a JSON-RPC error all count as an answer). A client in
// cooldown is still tried last, so when every client is cooling down they are
// all tried in the configured order, as without cooldown.
type L1Clients struct {
	Clients []L1Client
	// Names optionally labels Clients (same index) in logs, e.g. the RPC URL.
	Names []string

	mu     sync.Mutex
	health []clientHealth
	now    func() time.Time
}

type clientHealth struct {
	fails     int       // consecutive transport failures
	downUntil time.Time // cooldown end; zero when healthy
}

const (
	baseClientCooldown = 30 * time.Second
	maxClientCooldown  = 5 * time.Minute
)

var _ L1Client = (*L1Clients)(nil)

// NewL1Clients builds a failover L1 client. At least one client is required.
func NewL1Clients(clients []L1Client) (*L1Clients, error) {
	if len(clients) == 0 {
		return nil, errors.New("no L1 clients available")
	}
	return &L1Clients{Clients: clients}, nil
}

// Len returns the number of configured L1 clients.
func (c *L1Clients) Len() int { return len(c.Clients) }

func (c *L1Clients) clock() time.Time {
	if c.now != nil {
		return c.now()
	}
	return time.Now()
}

// healthLocked returns the per-client health slice, sized to Clients.
// Caller must hold c.mu.
func (c *L1Clients) healthLocked() []clientHealth {
	if len(c.health) != len(c.Clients) {
		c.health = make([]clientHealth, len(c.Clients))
	}
	return c.health
}

func (c *L1Clients) name(i int) string {
	if i < len(c.Names) && c.Names[i] != "" {
		return c.Names[i]
	}
	return fmt.Sprintf("#%d", i)
}

// order returns the client indexes to try: clients not in cooldown first, then
// the ones in cooldown, each group in the configured order.
func (c *L1Clients) order() []int {
	c.mu.Lock()
	defer c.mu.Unlock()
	health := c.healthLocked()
	now := c.clock()
	idx := make([]int, 0, len(c.Clients))
	var cooling []int
	for i := range c.Clients {
		if now.Before(health[i].downUntil) {
			cooling = append(cooling, i)
		} else {
			idx = append(idx, i)
		}
	}
	return append(idx, cooling...)
}

// isTransportErr reports whether err means the client did not answer
// (dial/timeout/HTTP status/broken response), as opposed to a node answer:
// success, ethereum.NotFound or a JSON-RPC error. A subscription on an HTTP
// client fails locally without reaching the node, so it is not a transport
// error either.
func isTransportErr(err error) bool {
	return err != nil && !isNotFound(err) && !isRPCReject(err) &&
		!errors.Is(err, rpc.ErrNotificationsUnsupported)
}

// mark records the outcome of a call to client i. A failure caused by the
// caller's own context (cancelled or past its deadline) says nothing about the
// node and is ignored.
func (c *L1Clients) mark(ctx context.Context, i int, err error) {
	transport := isTransportErr(err)
	if transport && ctx.Err() != nil {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	h := &c.healthLocked()[i]
	if !transport {
		if h.fails > 0 {
			log.Info("L1 RPC client recovered, cooldown cleared", "client", c.name(i), "failures", h.fails)
		}
		*h = clientHealth{}
		return
	}
	now := c.clock()
	wasCooling := now.Before(h.downUntil)
	h.fails++
	// 30s, 1m, 2m, 4m, then capped at 5m
	cooldown := min(baseClientCooldown<<min(h.fails-1, 4), maxClientCooldown)
	h.downUntil = now.Add(cooldown)
	// Log on entering cooldown only: while every client is down, each call
	// still reaches the cooling ones and would log on every failure.
	if !wasCooling {
		log.Warn("L1 RPC client failed, moved behind healthy clients",
			"client", c.name(i), "consecutive_failures", h.fails, "cooldown", cooldown, "err", err)
	}
}

// tryAll runs fn on each client in order until one succeeds.
func (c *L1Clients) tryAll(ctx context.Context, fn func(L1Client) error) error {
	return c.tryAllPrefer(ctx, fn, nil)
}

// tryAllPrefer is tryAll, but when every client fails it returns the first
// error matching prefer (if any) instead of the last one, so a node's verdict
// is not masked by a later client's transport error.
func (c *L1Clients) tryAllPrefer(ctx context.Context, fn func(L1Client) error, prefer func(error) bool) error {
	if len(c.Clients) == 0 {
		return errors.New("no L1 clients available")
	}
	var preferErr, lastErr error
	for _, i := range c.order() {
		err := fn(c.Clients[i])
		c.mark(ctx, i, err)
		if err == nil {
			return nil
		}
		if preferErr == nil && prefer != nil && prefer(err) {
			preferErr = err
		}
		lastErr = err
	}
	if preferErr != nil {
		return preferErr
	}
	return lastErr
}

// isNotFound matches the "no such tx/receipt" answer of a healthy node.
func isNotFound(err error) bool { return errors.Is(err, ethereum.NotFound) }

// isRPCReject matches a JSON-RPC error returned by a node (e.g. execution
// reverted), as opposed to transport errors (dial/timeout/HTTP status).
func isRPCReject(err error) bool {
	var rpcErr rpc.Error
	return errors.As(err, &rpcErr)
}

func (c *L1Clients) CodeAt(ctx context.Context, contract common.Address, blockNumber *big.Int) (res []byte, err error) {
	err = c.tryAll(ctx, func(cl L1Client) (e error) { res, e = cl.CodeAt(ctx, contract, blockNumber); return })
	return
}

func (c *L1Clients) CallContract(ctx context.Context, call ethereum.CallMsg, blockNumber *big.Int) (res []byte, err error) {
	err = c.tryAllPrefer(ctx, func(cl L1Client) (e error) { res, e = cl.CallContract(ctx, call, blockNumber); return }, isRPCReject)
	return
}

func (c *L1Clients) PendingCodeAt(ctx context.Context, account common.Address) (res []byte, err error) {
	err = c.tryAll(ctx, func(cl L1Client) (e error) { res, e = cl.PendingCodeAt(ctx, account); return })
	return
}

func (c *L1Clients) PendingNonceAt(ctx context.Context, account common.Address) (res uint64, err error) {
	err = c.tryAll(ctx, func(cl L1Client) (e error) { res, e = cl.PendingNonceAt(ctx, account); return })
	return
}

func (c *L1Clients) SuggestGasPrice(ctx context.Context) (res *big.Int, err error) {
	err = c.tryAll(ctx, func(cl L1Client) (e error) { res, e = cl.SuggestGasPrice(ctx); return })
	return
}

func (c *L1Clients) SuggestGasTipCap(ctx context.Context) (res *big.Int, err error) {
	err = c.tryAll(ctx, func(cl L1Client) (e error) { res, e = cl.SuggestGasTipCap(ctx); return })
	return
}

// EstimateGas is tried like CallContract, except that a contract revert is a
// final answer: it is returned at once, without asking the other clients, as
// with a single node. Otherwise a lagging node's successful estimate, or an
// earlier non-revert JSON-RPC error (rate limit, header not found), would
// mask it and the caller would sign the tx, or fall back to a rough gas
// estimate, for a call a node has simulated reverting. Any other error still
// fails over.
func (c *L1Clients) EstimateGas(ctx context.Context, call ethereum.CallMsg) (res uint64, err error) {
	if len(c.Clients) == 0 {
		return 0, errors.New("no L1 clients available")
	}
	var rejectErr, lastErr error
	for _, i := range c.order() {
		res, err = c.Clients[i].EstimateGas(ctx, call)
		c.mark(ctx, i, err)
		if err == nil {
			return res, nil
		}
		if utils.IsExecutionRevertErr(err) {
			return 0, err
		}
		if rejectErr == nil && isRPCReject(err) {
			rejectErr = err
		}
		lastErr = err
	}
	if rejectErr != nil {
		return 0, rejectErr
	}
	return 0, lastErr
}

// SendTransaction broadcasts tx to the clients in order (clients in cooldown
// last, see L1Clients). Unlike tryAll it
// keeps the node's verdict from being masked by a later client's transport
// error:
//   - "already known": the tx is already in a node's pool, treated as success.
//   - "nonce too low": the nonce is already used on chain, so every node will
//     reject it; returned immediately so callers can resync the nonce.
//   - otherwise the next client is tried. If all fail, the first JSON-RPC
//     rejection (e.g. "replacement transaction underpriced") is preferred over
//     transport errors (dial/timeout/HTTP status).
//
// Errors are returned unwrapped: callers match and parse their text.
func (c *L1Clients) SendTransaction(ctx context.Context, tx *types.Transaction) error {
	if len(c.Clients) == 0 {
		return errors.New("no L1 clients available")
	}
	var rejectErr, lastErr error
	for _, i := range c.order() {
		err := c.Clients[i].SendTransaction(ctx, tx)
		c.mark(ctx, i, err)
		if err == nil || strings.Contains(err.Error(), core.ErrAlreadyKnown.Error()) {
			return nil
		}
		if strings.Contains(err.Error(), core.ErrNonceTooLow.Error()) {
			return err
		}
		var rpcErr rpc.Error
		if rejectErr == nil && errors.As(err, &rpcErr) {
			rejectErr = err
		}
		lastErr = err
	}
	if rejectErr != nil {
		return rejectErr
	}
	return lastErr
}

func (c *L1Clients) FilterLogs(ctx context.Context, query ethereum.FilterQuery) (res []types.Log, err error) {
	err = c.tryAll(ctx, func(cl L1Client) (e error) { res, e = cl.FilterLogs(ctx, query); return })
	return
}

func (c *L1Clients) SubscribeFilterLogs(ctx context.Context, query ethereum.FilterQuery, ch chan<- types.Log) (res ethereum.Subscription, err error) {
	err = c.tryAll(ctx, func(cl L1Client) (e error) { res, e = cl.SubscribeFilterLogs(ctx, query, ch); return })
	return
}

func (c *L1Clients) SubscribeNewHead(ctx context.Context, ch chan<- *types.Header) (res ethereum.Subscription, err error) {
	err = c.tryAll(ctx, func(cl L1Client) (e error) { res, e = cl.SubscribeNewHead(ctx, ch); return })
	return
}

func (c *L1Clients) TransactionByHash(ctx context.Context, hash common.Hash) (tx *types.Transaction, isPending bool, err error) {
	err = c.tryAllPrefer(ctx, func(cl L1Client) (e error) {
		tx, isPending, e = cl.TransactionByHash(ctx, hash)
		if e == nil && tx == nil {
			return ethereum.NotFound
		}
		return e
	}, isNotFound)
	return
}

func (c *L1Clients) TransactionReceipt(ctx context.Context, txHash common.Hash) (res *types.Receipt, err error) {
	err = c.tryAllPrefer(ctx, func(cl L1Client) (e error) {
		res, e = cl.TransactionReceipt(ctx, txHash)
		if e == nil && res == nil {
			return ethereum.NotFound
		}
		return e
	}, isNotFound)
	return
}

func (c *L1Clients) BlockByNumber(ctx context.Context, number *big.Int) (res *types.Block, err error) {
	err = c.tryAll(ctx, func(cl L1Client) (e error) { res, e = cl.BlockByNumber(ctx, number); return })
	return
}

func (c *L1Clients) NonceAt(ctx context.Context, account common.Address, blockNumber *big.Int) (res uint64, err error) {
	err = c.tryAll(ctx, func(cl L1Client) (e error) { res, e = cl.NonceAt(ctx, account, blockNumber); return })
	return
}

func (c *L1Clients) BalanceAt(ctx context.Context, account common.Address, blockNumber *big.Int) (res *big.Int, err error) {
	err = c.tryAll(ctx, func(cl L1Client) (e error) { res, e = cl.BalanceAt(ctx, account, blockNumber); return })
	return
}

func (c *L1Clients) HeaderByNumber(ctx context.Context, number *big.Int) (res *types.Header, err error) {
	err = c.tryAll(ctx, func(cl L1Client) (e error) { res, e = cl.HeaderByNumber(ctx, number); return })
	return
}

func (c *L1Clients) BlockNumber(ctx context.Context) (res uint64, err error) {
	err = c.tryAll(ctx, func(cl L1Client) (e error) { res, e = cl.BlockNumber(ctx); return })
	return
}
