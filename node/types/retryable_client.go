package types

import (
	"context"
	"errors"
	"math/big"
	"strings"
	"time"

	"github.com/cenkalti/backoff/v4"
	"github.com/morph-l2/go-ethereum"
	"github.com/morph-l2/go-ethereum/common"
	eth "github.com/morph-l2/go-ethereum/core/types"
	"github.com/morph-l2/go-ethereum/eth/catalyst"
	"github.com/morph-l2/go-ethereum/ethclient"
	"github.com/morph-l2/go-ethereum/ethclient/authclient"
	"github.com/morph-l2/go-ethereum/rpc"
	tmlog "github.com/tendermint/tendermint/libs/log"
)

const (
	ConnectionRefused       = "connection refused"
	EOFError                = "EOF"
	JWTStaleToken           = "stale token"
	JWTExpiredToken         = "token is expired"
	MinerClosed             = "miner closed"
	ExecutionAborted        = "execution aborted"
	Timeout                 = "timed out"
	DiscontinuousBlockError = "discontinuous block number"
	WrongBlockNumberError   = "wrong block number"
	ParentNotFoundError     = "parent block not found"

	// Block validation errors raised by geth (see go-ethereum/eth/catalyst/l2_api.go
	// NewL2BlockV2 and go-ethereum/core/blockchain_l2.go writeBlockStateWithoutHead).
	// These indicate the block payload is permanently invalid (signature replay,
	// tampered field, or local corruption); retrying with the same payload will
	// always fail and only delay error surfacing to the consensus layer.
	BlockHashMismatchError     = "block hash mismatch"
	InvalidNextL1MsgIndexError = "invalid block.NextL1MsgIndex"
	BlockAlreadyKnownError     = "block already known"

	// Geth connection retry settings
	GethRetryAttempts = 60              // max retry attempts
	GethRetryInterval = 5 * time.Second // interval between retries
)

// GethRetryMaxElapsedTime bounds how long a geth call is retried before giving up.
// Validators lower it to GethRetryMaxElapsedTimeValidator at boot (see
// cmd/node/main.go) so a stuck geth surfaces to consensus quickly instead of
// stalling it; other nodes keep the long window because they only need to
// catch up eventually.
var GethRetryMaxElapsedTime = 30 * time.Minute

// GethRetryMaxElapsedTimeValidator is the window used by nodes that vote and
// produce blocks (i.e. a validator key is configured).
const GethRetryMaxElapsedTimeValidator = 1 * time.Minute

type RetryableClient struct {
	authClient *authclient.Client
	ethClient  *ethclient.Client
	b          backoff.BackOff
	logger     tmlog.Logger
}

func NewRetryableClient(authClient *authclient.Client, ethClient *ethclient.Client, logger tmlog.Logger) *RetryableClient {
	logger = logger.With("module", "retryClient")
	bo := backoff.NewExponentialBackOff()
	bo.MaxElapsedTime = GethRetryMaxElapsedTime
	return &RetryableClient{
		authClient: authClient,
		ethClient:  ethClient,
		b:          bo,
		logger:     logger,
	}
}

func (rc *RetryableClient) NewL2BlockV2(ctx context.Context, executableL2Data *catalyst.ExecutableL2Data) (header *eth.Header, err error) {
	if retryErr := backoff.Retry(func() error {
		respHeader, respErr := rc.authClient.NewL2BlockV2(ctx, executableL2Data)
		if respErr != nil {
			rc.logger.Error("NewL2BlockV2 failed",
				"block_number", executableL2Data.Number,
				"error", respErr)
			// An error object returned by the execution layer is its verdict
			// on the block (bad state root, future timestamp, ...): the same
			// block fails the same way every time. Only a failure to reach
			// the execution layer is worth retrying. Retrying a rejected
			// block would stall the caller, the consensus loop, for the whole
			// retry window on every invalid block a leader proposes.
			var rejected rpc.Error
			if !errors.As(respErr, &rejected) && retryableError(respErr) {
				return respErr
			}
			err = respErr
			return nil
		}
		header = respHeader
		return nil
	}, rc.b); retryErr != nil {
		return nil, retryErr
	}
	return
}

