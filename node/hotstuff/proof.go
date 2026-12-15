// Package hotstuff implements a pipelined, two-phase HotStuff variant for
// small static Morph committees. It is not wire-compatible with Hyperliquid.
package hotstuff

import (
	"bytes"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha256"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"

	"github.com/morph-l2/go-ethereum/common"
	"github.com/morph-l2/go-ethereum/common/hexutil"
	"github.com/morph-l2/go-ethereum/rlp"
)

const (
	propose uint8 = iota + 1
	prepare
	commit
	timeout
	maxMembers = 128
)

// A QC consists of signatures of distinct members on the exact same statement.
// A timeout signs only the view. A timeout never certifies a block.
type statement struct {
	Kind         uint8
	View, Height uint64
	Hash         common.Hash
}
type signature struct {
	Index uint16
	Bytes [ed25519.SignatureSize]byte
}
type certificate struct {
	Block      statement
	Signatures []signature
}
type ballot struct {
	Block     statement
	Signature signature
}
type proposal struct {
	Leader  ballot
	Parent  certificate
	Timeout certificate // empty when the parent certificate is from view v-1
	Payload []byte
}
type request struct {
	Hash  common.Hash
	Count uint64
}
type response struct{ Payloads repairBlocks }
type repairBlocks [][]byte

// Limit the number of slices before allocating them, not just the byte count
// on the wire. An empty RLP string costs one byte but a slice needs 24.
func (r *repairBlocks) DecodeRLP(s *rlp.Stream) error {
	if _, err := s.List(); err != nil {
		return err
	}
	*r = nil
	for s.MoreDataInList() {
		if len(*r) == 32 {
			return errors.New("too many repair blocks")
		}
		raw, err := s.Bytes()
		if err != nil {
			return err
		}
		if len(raw) == 0 {
			return errors.New("empty repair block")
		}
		*r = append(*r, raw)
	}
	return s.ListEnd()
}

type ValidatorSet struct{ keys []ed25519.PublicKey }
type SecretKey struct {
	key    ed25519.PrivateKey
	marker string
}
type keyFile struct {
	Secret hexutil.Bytes `json:"secret_key"`
	Public hexutil.Bytes `json:"pubkey"`
}

func GenerateKey() (*SecretKey, error) {
	_, key, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		return nil, err
	}
	return &SecretKey{key: key}, nil
}

func (k *SecretKey) PublicKey() []byte { return k.key.Public().(ed25519.PublicKey) }

func WriteKeyFile(path string, k *SecretKey) error {
	f, err := os.OpenFile(filepath.Clean(path), os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
	if err != nil {
		return err
	}
	err = json.NewEncoder(f).Encode(keyFile{k.key.Seed(), k.PublicKey()})
	return errors.Join(err, f.Close())
}

func LoadKeyFile(path string) (*SecretKey, error) {
	raw, err := os.ReadFile(filepath.Clean(path))
	if err != nil {
		return nil, err
	}
	var f keyFile
	if err = json.Unmarshal(raw, &f); err != nil {
		return nil, err
	}
	if len(f.Secret) != ed25519.SeedSize {
		return nil, errors.New("invalid Ed25519 seed length")
	}
	k := &SecretKey{key: ed25519.NewKeyFromSeed(f.Secret), marker: path + ".initialized"}
	if !bytes.Equal(k.PublicKey(), f.Public) {
		return nil, errors.New("key file public key mismatch")
	}
	return k, nil
}

func LoadValidators(path string) (*ValidatorSet, error) {
	raw, err := os.ReadFile(filepath.Clean(path))
	if err != nil {
		return nil, err
	}
	var f struct {
		Validators []struct {
			Key hexutil.Bytes `json:"pubkey"`
		} `json:"validators"`
	}
	if err = json.Unmarshal(raw, &f); err != nil {
		return nil, err
	}
	if len(f.Validators) == 0 || len(f.Validators) > maxMembers {
		return nil, fmt.Errorf("expected 1..%d validators", maxMembers)
	}
	v := new(ValidatorSet)
	seen := map[string]bool{}
	for i, entry := range f.Validators {
		k := entry.Key
		if len(k) != ed25519.PublicKeySize || seen[string(k)] || bytes.Equal(k, make([]byte, 32)) {
			return nil, fmt.Errorf("invalid or duplicate validator %d", i)
		}
		seen[string(k)] = true
		v.keys = append(v.keys, ed25519.PublicKey(k))
	}
	return v, nil
}

func (v *ValidatorSet) quorum() int { return 2*len(v.keys)/3 + 1 }

func (v *ValidatorSet) leader(view uint64) int { return int((view - 1) % uint64(len(v.keys))) }

func (v *ValidatorSet) domain(genesis common.Hash) common.Hash {
	raw := append([]byte("morph/hotstuff2/1"), genesis[:]...)
	for _, k := range v.keys {
		raw = append(raw, k...)
	}
	return sha256.Sum256(raw)
}

func (b statement) message(d common.Hash) []byte {
	raw := append(d[:], b.Kind)
	raw = binary.BigEndian.AppendUint64(raw, b.View)
	raw = binary.BigEndian.AppendUint64(raw, b.Height)
	return append(raw, b.Hash[:]...)
}

func (b statement) valid() bool {
	if b.View == 0 || b.View >= 1<<63 {
		return false
	}
	if b.Kind == timeout {
		return b.Height == 0 && b.Hash == (common.Hash{})
	}
	return b.Kind >= propose && b.Kind <= commit && b.Height > 0 && b.Height <= b.View && b.Hash != (common.Hash{})
}

func (k *SecretKey) sign(d common.Hash, b statement, i int) signature {
	sig := signature{Index: uint16(i)}
	copy(sig.Bytes[:], ed25519.Sign(k.key, b.message(d)))
	return sig
}

func (v *ValidatorSet) auth(d common.Hash, b statement, s signature) bool {
	return int(s.Index) < len(v.keys) && b.valid() && ed25519.Verify(v.keys[s.Index], b.message(d), s.Bytes[:])
}

func (v *ValidatorSet) verify(d common.Hash, c certificate) bool {
	if c.Block.Kind == propose || len(c.Signatures) != v.quorum() {
		return false
	}
	seen := [maxMembers]bool{}
	for _, s := range c.Signatures {
		if int(s.Index) >= len(v.keys) || seen[s.Index] || !v.auth(d, c.Block, s) {
			return false
		}
		seen[s.Index] = true
	}
	return true
}
