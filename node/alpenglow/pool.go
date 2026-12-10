package alpenglow

import (
	"bytes"
	"errors"
	"fmt"
	"sort"

	"github.com/morph-l2/go-ethereum/common"
)

// EventKind enumerates what the Pool tells the rest of the node.
type EventKind uint8

const (
	// EvBlockNotarized: the Pool holds a notarization certificate for the block.
	EvBlockNotarized EventKind = iota + 1
	// EvParentReady: the slot starts a leader window and the block is a valid
	// parent for it: the block is certified and every slot in between is skipped.
	EvParentReady
	// EvSafeToNotar: no other block can be fast-finalized in the slot, so a
	// notar-fallback vote for this block is safe.
	EvSafeToNotar
	// EvSafeToSkip: no block can be fast-finalized in the slot, so a
	// skip-fallback vote is safe.
	EvSafeToSkip
	// EvFinalized: the block is finalized, and with it all its ancestors.
	EvFinalized
	// EvNeedBlock: the block has enough votes to matter but is not stored
	// locally; it has to be repaired before SafeToNotar can be decided.
	EvNeedBlock
)

type Event struct {
	Kind EventKind
	Slot uint64
	Hash common.Hash
}

// voterVotes is what the Pool keeps from one validator in one slot (Definition 12).
type voterVotes struct {
	first         *Vote   // the first notarization or skip vote
	notarFallback []*Vote // up to three, for distinct blocks
	skipFallback  *Vote
	final         *Vote
}

func (vv *voterVotes) notarFallbackFor(hash common.Hash) *Vote {
	for _, v := range vv.notarFallback {
		if v.BlockHash == hash {
			return v
		}
	}
	return nil
}

func (vv *voterVotes) votedNotar(hash common.Hash) bool {
	return vv.first != nil && vv.first.Type == VoteNotar && vv.first.BlockHash == hash
}

func (vv *voterVotes) votedSkip() bool {
	return vv.first != nil && vv.first.Type == VoteSkip
}

type certKey struct {
	typ  CertType
	hash common.Hash
}

type slotPool struct {
	voters map[uint16]*voterVotes

	// Stake tallies. Every validator counts at most once in each.
	notar    map[common.Hash]uint64 // notarization votes per block
	notarAny map[common.Hash]uint64 // notarization or notar-fallback votes per block
	skip     uint64                 // skip votes
	skipAny  uint64                 // skip or skip-fallback votes
	final    uint64                 // finalization votes

	certs map[certKey]*Certificate

	// Each event fires once.
	notarizedSent   map[common.Hash]bool
	parentReadySent map[common.Hash]bool
	safeNotarSent   map[common.Hash]bool
	safeSkipSent    bool
	finalizedSent   bool
}

func newSlotPool() *slotPool {
	return &slotPool{
		voters:          make(map[uint16]*voterVotes),
		notar:           make(map[common.Hash]uint64),
		notarAny:        make(map[common.Hash]uint64),
		certs:           make(map[certKey]*Certificate),
		notarizedSent:   make(map[common.Hash]bool),
		parentReadySent: make(map[common.Hash]bool),
		safeNotarSent:   make(map[common.Hash]bool),
	}
}

// notarized returns the block holding a notarization certificate in the slot.
// A fast-finalization certificate implies one.
func (sp *slotPool) notarized() (common.Hash, bool) {
	for key := range sp.certs {
		if key.typ == CertNotar || key.typ == CertFastFinal {
			return key.hash, true
		}
	}
	return common.Hash{}, false
}

// certified reports whether the block holds a notarization or notar-fallback
// certificate. A notarization certificate implies a notar-fallback one.
func (sp *slotPool) certified(hash common.Hash) bool {
	return sp.certs[certKey{CertNotarFallback, hash}] != nil ||
		sp.certs[certKey{CertNotar, hash}] != nil ||
		sp.certs[certKey{CertFastFinal, hash}] != nil
}

