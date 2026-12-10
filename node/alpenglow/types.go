package alpenglow

import (
	"encoding/binary"
	"fmt"

	"github.com/morph-l2/go-ethereum/common"
)

const (
	// WindowSize is the number of consecutive slots one leader is in charge of.
	WindowSize = 4

	// MaxSlotLookahead bounds how far past the frontier (the highest slot
	// holding a certificate) a vote may be before it is ignored, so that a
	// faulty validator cannot make the node hold state for arbitrary future
	// slots. Honest votes are within one leader window of the frontier.
	MaxSlotLookahead = 4096
)

type VoteType uint8

const (
	VoteNotar VoteType = iota + 1
	VoteNotarFallback
	VoteSkip
	VoteSkipFallback
	VoteFinal
)

func (t VoteType) String() string {
	switch t {
	case VoteNotar:
		return "notar"
	case VoteNotarFallback:
		return "notar-fallback"
	case VoteSkip:
		return "skip"
	case VoteSkipFallback:
		return "skip-fallback"
	case VoteFinal:
		return "final"
	}
	return fmt.Sprintf("vote(%d)", uint8(t))
}

// forBlock reports whether votes of this type name a block (the others name only a slot).
func (t VoteType) forBlock() bool { return t == VoteNotar || t == VoteNotarFallback }

type CertType uint8

const (
	CertFastFinal CertType = iota + 1
	CertNotar
	CertNotarFallback
	CertSkip
	CertFinal
)

func (t CertType) String() string {
	switch t {
	case CertFastFinal:
		return "fast-final"
	case CertNotar:
		return "notar"
	case CertNotarFallback:
		return "notar-fallback"
	case CertSkip:
		return "skip"
	case CertFinal:
		return "final"
	}
	return fmt.Sprintf("cert(%d)", uint8(t))
}

func (t CertType) forBlock() bool {
	return t == CertFastFinal || t == CertNotar || t == CertNotarFallback
}

// threshold is the percentage of stake a certificate of this type needs.
func (t CertType) threshold() uint64 {
	if t == CertFastFinal {
		return 80
	}
	return 60
}

// voteTypes returns the vote type aggregated in Signers and, for the two
// certificate types that mix votes, the one aggregated in Fallback (0 if none).
func (t CertType) voteTypes() (primary, fallback VoteType) {
	switch t {
	case CertFastFinal, CertNotar:
		return VoteNotar, 0
	case CertNotarFallback:
		return VoteNotar, VoteNotarFallback
	case CertSkip:
		return VoteSkip, VoteSkipFallback
	case CertFinal:
		return VoteFinal, 0
	}
	return 0, 0
}

// kindProposal is the signing-domain byte of a leader's block proposal. Votes
// use their VoteType, which starts at 1.
const kindProposal byte = 0

// signBytes is the message a validator signs. It commits to the chain (its
// genesis hash) so that a signature cannot be replayed on another network.
func signBytes(chain common.Hash, kind byte, slot uint64, hash common.Hash) []byte {
	out := make([]byte, 0, 2*common.HashLength+9)
	out = append(out, chain[:]...)
	out = append(out, kind)
	out = binary.BigEndian.AppendUint64(out, slot)
	return append(out, hash[:]...)
}

// Vote is a single validator's vote. BlockHash is zero unless Type.forBlock().
type Vote struct {
	Type      VoteType
	Slot      uint64
	BlockHash common.Hash
	Validator uint16
	Signature []byte
}

// Certificate proves that enough stake cast a kind of vote. Signers marks the
// validators whose primary vote is aggregated; Fallback marks those whose
// fallback vote is, and is empty for certificate types that do not mix votes.
type Certificate struct {
	Type      CertType
	Slot      uint64
	BlockHash common.Hash
	Signers   []byte
	Fallback  []byte
	Signature []byte
}

// Proposal is a leader's block for a slot. The signature covers the slot and
// the block hash, which every receiver recomputes from Payload.
type Proposal struct {
	Slot      uint64
	Payload   []byte
	Signature []byte
}

// RepairRequest asks for the block with the given hash and up to Max-1 of its
// ancestors.
type RepairRequest struct {
	Hash common.Hash
	Max  uint64
}

// RepairResponse carries a block followed by its ancestors, newest first.
type RepairResponse struct {
	Payloads [][]byte
}

// Message is one of *Vote, *Certificate, *Proposal, *RepairRequest, *RepairResponse.
type Message interface{}

type bitmap []byte

func newBitmap(n int) bitmap { return make(bitmap, (n+7)/8) }

func (b bitmap) set(i int) { b[i/8] |= 1 << (i % 8) }

func (b bitmap) has(i int) bool { return i/8 < len(b) && b[i/8]&(1<<(i%8)) != 0 }
