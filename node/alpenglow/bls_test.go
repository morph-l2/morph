package alpenglow

import (
	"testing"

	"github.com/morph-l2/go-ethereum/common"
	"github.com/stretchr/testify/require"
)

var testChain = common.HexToHash("0xc0ffee")

// newTestValidators builds a validator set with one fresh key per stake.
func newTestValidators(t testing.TB, stakes ...uint64) (*ValidatorSet, []*SecretKey) {
	t.Helper()
	keys := make([]*SecretKey, len(stakes))
	entries := make([]ValidatorEntry, len(stakes))
	for i, stake := range stakes {
		sk, err := GenerateKey()
		require.NoError(t, err)
		keys[i] = sk
		entries[i] = ValidatorEntry{PubKey: sk.PublicKey().Bytes(), Stake: stake, PoP: sk.ProvePossession()}
	}
	vs, err := NewValidatorSet(entries)
	require.NoError(t, err)
	return vs, keys
}

func TestBLSSignVerify(t *testing.T) {
	sk, err := GenerateKey()
	require.NoError(t, err)
	other, err := GenerateKey()
	require.NoError(t, err)

	sig := sk.Sign([]byte("msg"))
	require.Len(t, sig, SignatureSize)
	require.True(t, sk.PublicKey().Verify([]byte("msg"), sig))
	require.False(t, sk.PublicKey().Verify([]byte("other msg"), sig))
	require.False(t, other.PublicKey().Verify([]byte("msg"), sig))

	restored, err := SecretKeyFromBytes(sk.Bytes())
	require.NoError(t, err)
	require.Equal(t, sk.PublicKey().Bytes(), restored.PublicKey().Bytes())

	pk, err := PublicKeyFromBytes(sk.PublicKey().Bytes())
	require.NoError(t, err)
	require.True(t, pk.Verify([]byte("msg"), sig))
}

func TestBLSAggregate(t *testing.T) {
	var (
		keys []*SecretKey
		pks  []*PublicKey
	)
	for i := 0; i < 4; i++ {
		sk, err := GenerateKey()
		require.NoError(t, err)
		keys = append(keys, sk)
		pks = append(pks, sk.PublicKey())
	}
	m1, m2 := []byte("notar"), []byte("notar-fallback")

	// Three keys sign the same message.
	same, err := AggregateSignatures([][]byte{keys[0].Sign(m1), keys[1].Sign(m1), keys[2].Sign(m1)})
	require.NoError(t, err)
	require.True(t, VerifyAggregate([][]*PublicKey{pks[:3]}, [][]byte{m1}, same))
	require.False(t, VerifyAggregate([][]*PublicKey{pks[:2]}, [][]byte{m1}, same), "a signer is missing from the key set")
	require.False(t, VerifyAggregate([][]*PublicKey{pks[:4]}, [][]byte{m1}, same), "a key that did not sign is claimed")

	// Two keys sign one message and two sign another, as in a notar-fallback certificate.
	mixed, err := AggregateSignatures([][]byte{keys[0].Sign(m1), keys[1].Sign(m1), keys[2].Sign(m2), keys[3].Sign(m2)})
	require.NoError(t, err)
	require.True(t, VerifyAggregate([][]*PublicKey{pks[:2], pks[2:]}, [][]byte{m1, m2}, mixed))
	require.False(t, VerifyAggregate([][]*PublicKey{pks[2:], pks[:2]}, [][]byte{m1, m2}, mixed), "keys are attributed to the wrong message")
	require.False(t, VerifyAggregate([][]*PublicKey{nil, nil}, [][]byte{m1, m2}, mixed), "no signer at all")
}

func TestValidatorSetRejectsBadProofOfPossession(t *testing.T) {
	sk, err := GenerateKey()
	require.NoError(t, err)
	attacker, err := GenerateKey()
	require.NoError(t, err)

	require.True(t, sk.PublicKey().VerifyPossession(sk.ProvePossession()))
	// A plain signature over the public key is not a proof of possession: the domains differ.
	require.False(t, sk.PublicKey().VerifyPossession(sk.Sign(sk.PublicKey().Bytes())))

	_, err = NewValidatorSet([]ValidatorEntry{
		{PubKey: sk.PublicKey().Bytes(), Stake: 1, PoP: attacker.ProvePossession()},
	})
	require.ErrorContains(t, err, "proof of possession")

	_, err = NewValidatorSet([]ValidatorEntry{
		{PubKey: sk.PublicKey().Bytes(), Stake: 1, PoP: sk.ProvePossession()},
		{PubKey: sk.PublicKey().Bytes(), Stake: 1, PoP: sk.ProvePossession()},
	})
	require.ErrorContains(t, err, "duplicate")
}

func TestLeaderSchedule(t *testing.T) {
	vs, _ := newTestValidators(t, 1, 1, 1, 1)

	seen := map[int]bool{}
	for window := uint64(0); window < 64; window++ {
		first := window*WindowSize + 1
		leader := vs.Leader(testChain, first)
		require.True(t, vs.valid(leader))
		for slot := first; slot < first+WindowSize; slot++ {
			require.Equal(t, leader, vs.Leader(testChain, slot), "one leader per window")
			require.Equal(t, first, windowStart(slot))
			require.Equal(t, first+WindowSize-1, windowEnd(slot))
			require.Equal(t, slot == first, isWindowStart(slot))
		}
		seen[leader] = true
	}
	require.Len(t, seen, 4, "every validator leads some window")

	// A validator holding almost all the stake leads almost every window.
	heavy, _ := newTestValidators(t, 1, 1000)
	led := 0
	for window := uint64(0); window < 64; window++ {
		if heavy.Leader(testChain, window*WindowSize+1) == 1 {
			led++
		}
	}
	require.Greater(t, led, 56)
}