// certifiedBlocks lists the blocks of the slot that can be a parent, in a fixed order.
func (sp *slotPool) certifiedBlocks() []common.Hash {
	seen := make(map[common.Hash]bool)
	for key := range sp.certs {
		if key.typ.forBlock() {
			seen[key.hash] = true
		}
	}
	return sortedHashes(seen)
}

func (sp *slotPool) skipped() bool { return sp.certs[certKey{typ: CertSkip}] != nil }

// Pool stores the votes and certificates of every slot above the finalized
// one, builds certificates from votes and emits the events that drive Votor.
// It is not safe for concurrent use; the engine calls it from one goroutine.
type Pool struct {
	vs    *ValidatorSet
	chain common.Hash
	self  int // index of this node's validator, or -1 for an observer

	// The root is the latest finalized block. It counts as certified, and
	// nothing at or below its slot is kept.
	rootSlot uint64
	rootHash common.Hash

	slots   map[uint64]*slotPool
	maxSlot uint64 // highest slot holding a certificate

	// parentOf returns the parent of a locally stored block.
	parentOf func(common.Hash) (common.Hash, bool)
}

func NewPool(vs *ValidatorSet, chain common.Hash, self int, rootSlot uint64, rootHash common.Hash,
	parentOf func(common.Hash) (common.Hash, bool)) *Pool {
	return &Pool{
		vs:       vs,
		chain:    chain,
		self:     self,
		rootSlot: rootSlot,
		rootHash: rootHash,
		slots:    make(map[uint64]*slotPool),
		maxSlot:  rootSlot,
		parentOf: parentOf,
	}
}

func (p *Pool) slot(s uint64) *slotPool {
	sp := p.slots[s]
	if sp == nil {
		sp = newSlotPool()
		p.slots[s] = sp
	}
	return sp
}

// Frontier is the highest slot known to be settled: the finalized slot, or a
// later one that holds a certificate. Honest validators only act in the
// leader window right after it.
func (p *Pool) Frontier() uint64 { return p.maxSlot }

// Horizon is the highest slot a vote is accepted for. It moves with the
// frontier rather than with the finalized slot, so that a long stretch
// without finality cannot make the node stop accepting votes.
func (p *Pool) Horizon() uint64 { return p.maxSlot + MaxSlotLookahead }

// Start returns the events that hold before any message arrives: the root is
// a valid parent for the leader window that follows it.
func (p *Pool) Start() []Event { return p.parentReadyAfter(p.rootSlot) }

// SetRoot moves the root to a newly finalized block and drops everything at
// or below its slot.
func (p *Pool) SetRoot(slot uint64, hash common.Hash) []Event {
	if slot <= p.rootSlot {
		return nil
	}
	p.rootSlot, p.rootHash = slot, hash
	for s := range p.slots {
		if s <= slot {
			delete(p.slots, s)
		}
	}
	if p.maxSlot < slot {
		p.maxSlot = slot
	}
	return p.parentReadyAfter(slot)
}

