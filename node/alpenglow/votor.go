package alpenglow

import (
	"sort"

	"github.com/morph-l2/go-ethereum/common"
)

// BlockInfo is what Votor needs to know about a proposed block.
type BlockInfo struct {
	Slot   uint64
	Hash   common.Hash
	Parent common.Hash
}

// VotorEnv is how Votor acts on the outside world.
type VotorEnv interface {
	// CastVote signs and broadcasts a vote of this node.
	CastVote(typ VoteType, slot uint64, hash common.Hash)
	// ScheduleTimeouts arranges an OnTimeout call for every slot of the
	// leader window starting at firstSlot.
	ScheduleTimeouts(firstSlot uint64)
	// PrepareBlock validates and executes a block that Votor is about to
	// notarize. It returns false if the block is invalid or cannot be
	// executed yet; Votor asks again whenever it revisits pending blocks.
	PrepareBlock(b BlockInfo) bool
}

// slotState is the Votor state of one slot (Definition 18).
type slotState struct {
	parentReady []common.Hash        // ParentReady(hash)
	voted       bool                 // Voted: cast a notarization or skip vote
	votedNotar  *common.Hash         // VotedNotar(hash)
	notarized   map[common.Hash]bool // BlockNotarized(hash)
	itsOver     bool                 // ItsOver: cast the finalization vote
	badWindow   bool                 // BadWindow: cast a skip, skip-fallback or notar-fallback vote
	pending     *BlockInfo           // pendingBlocks[s]
}

// Votor decides this validator's votes. It is a direct transcription of
// Algorithms 1 and 2 of the Alpenglow paper, and like them single-threaded.
type Votor struct {
	env   VotorEnv
	state map[uint64]*slotState

	// Slots below root are finalized and forgotten.
	root uint64
	// Leader windows, by first slot, whose timeouts have been scheduled.
	scheduled map[uint64]bool
}

func NewVotor(env VotorEnv, root uint64) *Votor {
	return &Votor{env: env, state: make(map[uint64]*slotState), root: root, scheduled: make(map[uint64]bool)}
}

func (v *Votor) slot(s uint64) *slotState {
	st := v.state[s]
	if st == nil {
		st = &slotState{notarized: make(map[common.Hash]bool)}
		v.state[s] = st
	}
	return st
}

// Restore replays a vote this node cast before a restart, so that the node
// goes on voting in that slot exactly as if it had never stopped.
func (v *Votor) Restore(vote *Vote) {
	if vote.Slot <= v.root {
		return
	}
	st := v.slot(vote.Slot)
	switch vote.Type {
	case VoteNotar:
		hash := vote.BlockHash
		st.voted, st.votedNotar = true, &hash
	case VoteSkip:
		st.voted, st.badWindow = true, true
	case VoteNotarFallback, VoteSkipFallback:
		st.badWindow = true
	case VoteFinal:
		st.itsOver = true
	}
}

// EnsureTimeouts schedules the timeouts of the leader window starting at
// first, once. A window normally gets them when its parent becomes ready
// (Definition 17); the engine also asks for them when the node finds itself
// in the middle of a window it never saw the start of, after a restart or
// after catching up, so that the rest of that window can still be skipped.
func (v *Votor) EnsureTimeouts(first uint64) {
	if !v.scheduled[first] {
		v.scheduled[first] = true
		v.env.ScheduleTimeouts(first)
	}
}

// HasVoted reports whether the node has cast its notarization or skip vote in the slot.
func (v *Votor) HasVoted(s uint64) bool { return v.slot(s).voted }

// ParentReady returns the blocks the leader of the window starting at s may build on.
func (v *Votor) ParentReady(s uint64) []common.Hash { return v.slot(s).parentReady }

// Prune forgets the slots below the finalized one. The finalized slot itself
// is kept: the next block in its window is only notarized if this node
// notarized its parent there.
func (v *Votor) Prune(root uint64) {
	if root <= v.root {
		return
	}
	v.root = root
	for s := range v.state {
		if s < root {
			delete(v.state, s)
		}
	}
	// A block still waiting in the finalized slot must not be voted on anymore.
	if st := v.state[root]; st != nil {
		st.pending = nil
	}
	for first := range v.scheduled {
		if windowEnd(first) < root {
			delete(v.scheduled, first)
		}
	}
}

