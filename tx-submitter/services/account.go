package services

import (
	"context"
	"crypto/ecdsa"
	"crypto/rsa"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/morph-l2/externalsign"
	"github.com/morph-l2/go-ethereum/accounts/abi"
	"github.com/morph-l2/go-ethereum/common"
	ethtypes "github.com/morph-l2/go-ethereum/core/types"
	"github.com/morph-l2/go-ethereum/crypto"

	"morph-l2/tx-submitter/iface"
	"morph-l2/tx-submitter/localpool"
)

// ExternalSignConfig carries the app-level credentials of the external sign
// service. They are shared by every account; only the signing address differs.
type ExternalSignConfig struct {
	Appid   string
	RsaPriv *rsa.PrivateKey
	Chain   string
	Url     string
}

const (
	signBackoffMin = 30 * time.Second
	signBackoffMax = 60 * time.Second
)

// ErrSignBackoff is returned by Account.Sign while the external sign service
// is in failure backoff; the sign machine is not called in that case.
var ErrSignBackoff = errors.New("external sign in backoff after previous failure")

// signBackoff is an exponential backoff gate for external sign requests:
// each consecutive failure doubles the wait (signBackoffMin..signBackoffMax),
// a success resets it.
type signBackoff struct {
	mu       sync.Mutex
	failures int
	next     time.Time
	now      func() time.Time // for tests; nil means time.Now
}

func (b *signBackoff) clock() time.Time {
	if b.now != nil {
		return b.now()
	}
	return time.Now()
}

// check returns ErrSignBackoff (wrapped with the remaining wait) if a sign
// request must not be sent yet.
func (b *signBackoff) check() error {
	b.mu.Lock()
	defer b.mu.Unlock()
	if remain := b.next.Sub(b.clock()); remain > 0 {
		return fmt.Errorf("%w: %d consecutive failures, retry in %s", ErrSignBackoff, b.failures, remain.Round(time.Second))
	}
	return nil
}

// fail records a failed sign request and returns the wait before the next one.
func (b *signBackoff) fail() time.Duration {
	b.mu.Lock()
	defer b.mu.Unlock()
	wait := signBackoffMin
	for i := 0; i < b.failures && wait < signBackoffMax; i++ {
		wait *= 2
	}
	if wait > signBackoffMax {
		wait = signBackoffMax
	}
	b.failures++
	b.next = b.clock().Add(wait)
	return wait
}

// succeed resets the backoff.
func (b *signBackoff) succeed() {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.failures = 0
	b.next = time.Time{}
}

// Account bundles everything that is private to a single L1 sender: signing
// material, nonce sequence (pending pool) and journal. Global state such as
// leveldb, batch cache and contract bindings stays on Rollup.
type Account struct {
	name       string
	privKey    *ecdsa.PrivateKey // local signing mode
	extAddress common.Address    // external signing mode: address to sign for
	useExtSign bool
	extSigner  *externalsign.ExternalSign
	extURL     string
	// signBackoff throttles external sign requests after failures so a
	// persistent sign error is not retried on every loop tick.
	signBackoff signBackoff
	signer      ethtypes.Signer
	pendingTxs  *PendingTxs
	journal     *localpool.Journal
}

// NewLocalAccount creates an account that signs with a local private key.
func NewLocalAccount(name string, privKey *ecdsa.PrivateKey, signer ethtypes.Signer, journal *localpool.Journal) *Account {
	return &Account{name: name, privKey: privKey, signer: signer, journal: journal}
}

// extSignTimeout bounds one external sign HTTP request.
const extSignTimeout = 60 * time.Second

// NewExternalAccount creates an account that signs through the external sign
// service on behalf of addr, reusing the shared app credentials.
// The address is sent to the sign machine in lowercase: the sign machine's
// whitelist is keyed by the lowercase address (the historical convention),
// and a checksummed address fails its signature verification.
func NewExternalAccount(name string, addr common.Address, cfg ExternalSignConfig, signer ethtypes.Signer, journal *localpool.Journal) *Account {
	extSigner := externalsign.NewExternalSign(cfg.Appid, cfg.RsaPriv, strings.ToLower(addr.Hex()), cfg.Chain, signer)
	// resty has no timeout by default; a hung sign service would otherwise
	// block the caller forever while it holds processtxMu / sharedAcctMu.
	extSigner.Client.SetTimeout(extSignTimeout)
	return &Account{
		name:       name,
		extAddress: addr,
		useExtSign: true,
		extSigner:  extSigner,
		extURL:     cfg.Url,
		signer:     signer,
		journal:    journal,
	}
}

// WalletAddr returns the account address.
func (a *Account) WalletAddr() common.Address {
	if a.useExtSign {
		return a.extAddress
	}
	return crypto.PubkeyToAddress(a.privKey.PublicKey)
}

// Sign signs tx with this account's key (or external signing address).
// In external sign mode it returns ErrSignBackoff without calling the sign
// service while the account is in failure backoff.
func (a *Account) Sign(tx *ethtypes.Transaction) (*ethtypes.Transaction, error) {
	return a.sign(tx, true)
}

// SignIgnoringBackoff is Sign without the backoff gate (the result still
// updates the backoff). It is only for a fallback that runs right after a
// failed Sign in the same pass, which the gate would otherwise always block.
func (a *Account) SignIgnoringBackoff(tx *ethtypes.Transaction) (*ethtypes.Transaction, error) {
	return a.sign(tx, false)
}

func (a *Account) sign(tx *ethtypes.Transaction, respectBackoff bool) (*ethtypes.Transaction, error) {
	if a.useExtSign {
		if respectBackoff {
			if err := a.signBackoff.check(); err != nil {
				return nil, err
			}
		}
		signedTx, err := a.extSigner.RequestSign(a.extURL, tx)
		if err != nil {
			wait := a.signBackoff.fail()
			return nil, fmt.Errorf("externalsign sign tx error (next attempt in %s):%v", wait, err)
		}
		a.signBackoff.succeed()
		return signedTx, nil
	}
	signedTx, err := ethtypes.SignTx(tx, a.signer, a.privKey)
	if err != nil {
		return nil, fmt.Errorf("sign tx error:%v", err)
	}
	return signedTx, nil
}

// getNextNonce returns the next nonce of this account, taking its own pending
// pool into account.
func (a *Account) getNextNonce(l1 iface.Client) (uint64, error) {
	nonce, err := l1.PendingNonceAt(context.Background(), a.WalletAddr())
	if err != nil {
		return 0, fmt.Errorf("failed to get pending nonce: %w", err)
	}
	if a.pendingTxs.Len() == 0 {
		return nonce, nil
	}
	pn := a.pendingTxs.GetNonce()
	if pn+1 > nonce {
		return pn + 1, nil
	}
	return nonce, nil
}

// initPending opens the journal and recovers this account's pending txs.
func (a *Account) initPending(rollupAbi *abi.ABI) error {
	if err := a.journal.Init(); err != nil {
		return fmt.Errorf("journal file init failed: %w", err)
	}
	a.pendingTxs = NewPendingTxs(a.journal)
	txs, err := a.journal.ParseAllTxs()
	if err != nil {
		return fmt.Errorf("parse journal error: %w", err)
	}
	if err := a.pendingTxs.Recover(txs, rollupAbi); err != nil {
		return fmt.Errorf("failed to recover pending transactions: %w", err)
	}
	return nil
}