// AddVote stores a vote if Definition 12 allows it. It returns whether the
// vote was stored, the certificates it completed and the resulting events.
// verify is false only for the node's own votes.
func (p *Pool) AddVote(v *Vote, verify bool) (bool, []*Certificate, []Event, error) {
	// The horizon only applies to other validators' votes: the node's own
	// are always kept, or it could forget one and contradict it later.
	if v.Slot <= p.rootSlot || (verify && v.Slot > p.Horizon()) {
		return false, nil, nil, nil
	}
	if !p.vs.valid(int(v.Validator)) {
		return false, nil, nil, fmt.Errorf("vote from unknown validator %d", v.Validator)
	}
	if v.Type < VoteNotar || v.Type > VoteFinal || v.Type.forBlock() == (v.BlockHash == common.Hash{}) {
		return false, nil, nil, fmt.Errorf("malformed %s vote", v.Type)
	}

	sp := p.slot(v.Slot)
	vv := sp.voters[v.Validator]
	if vv == nil {
		vv = new(voterVotes)
	}
	switch v.Type {
	case VoteNotar, VoteSkip:
		if vv.first != nil {
			return false, nil, nil, nil
		}
	case VoteNotarFallback:
		if len(vv.notarFallback) >= 3 || vv.notarFallbackFor(v.BlockHash) != nil {
			return false, nil, nil, nil
		}
	case VoteSkipFallback:
		if vv.skipFallback != nil {
			return false, nil, nil, nil
		}
	case VoteFinal:
		if vv.final != nil {
			return false, nil, nil, nil
		}
	}
	if verify && !p.vs.Key(int(v.Validator)).Verify(signBytes(p.chain, byte(v.Type), v.Slot, v.BlockHash), v.Signature) {
		return false, nil, nil, fmt.Errorf("invalid signature on %s vote from validator %d", v.Type, v.Validator)
	}

	stake := p.vs.Stake(int(v.Validator))
	switch v.Type {
	case VoteNotar:
		sp.notar[v.BlockHash] += stake
		if vv.notarFallbackFor(v.BlockHash) == nil {
			sp.notarAny[v.BlockHash] += stake
		}
		vv.first = v
	case VoteSkip:
		sp.skip += stake
		if vv.skipFallback == nil {
			sp.skipAny += stake
		}
		vv.first = v
	case VoteNotarFallback:
		if !vv.votedNotar(v.BlockHash) {
			sp.notarAny[v.BlockHash] += stake
		}
		vv.notarFallback = append(vv.notarFallback, v)
	case VoteSkipFallback:
		if !vv.votedSkip() {
			sp.skipAny += stake
		}
		vv.skipFallback = v
	case VoteFinal:
		sp.final += stake
		vv.final = v
	}
	sp.voters[v.Validator] = vv

	var (
		certs  []*Certificate
		events []Event
	)
	for _, typ := range []CertType{CertFastFinal, CertNotar, CertNotarFallback, CertSkip, CertFinal} {
		if typ.forBlock() != v.Type.forBlock() {
			continue
		}
		cert, err := p.buildCert(typ, v.Slot, v.BlockHash)
		if err != nil {
			return true, certs, events, err
		}
		if cert != nil {
			certs = append(certs, cert)
			events = append(events, p.storeCert(cert)...)
		}
	}
	events = append(events, p.fallbackEvents(v.Slot)...)
	return true, certs, events, nil
}

// buildCert aggregates the stored votes into a certificate of the given type
// once they reach its threshold (Table 6). It returns nil if the threshold is
// not reached or the Pool already holds an equivalent certificate.
func (p *Pool) buildCert(typ CertType, slot uint64, hash common.Hash) (*Certificate, error) {
	sp := p.slots[slot]
	if !typ.forBlock() {
		hash = common.Hash{}
	}
	var stake uint64
	switch typ {
	case CertFastFinal:
		stake = sp.notar[hash]
	case CertNotar:
		if sp.certs[certKey{CertFastFinal, hash}] != nil {
			return nil, nil
		}
		stake = sp.notar[hash]
	case CertNotarFallback:
		if sp.certified(hash) {
			return nil, nil
		}
		stake = sp.notarAny[hash]
	case CertSkip:
		stake = sp.skipAny
	case CertFinal:
		stake = sp.final
	}
	if sp.certs[certKey{typ, hash}] != nil || !p.vs.atLeast(stake, typ.threshold()) {
		return nil, nil
	}

	cert := &Certificate{Type: typ, Slot: slot, BlockHash: hash, Signers: newBitmap(p.vs.Len())}
	_, fallbackType := typ.voteTypes()
	if fallbackType != 0 {
		cert.Fallback = newBitmap(p.vs.Len())
	}
	var sigs [][]byte
	for idx, vv := range sp.voters {
		switch typ {
		case CertFastFinal, CertNotar, CertNotarFallback:
			if vv.votedNotar(hash) {
				bitmap(cert.Signers).set(int(idx))
				sigs = append(sigs, vv.first.Signature)
			} else if fb := vv.notarFallbackFor(hash); fb != nil && typ == CertNotarFallback {
				bitmap(cert.Fallback).set(int(idx))
				sigs = append(sigs, fb.Signature)
			}
		case CertSkip:
			if vv.votedSkip() {
				bitmap(cert.Signers).set(int(idx))
				sigs = append(sigs, vv.first.Signature)
			} else if vv.skipFallback != nil {
				bitmap(cert.Fallback).set(int(idx))
				sigs = append(sigs, vv.skipFallback.Signature)
			}
		case CertFinal:
			if vv.final != nil {
				bitmap(cert.Signers).set(int(idx))
				sigs = append(sigs, vv.final.Signature)
			}
		}
	}
	sig, err := AggregateSignatures(sigs)
	if err != nil {
		return nil, fmt.Errorf("aggregate %s certificate for slot %d: %w", typ, slot, err)
	}
	cert.Signature = sig
	return cert, nil
}

