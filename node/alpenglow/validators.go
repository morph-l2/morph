package alpenglow

import (
	"crypto/sha256"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"

	"github.com/morph-l2/go-ethereum/common"
	"github.com/morph-l2/go-ethereum/common/hexutil"
)

const (
	// MaxValidators follows the paper's n_max.
	MaxValidators = 2000

	// maxTotalStake keeps stake*100 inside a uint64 for the threshold checks.
	maxTotalStake = 1 << 56
)

// ValidatorEntry is one validator in the validator file.
type ValidatorEntry struct {
	PubKey hexutil.Bytes `json:"pubkey"`
	Stake  uint64        `json:"stake"`
	PoP    hexutil.Bytes `json:"pop"`
}

// ValidatorFile is the on-disk validator set. Every node of a network must
// load the same file: the order of the entries defines the validator indices.
type ValidatorFile struct {
	Validators []ValidatorEntry `json:"validators"`
}

// ValidatorSet is the fixed set of validators and their stake.
type ValidatorSet struct {
	keys   []*PublicKey
	stakes []uint64
	total  uint64
	index  map[string]int
}

func LoadValidators(path string) (*ValidatorSet, error) {
	data, err := os.ReadFile(filepath.Clean(path))
	if err != nil {
		return nil, err
	}
	var file ValidatorFile
	if err := json.Unmarshal(data, &file); err != nil {
		return nil, fmt.Errorf("parse %s: %w", path, err)
	}
	return NewValidatorSet(file.Validators)
}

func NewValidatorSet(entries []ValidatorEntry) (*ValidatorSet, error) {
	if len(entries) == 0 {
		return nil, errors.New("validator set is empty")
	}
	if len(entries) > MaxValidators {
		return nil, fmt.Errorf("validator set has %d entries, the maximum is %d", len(entries), MaxValidators)
	}
	vs := &ValidatorSet{index: make(map[string]int, len(entries))}
	for i, e := range entries {
		pk, err := PublicKeyFromBytes(e.PubKey)
		if err != nil {
			return nil, fmt.Errorf("validator %d: %w", i, err)
		}
		if !pk.VerifyPossession(e.PoP) {
			return nil, fmt.Errorf("validator %d: invalid proof of possession", i)
		}
		if e.Stake == 0 {
			return nil, fmt.Errorf("validator %d: stake must be positive", i)
		}
		if _, dup := vs.index[string(e.PubKey)]; dup {
			return nil, fmt.Errorf("validator %d: duplicate public key", i)
		}
		vs.index[string(e.PubKey)] = i
		vs.keys = append(vs.keys, pk)
		vs.stakes = append(vs.stakes, e.Stake)
		if e.Stake > maxTotalStake-vs.total {
			return nil, fmt.Errorf("total stake exceeds %d", uint64(maxTotalStake))
		}
		vs.total += e.Stake
	}
	return vs, nil
}

func (vs *ValidatorSet) Len() int                       { return len(vs.keys) }
func (vs *ValidatorSet) Key(i int) *PublicKey           { return vs.keys[i] }
func (vs *ValidatorSet) Stake(i int) uint64             { return vs.stakes[i] }
func (vs *ValidatorSet) Total() uint64                  { return vs.total }
func (vs *ValidatorSet) valid(i int) bool               { return i >= 0 && i < len(vs.keys) }
func (vs *ValidatorSet) bitmapLen() int                 { return (len(vs.keys) + 7) / 8 }
func (vs *ValidatorSet) atLeast(stake, pct uint64) bool { return stake*100 >= vs.total*pct }

// IndexOf returns the index of the validator with the given key, or -1.
func (vs *ValidatorSet) IndexOf(pk *PublicKey) int {
	if i, ok := vs.index[string(pk.Bytes())]; ok {
		return i
	}
	return -1
}

// Leader returns the validator in charge of the leader window containing slot.
// The choice is pseudo-random, weighted by stake and fixed by the chain's
// genesis hash, so every node computes the same schedule without coordination.
func (vs *ValidatorSet) Leader(chain common.Hash, slot uint64) int {
	var window [8]byte
	binary.BigEndian.PutUint64(window[:], (slot-1)/WindowSize)
	digest := sha256.Sum256(append(chain.Bytes(), window[:]...))
	point := binary.BigEndian.Uint64(digest[:8]) % vs.total
	for i, stake := range vs.stakes {
		if point < stake {
			return i
		}
		point -= stake
	}
	return len(vs.stakes) - 1 // unreachable: point < total
}

// Slot 0 is the genesis block; leader windows start at slot 1.

// nextWindowStart returns the first window start strictly after slot.
func nextWindowStart(slot uint64) uint64 {
	return (slot+WindowSize-1)/WindowSize*WindowSize + 1
}

func windowStart(slot uint64) uint64 { return (slot-1)/WindowSize*WindowSize + 1 }
func windowEnd(slot uint64) uint64   { return windowStart(slot) + WindowSize - 1 }
func isWindowStart(slot uint64) bool { return (slot-1)%WindowSize == 0 }