func (rc *RetryableClient) NewSafeL2Block(ctx context.Context, safeL2Data *catalyst.SafeL2Data) (ret *eth.Header, err error) {
	if retryErr := backoff.Retry(func() error {
		resp, respErr := rc.authClient.NewSafeL2Block(ctx, safeL2Data)
		if respErr != nil {
			rc.logger.Info("failed to NewSafeL2Block", "error", respErr)
			if retryableError(respErr) {
				return respErr
			}
			err = respErr
		}
		ret = resp
		return nil
	}, rc.b); retryErr != nil {
		return nil, retryErr
	}
	return
}

func (rc *RetryableClient) BlockNumber(ctx context.Context) (ret uint64, err error) {
	if retryErr := backoff.Retry(func() error {
		resp, respErr := rc.ethClient.BlockNumber(ctx)
		if respErr != nil {
			rc.logger.Info("failed to call BlockNumber", "error", respErr)
			if retryableError(respErr) {
				return respErr
			}
			err = respErr
		}
		ret = resp
		return nil
	}, rc.b); retryErr != nil {
		return 0, retryErr
	}
	return
}

func (rc *RetryableClient) HeaderByNumber(ctx context.Context, blockNumber *big.Int) (ret *eth.Header, err error) {
	if retryErr := backoff.Retry(func() error {
		resp, respErr := rc.ethClient.HeaderByNumber(ctx, blockNumber)
		if respErr != nil {
			if retryableError(respErr) {
				rc.logger.Info("failed to call HeaderByNumber, will retry", "error", respErr)
				return respErr
			}
			rc.logger.Error("failed to call HeaderByNumber, non-retryable", "error", respErr)
			err = respErr
		}
		ret = resp
		return nil
	}, rc.b); retryErr != nil {
		return nil, retryErr
	}
	return
}

func (rc *RetryableClient) BlockByNumber(ctx context.Context, blockNumber *big.Int) (ret *eth.Block, err error) {
	if retryErr := backoff.Retry(func() error {
		resp, respErr := rc.ethClient.BlockByNumber(ctx, blockNumber)
		if respErr != nil {
			if retryableError(respErr) {
				rc.logger.Info("failed to call BlockByNumber, will retry", "error", respErr)
				return respErr
			}
			rc.logger.Error("failed to call BlockByNumber, non-retryable", "error", respErr)
			err = respErr
		}
		ret = resp
		return nil
	}, rc.b); retryErr != nil {
		return nil, retryErr
	}
	return
}

func (rc *RetryableClient) HeaderByHash(ctx context.Context, hash common.Hash) (ret *eth.Header, err error) {
	if retryErr := backoff.Retry(func() error {
		resp, respErr := rc.ethClient.HeaderByHash(ctx, hash)
		if respErr != nil {
			if retryableError(respErr) {
				rc.logger.Info("failed to call HeaderByHash, will retry", "error", respErr)
				return respErr
			}
			err = respErr
		}
		ret = resp
		return nil
	}, rc.b); retryErr != nil {
		return nil, retryErr
	}
	return
}

func (rc *RetryableClient) BlockByHash(ctx context.Context, hash common.Hash) (ret *eth.Block, err error) {
	if retryErr := backoff.Retry(func() error {
		resp, respErr := rc.ethClient.BlockByHash(ctx, hash)
		if respErr != nil {
			if retryableError(respErr) {
				rc.logger.Info("failed to call BlockByHash, will retry", "error", respErr)
				return respErr
			}
			err = respErr
		}
		ret = resp
		return nil
	}, rc.b); retryErr != nil {
		return nil, retryErr
	}
	return
}