// AddCert stores a certificate received from another node. It returns whether
// the certificate was new and the resulting events.
func (p *Pool) AddCert(c *Certificate) (bool, []Event, error) {
	if c.Slot <= p.rootSlot {
		return false, nil, nil
	}
	if c.Type < CertFastFinal || c.Type > CertFinal || c.Type.forBlock() == (c.BlockHash == common.Hash{}) {
		return false, nil, fmt.Errorf("malformed %s certificate", c.Type)
	}
	if sp := p.slots[c.Slot]; sp != nil && sp.certs[certKey{c.Type, c.BlockHash}] != nil {
		return false, nil, nil
	}
	if err := p.verifyCert(c); err != nil {
		return false, nil, err
	}
	return true, p.storeCert(c), nil
}

func (p *Pool) verifyCert(c *Certificate) error {
	primary, fallback := c.Type.voteTypes()
	if len(c.Signers) != p.vs.bitmapLen() {
		return errors.New("certificate signer bitmap has the wrong length")
	}
	if fallback == 0 && len(c.Fallback) != 0 {
		return fmt.Errorf("%s certificate must not carry fallback signers", c.Type)
	}
	if fallback != 0 && len(c.Fallback) != p.vs.bitmapLen() {
		return errors.New("certificate fallback bitmap has the wrong length")
	}
	var (
		stake uint64
		keys  [2][]*PublicKey
	)
	for i := 0; i < len(c.Signers)*8; i++ {
		inSigners, inFallback := bitmap(c.Signers).has(i), bitmap(c.Fallback).has(i)
		if !inSigners && !inFallback {
			continue
		}
		if !p.vs.valid(i) || (inSigners && inFallback) {
			return errors.New("certificate bitmaps are inconsistent")
		}
		stake += p.vs.Stake(i)
		if inSigners {
			keys[0] = append(keys[0], p.vs.Key(i))
		} else {
			keys[1] = append(keys[1], p.vs.Key(i))
		}
	}
	if !p.vs.atLeast(stake, c.Type.threshold()) {
		return fmt.Errorf("%s certificate for slot %d is below its stake threshold", c.Type, c.Slot)
	}
	msgs := [][]byte{
		signBytes(p.chain, byte(primary), c.Slot, c.BlockHash),
		signBytes(p.chain, byte(fallback), c.Slot, c.BlockHash),
	}
	if !VerifyAggregate(keys[:], msgs, c.Signature) {
		return fmt.Errorf("invalid signature on %s certificate for slot %d", c.Type, c.Slot)
	}
	return nil
}