// OnBlock handles Block(s, hash, parent): the first block received for a slot.
func (v *Votor) OnBlock(b BlockInfo) {
	if b.Slot <= v.root {
		return
	}
	if v.tryNotar(b) {
		v.CheckPendingBlocks()
	} else if st := v.slot(b.Slot); !st.voted {
		st.pending = &b
	}
}

// OnTimeout handles Timeout(s).
func (v *Votor) OnTimeout(s uint64) {
	if s <= v.root {
		return
	}
	if !v.slot(s).voted {
		v.trySkipWindow(s)
	}
}

// OnBlockNotarized handles BlockNotarized(s, hash).
func (v *Votor) OnBlockNotarized(s uint64, hash common.Hash) {
	if s <= v.root {
		return
	}
	v.slot(s).notarized[hash] = true
	v.tryFinal(s, hash)
}

// OnParentReady handles ParentReady(s, hash).
func (v *Votor) OnParentReady(s uint64, hash common.Hash) {
	if s <= v.root {
		return
	}
	st := v.slot(s)
	st.parentReady = append(st.parentReady, hash)
	v.CheckPendingBlocks()
	v.EnsureTimeouts(s) // start the timers for all slots in this window
}

// OnSafeToNotar handles SafeToNotar(s, hash).
func (v *Votor) OnSafeToNotar(s uint64, hash common.Hash) {
	if s <= v.root {
		return
	}
	v.trySkipWindow(s)
	if st := v.slot(s); !st.itsOver {
		v.env.CastVote(VoteNotarFallback, s, hash)
		st.badWindow = true
	}
}

// OnSafeToSkip handles SafeToSkip(s).
func (v *Votor) OnSafeToSkip(s uint64) {
	if s <= v.root {
		return
	}
	v.trySkipWindow(s)
	if st := v.slot(s); !st.itsOver {
		v.env.CastVote(VoteSkipFallback, s, common.Hash{})
		st.badWindow = true
	}
}

// tryNotar casts the notarization vote for a block if its parent is settled:
// in the first slot of a window the parent must be ParentReady, in the other
// slots it must be the block this node notarized in the previous slot.
func (v *Votor) tryNotar(b BlockInfo) bool {
	if b.Slot <= v.root {
		return false
	}
	st := v.slot(b.Slot)
	if st.voted {
		return false
	}
	if isWindowStart(b.Slot) {
		if !containsHash(st.parentReady, b.Parent) {
			return false
		}
	} else if prev := v.slot(b.Slot - 1); prev.votedNotar == nil || *prev.votedNotar != b.Parent {
		return false
	}
	if !v.env.PrepareBlock(b) {
		return false
	}
	v.env.CastVote(VoteNotar, b.Slot, b.Hash)
	st.voted = true
	st.votedNotar = &b.Hash
	st.pending = nil
	v.tryFinal(b.Slot, b.Hash)
	return true
}

// tryFinal casts the finalization vote once the block this node notarized
// holds a notarization certificate, unless the node cast a vote in the slot
// that is incompatible with finalizing it.
func (v *Votor) tryFinal(s uint64, hash common.Hash) {
	st := v.slot(s)
	if st.itsOver || st.badWindow || !st.notarized[hash] || st.votedNotar == nil || *st.votedNotar != hash {
		return
	}
	v.env.CastVote(VoteFinal, s, common.Hash{})
	st.itsOver = true
}

// trySkipWindow casts a skip vote in every slot of the window that this node
// has not voted in yet.
func (v *Votor) trySkipWindow(s uint64) {
	for k := windowStart(s); k <= windowEnd(s); k++ {
		if k <= v.root {
			continue
		}
		if st := v.slot(k); !st.voted {
			v.env.CastVote(VoteSkip, k, common.Hash{})
			st.voted = true
			st.badWindow = true
			st.pending = nil
		}
	}
}

// CheckPendingBlocks retries the notarization of the blocks whose parent was
// not settled when they arrived, lowest slot first.
func (v *Votor) CheckPendingBlocks() {
	var slots []uint64
	for s, st := range v.state {
		if st.pending != nil {
			slots = append(slots, s)
		}
	}
	sort.Slice(slots, func(i, j int) bool { return slots[i] < slots[j] })
	for _, s := range slots {
		if st := v.state[s]; st != nil && st.pending != nil {
			v.tryNotar(*st.pending)
		}
	}
}

func containsHash(hashes []common.Hash, h common.Hash) bool {
	for _, x := range hashes {
		if x == h {
			return true
		}
	}
	return false
}