func (rc *RetryableClient) CallContract(ctx context.Context, call ethereum.CallMsg, blockNumber *big.Int) (ret []byte, err error) {
	if retryErr := backoff.Retry(func() error {
		resp, respErr := rc.ethClient.CallContract(ctx, call, blockNumber)
		if respErr != nil {
			rc.logger.Info("failed to call eth_call", "error", respErr)
			if retryableError(respErr) {
				return respErr
			}
			err = respErr
		}
		ret = resp
		return nil
	}, rc.b); retryErr != nil {
		return nil, retryErr
	}
	return
}

func (rc *RetryableClient) CodeAt(ctx context.Context, contract common.Address, blockNumber *big.Int) (ret []byte, err error) {
	if retryErr := backoff.Retry(func() error {
		resp, respErr := rc.ethClient.CodeAt(ctx, contract, blockNumber)
		if respErr != nil {
			rc.logger.Info("failed to call eth_getCode", "error", respErr)
			if retryableError(respErr) {
				return respErr
			}
			err = respErr
		}
		ret = resp
		return nil
	}, rc.b); retryErr != nil {
		return nil, retryErr
	}
	return
}

func (rc *RetryableClient) SetBlockTags(ctx context.Context, safeBlockHash common.Hash, finalizedBlockHash common.Hash) (err error) {
	if retryErr := backoff.Retry(func() error {
		respErr := rc.authClient.SetBlockTags(ctx, safeBlockHash, finalizedBlockHash)
		if respErr != nil {
			rc.logger.Info("failed to call SetBlockTags", "error", respErr)
			if retryableError(respErr) {
				return respErr
			}
			err = respErr
		}
		return nil
	}, rc.b); retryErr != nil {
		return retryErr
	}
	return
}

// currently we want every error retryable, except the DiscontinuousBlockError
// retryableError reports whether an RPC error should trigger an exponential
// backoff retry inside RetryableClient. Errors not classified as retryable
// escape immediately so callers see the failure on the first poll cycle
// rather than after the 30-minute MaxElapsedTime budget runs out.
//
// Permanent classifications (do NOT retry):
//   - ethereum.NotFound: target block / header doesn't exist locally. With
//     SPEC-005 local verify reading L2 blocks the sequencer hasn't yet sealed
//     locally (snapshot too old, sync still catching up), this is a "wait
//     for sync" condition, not a transient RPC blip; retrying every
//     backoff tick for 30 minutes wastes the cycle and hides the gap from
//     the operator. The caller (e.g. verify_local) surfaces the missing
//     block, derivation logs an Error, and the next poll re-evaluates.
//   - DiscontinuousBlockError: structurally invalid input that no amount
//     of retry will fix.
//
// retryableError returns true for transient errors that should be retried.
// Permanent logic errors (wrong block number, missing parent) and block
// validation errors (hash mismatch, invalid NextL1MsgIndex) are not retried,
// because the same payload will always fail and only delay error surfacing.
func retryableError(err error) bool {
	if errors.Is(err, ethereum.NotFound) {
		return false
	}
	msg := err.Error()
	return !strings.Contains(msg, DiscontinuousBlockError) &&
		!strings.Contains(msg, WrongBlockNumberError) &&
		!strings.Contains(msg, ParentNotFoundError) &&
		!strings.Contains(msg, BlockHashMismatchError) &&
		!strings.Contains(msg, InvalidNextL1MsgIndexError) &&
		!strings.Contains(msg, BlockAlreadyKnownError)
}

// AssembleL2BlockV2 assembles a L2 block based on parent hash.
func (rc *RetryableClient) AssembleL2BlockV2(ctx context.Context, parentHash common.Hash, transactions eth.Transactions) (ret *catalyst.ExecutableL2Data, err error) {
	timestamp := uint64(time.Now().Unix())
	if retryErr := backoff.Retry(func() error {
		resp, respErr := rc.authClient.AssembleL2BlockV2(ctx, parentHash, &timestamp, transactions)
		if respErr != nil {
			rc.logger.Info("failed to AssembleL2BlockV2", "error", respErr)
			if retryableError(respErr) {
				return respErr
			}
			err = respErr
		}
		ret = resp
		return nil
	}, rc.b); retryErr != nil {
		return nil, retryErr
	}
	return
}