// storeCert records a valid certificate and returns the events it triggers.
func (p *Pool) storeCert(c *Certificate) []Event {
	sp := p.slot(c.Slot)
	sp.certs[certKey{c.Type, c.BlockHash}] = c
	if c.Slot > p.maxSlot {
		p.maxSlot = c.Slot
	}

	var events []Event
	if c.Type == CertNotar || c.Type == CertFastFinal {
		if !sp.notarizedSent[c.BlockHash] {
			sp.notarizedSent[c.BlockHash] = true
			events = append(events, Event{EvBlockNotarized, c.Slot, c.BlockHash})
		}
	}
	// Definition 14: a block is finalized by a fast-finalization certificate,
	// or by a finalization certificate together with its notarization.
	if hash, ok := sp.notarized(); ok && !sp.finalizedSent &&
		(sp.certs[certKey{CertFastFinal, hash}] != nil || sp.certs[certKey{typ: CertFinal}] != nil) {
		sp.finalizedSent = true
		events = append(events, Event{EvFinalized, c.Slot, hash})
	}
	if c.Type != CertFinal {
		events = append(events, p.parentReadyAfter(c.Slot)...)
		// A block in the next slot may have been waiting for its parent to be certified.
		if c.Type.forBlock() && !isWindowStart(c.Slot+1) {
			events = append(events, p.fallbackEvents(c.Slot+1)...)
		}
	}
	return events
}

// parentReadyAfter re-evaluates ParentReady for the leader windows that a new
// certificate in slot t can reach: the next window, and each one after it for
// as long as the whole window in between is skipped.
func (p *Pool) parentReadyAfter(t uint64) []Event {
	var events []Event
	for s := nextWindowStart(t); s <= p.maxSlot+WindowSize; s += WindowSize {
		events = append(events, p.parentReady(s)...)
		skipped := true
		for k := s; k < s+WindowSize; k++ {
			if sp := p.slots[k]; sp == nil || !sp.skipped() {
				skipped = false
				break
			}
		}
		if !skipped {
			break
		}
	}
	return events
}

// parentReady emits ParentReady(s, b) for every certified block b such that
// all slots between b and s are skipped (Definition 15). s starts a window.
func (p *Pool) parentReady(s uint64) []Event {
	if s <= p.rootSlot {
		return nil
	}
	var events []Event
	emit := func(hash common.Hash) {
		sp := p.slot(s)
		if !sp.parentReadySent[hash] {
			sp.parentReadySent[hash] = true
			events = append(events, Event{EvParentReady, s, hash})
		}
	}
	for t := s - 1; ; t-- {
		if t == p.rootSlot {
			emit(p.rootHash)
			break
		}
		tp := p.slots[t]
		if tp == nil {
			break
		}
		for _, hash := range tp.certifiedBlocks() {
			emit(hash)
		}
		if !tp.skipped() {
			break
		}
	}
	return events
}

// Recheck re-evaluates the fallback conditions of every slot. The engine
// calls it after storing blocks, since SafeToNotar waits for the block.
func (p *Pool) Recheck() []Event {
	slots := make([]uint64, 0, len(p.slots))
	for s := range p.slots {
		slots = append(slots, s)
	}
	sort.Slice(slots, func(i, j int) bool { return slots[i] < slots[j] })
	var events []Event
	for _, s := range slots {
		events = append(events, p.fallbackEvents(s)...)
	}
	return events
}

