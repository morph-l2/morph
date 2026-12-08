package services

import (
	"crypto/rand"
	"crypto/rsa"
	"errors"
	"fmt"
	"math/big"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/morph-l2/go-ethereum/common"
	ethtypes "github.com/morph-l2/go-ethereum/core/types"
	"github.com/stretchr/testify/require"
)

func TestSignBackoff(t *testing.T) {
	now := time.Unix(1_700_000_000, 0)
	b := &signBackoff{now: func() time.Time { return now }}

	require.NoError(t, b.check())

	// consecutive failures: 30s, then capped at 60s
	for i, want := range []time.Duration{30 * time.Second, 60 * time.Second, 60 * time.Second, 60 * time.Second} {
		require.Equal(t, want, b.fail(), "failure %d", i+1)
		err := b.check()
		require.True(t, errors.Is(fmt.Errorf("sign tx error:%w", err), ErrSignBackoff))

		now = now.Add(want - time.Second)
		require.ErrorIs(t, b.check(), ErrSignBackoff)
		now = now.Add(time.Second)
		require.NoError(t, b.check())
	}

	// success resets
	b.succeed()
	require.NoError(t, b.check())
	require.Equal(t, signBackoffMin, b.fail())
}

func TestAccountSignBackoff(t *testing.T) {
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		hits.Add(1)
		w.WriteHeader(http.StatusInternalServerError)
		_, _ = w.Write([]byte(`{"error":"address not in whitelist"}`))
	}))
	defer srv.Close()

	rsaKey, err := rsa.GenerateKey(rand.Reader, 1024)
	require.NoError(t, err)
	chainID := big.NewInt(900)
	signer := ethtypes.LatestSignerForChainID(chainID)
	acc := NewExternalAccount("rollup", common.HexToAddress("0x01"),
		ExternalSignConfig{Appid: "test", RsaPriv: rsaKey, Chain: "TEST", Url: srv.URL}, signer, nil)

	to := common.HexToAddress("0x02")
	tx := ethtypes.NewTx(&ethtypes.DynamicFeeTx{ChainID: chainID, To: &to, Gas: 21000, GasFeeCap: big.NewInt(1), GasTipCap: big.NewInt(1)})

	// first failure reaches the sign service and arms the backoff
	_, err = acc.Sign(tx)
	require.Error(t, err)
	require.False(t, errors.Is(err, ErrSignBackoff))
	require.EqualValues(t, 1, hits.Load())

	// within backoff the sign service is not called
	_, err = acc.Sign(tx)
	require.ErrorIs(t, err, ErrSignBackoff)
	require.EqualValues(t, 1, hits.Load())

	// the same-pass fallback bypasses the gate
	_, err = acc.SignIgnoringBackoff(tx)
	require.Error(t, err)
	require.False(t, errors.Is(err, ErrSignBackoff))
	require.EqualValues(t, 2, hits.Load())
}
