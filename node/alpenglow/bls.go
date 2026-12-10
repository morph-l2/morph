package alpenglow

import (
	"crypto/rand"
	"errors"
	"fmt"
	"math/big"

	bls12381 "github.com/consensys/gnark-crypto/ecc/bls12-381"
	"github.com/consensys/gnark-crypto/ecc/bls12-381/fr"
)

// BLS12-381 signatures with public keys in G1 (48 bytes) and signatures in G2
// (96 bytes). Votes that sign the same message are aggregated into one
// signature; same-message aggregation is only sound when every public key
// comes with a proof of possession, which the validator set enforces at load.

const (
	PublicKeySize = bls12381.SizeOfG1AffineCompressed
	SignatureSize = bls12381.SizeOfG2AffineCompressed
	SecretKeySize = fr.Bytes
)

var (
	sigDST = []byte("MORPH_ALPENGLOW_SIG_BLS12381G2_XMD:SHA-256_SSWU_RO_")
	popDST = []byte("MORPH_ALPENGLOW_POP_BLS12381G2_XMD:SHA-256_SSWU_RO_")

	negG1 = func() bls12381.G1Affine {
		_, _, g1, _ := bls12381.Generators()
		var neg bls12381.G1Affine
		neg.Neg(&g1)
		return neg
	}()
)

type SecretKey struct {
	scalar big.Int
}

type PublicKey struct {
	point bls12381.G1Affine
}

func GenerateKey() (*SecretKey, error) {
	for {
		var buf [SecretKeySize]byte
		if _, err := rand.Read(buf[:]); err != nil {
			return nil, err
		}
		// SetBytes reduces modulo the group order, so the only value to reject is zero.
		if sk, err := SecretKeyFromBytes(buf[:]); err == nil {
			return sk, nil
		}
	}
}

func SecretKeyFromBytes(b []byte) (*SecretKey, error) {
	if len(b) != SecretKeySize {
		return nil, fmt.Errorf("secret key must be %d bytes, got %d", SecretKeySize, len(b))
	}
	var e fr.Element
	e.SetBytes(b)
	if e.IsZero() {
		return nil, errors.New("secret key is zero")
	}
	sk := new(SecretKey)
	e.BigInt(&sk.scalar)
	return sk, nil
}

func (sk *SecretKey) Bytes() []byte {
	out := make([]byte, SecretKeySize)
	sk.scalar.FillBytes(out)
	return out
}

func (sk *SecretKey) PublicKey() *PublicKey {
	pk := new(PublicKey)
	pk.point.ScalarMultiplicationBase(&sk.scalar)
	return pk
}

func (sk *SecretKey) sign(msg, dst []byte) []byte {
	h, err := bls12381.HashToG2(msg, dst)
	if err != nil {
		// HashToG2 only fails on an invalid DST, and ours are constants.
		panic(err)
	}
	var sig bls12381.G2Affine
	sig.ScalarMultiplication(&h, &sk.scalar)
	out := sig.Bytes()
	return out[:]
}

func (sk *SecretKey) Sign(msg []byte) []byte { return sk.sign(msg, sigDST) }

// ProvePossession signs the key's own public key under a separate domain.
func (sk *SecretKey) ProvePossession() []byte {
	return sk.sign(sk.PublicKey().Bytes(), popDST)
}

func PublicKeyFromBytes(b []byte) (*PublicKey, error) {
	if len(b) != PublicKeySize {
		return nil, fmt.Errorf("public key must be %d bytes, got %d", PublicKeySize, len(b))
	}
	pk := new(PublicKey)
	// SetBytes checks the point is on the curve and in the prime-order subgroup.
	if _, err := pk.point.SetBytes(b); err != nil {
		return nil, err
	}
	if pk.point.IsInfinity() {
		return nil, errors.New("public key is the point at infinity")
	}
	return pk, nil
}

func (pk *PublicKey) Bytes() []byte {
	out := pk.point.Bytes()
	return out[:]
}

func (pk *PublicKey) Verify(msg, sig []byte) bool {
	return verifyPairing([]bls12381.G1Affine{pk.point}, [][]byte{msg}, sig, sigDST)
}

func (pk *PublicKey) VerifyPossession(pop []byte) bool {
	return verifyPairing([]bls12381.G1Affine{pk.point}, [][]byte{pk.Bytes()}, pop, popDST)
}

// AggregateSignatures adds signatures together. The inputs may sign different
// messages; VerifyAggregate is told which keys signed which message.
func AggregateSignatures(sigs [][]byte) ([]byte, error) {
	if len(sigs) == 0 {
		return nil, errors.New("no signatures to aggregate")
	}
	var acc bls12381.G2Jac
	for i, raw := range sigs {
		var s bls12381.G2Affine
		if len(raw) != SignatureSize {
			return nil, fmt.Errorf("signature %d has length %d", i, len(raw))
		}
		if _, err := s.SetBytes(raw); err != nil {
			return nil, fmt.Errorf("signature %d: %w", i, err)
		}
		acc.AddMixed(&s)
	}
	var out bls12381.G2Affine
	out.FromJacobian(&acc)
	b := out.Bytes()
	return b[:], nil
}

// VerifyAggregate checks one aggregate signature against several messages,
// where keys[i] are the public keys that signed msgs[i]. Groups with no keys
// are skipped. It returns false when no group has a key.
func VerifyAggregate(keys [][]*PublicKey, msgs [][]byte, sig []byte) bool {
	if len(keys) != len(msgs) {
		return false
	}
	var (
		points []bls12381.G1Affine
		used   [][]byte
	)
	for i, group := range keys {
		if len(group) == 0 {
			continue
		}
		var acc bls12381.G1Jac
		for _, pk := range group {
			acc.AddMixed(&pk.point)
		}
		var agg bls12381.G1Affine
		agg.FromJacobian(&acc)
		points = append(points, agg)
		used = append(used, msgs[i])
	}
	if len(points) == 0 {
		return false
	}
	return verifyPairing(points, used, sig, sigDST)
}

// verifyPairing checks e(g1, sig) == prod e(pks[i], H(msgs[i])).
func verifyPairing(pks []bls12381.G1Affine, msgs [][]byte, sig, dst []byte) bool {
	if len(sig) != SignatureSize {
		return false
	}
	var s bls12381.G2Affine
	if _, err := s.SetBytes(sig); err != nil || s.IsInfinity() {
		return false
	}
	g1s := make([]bls12381.G1Affine, 0, len(pks)+1)
	g2s := make([]bls12381.G2Affine, 0, len(pks)+1)
	g1s = append(g1s, negG1)
	g2s = append(g2s, s)
	for i := range pks {
		h, err := bls12381.HashToG2(msgs[i], dst)
		if err != nil {
			return false
		}
		g1s = append(g1s, pks[i])
		g2s = append(g2s, h)
	}
	ok, err := bls12381.PairingCheck(g1s, g2s)
	return err == nil && ok
}