// fallbackEvents evaluates SafeToNotar and SafeToSkip for a slot (Definition 16).
// Both only apply once this node has cast its notarization or skip vote there.
func (p *Pool) fallbackEvents(s uint64) []Event {
	sp := p.slots[s]
	if sp == nil || p.self < 0 {
		return nil
	}
	own := sp.voters[uint16(p.self)]
	if own == nil || own.first == nil {
		return nil
	}

	var (
		events   []Event
		sumNotar uint64
		maxNotar uint64
	)
	for _, hash := range sortedHashes(sp.notar) {
		notar := sp.notar[hash]
		sumNotar += notar
		if notar > maxNotar {
			maxNotar = notar
		}
		if sp.safeNotarSent[hash] || own.votedNotar(hash) {
			continue
		}
		if !p.vs.atLeast(notar, 40) && !(p.vs.atLeast(sp.skip+notar, 60) && p.vs.atLeast(notar, 20)) {
			continue
		}
		// The block has to be stored before the event is emitted. Until it
		// is, every evaluation asks for it again: the request may have failed.
		parent, ok := p.parentOf(hash)
		if !ok {
			events = append(events, Event{EvNeedBlock, s, hash})
			continue
		}
		// Past the first slot of a window the parent sits in the previous
		// slot and must be certified as well.
		if !isWindowStart(s) && !p.certifiedAt(s-1, parent) {
			continue
		}
		sp.safeNotarSent[hash] = true
		events = append(events, Event{EvSafeToNotar, s, hash})
	}
	if !sp.safeSkipSent && !own.votedSkip() && p.vs.atLeast(sp.skip+sumNotar-maxNotar, 40) {
		sp.safeSkipSent = true
		events = append(events, Event{EvSafeToSkip, s, common.Hash{}})
	}
	return events
}

func (p *Pool) certifiedAt(slot uint64, hash common.Hash) bool {
	if slot == p.rootSlot {
		return hash == p.rootHash
	}
	sp := p.slots[slot]
	return sp != nil && sp.certified(hash)
}

// FinalityProof returns the certificates that prove the slot's finalization.
func (p *Pool) FinalityProof(slot uint64) []*Certificate {
	sp := p.slots[slot]
	if sp == nil {
		return nil
	}
	hash, ok := sp.notarized()
	if !ok {
		return nil
	}
	if fast := sp.certs[certKey{CertFastFinal, hash}]; fast != nil {
		return []*Certificate{fast}
	}
	notar, final := sp.certs[certKey{CertNotar, hash}], sp.certs[certKey{typ: CertFinal}]
	if notar == nil || final == nil {
		return nil
	}
	return []*Certificate{notar, final}
}

// Certificates returns every stored certificate, lowest slot first.
func (p *Pool) Certificates() []*Certificate {
	var certs []*Certificate
	for _, sp := range p.slots {
		for _, c := range sp.certs {
			certs = append(certs, c)
		}
	}
	sort.Slice(certs, func(i, j int) bool {
		a, b := certs[i], certs[j]
		if a.Slot != b.Slot {
			return a.Slot < b.Slot
		}
		if a.Type != b.Type {
			return a.Type < b.Type
		}
		return bytes.Compare(a.BlockHash[:], b.BlockHash[:]) < 0
	})
	return certs
}

// OwnVotesAt returns the votes this node has cast in a slot.
func (p *Pool) OwnVotesAt(slot uint64) []*Vote {
	sp := p.slots[slot]
	if sp == nil || p.self < 0 {
		return nil
	}
	vv := sp.voters[uint16(p.self)]
	if vv == nil {
		return nil
	}
	var votes []*Vote
	for _, v := range append([]*Vote{vv.first, vv.skipFallback, vv.final}, vv.notarFallback...) {
		if v != nil {
			votes = append(votes, v)
		}
	}
	return votes
}

// OwnVotes returns every vote this node has cast above the root, lowest slot first.
func (p *Pool) OwnVotes() []*Vote {
	var votes []*Vote
	for slot := range p.slots {
		votes = append(votes, p.OwnVotesAt(slot)...)
	}
	sort.Slice(votes, func(i, j int) bool {
		if votes[i].Slot != votes[j].Slot {
			return votes[i].Slot < votes[j].Slot
		}
		return votes[i].Type < votes[j].Type
	})
	return votes
}

func sortedHashes[V any](m map[common.Hash]V) []common.Hash {
	hashes := make([]common.Hash, 0, len(m))
	for h := range m {
		hashes = append(hashes, h)
	}
	sort.Slice(hashes, func(i, j int) bool { return bytes.Compare(hashes[i][:], hashes[j][:]) < 0 })
	return hashes
}
