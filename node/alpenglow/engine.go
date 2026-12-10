package alpenglow

import (
	"encoding/binary"
	"errors"
	"fmt"
	"math/rand"
	"sync/atomic"
	"time"

	"github.com/morph-l2/go-ethereum/common"
	"github.com/morph-l2/go-ethereum/rlp"
	tmlog "github.com/tendermint/tendermint/libs/log"
)

// ErrNotReady is wrapped by Executor.ValidateBlock and Executor.ApplyBlock
// when a block cannot be judged or executed yet — the node has not synced the
// L1 data it refers to, or the execution layer cannot be reached. The engine
// tries again later. Any other error means the block is invalid.
var ErrNotReady = errors.New("not ready")

// Executor is the execution layer as the consensus sees it. Blocks are opaque
// payloads identified by their hash; only the executor looks inside.
type Executor interface {
	GenesisHash() (common.Hash, error)
	// HasBlock reports whether the block has been executed and stored.
	HasBlock(hash common.Hash) bool
	// BuildBlock assembles a new block on top of an executed parent.
	BuildBlock(parent common.Hash) (payload []byte, err error)
	// DecodeBlock returns a block's identity. It must only accept a payload
	// that is the one canonical encoding of the block with that hash, so
	// that a hash never stands for two different payloads.
	DecodeBlock(payload []byte) (hash, parent common.Hash, number uint64, err error)
	// ValidateBlock runs the checks that execution alone does not cover and
	// that a validator must make before voting for a block. The parent must
	// have been executed.
	ValidateBlock(payload []byte) error
	// ApplyBlock executes a block and makes it the head. The parent must
	// have been executed.
	ApplyBlock(payload []byte) error
	// GetBlock returns the payload of an executed block.
	GetBlock(hash common.Hash) (payload []byte, err error)
}

// Network delivers messages to peers. Incoming messages go to Engine.Deliver.
// Sending must not block.
type Network interface {
	// Broadcast sends to every peer except the named one (none if empty).
	Broadcast(msg Message, except string)
	Send(peer string, msg Message)
	Peers() []string
	// Disconnect drops a peer that sent something provably wrong.
	Disconnect(peer string, reason error)
}

// StateStore persists the little state the engine needs across restarts.
type StateStore interface {
	ReadAlpenglow(key string) []byte
	WriteAlpenglow(key string, value []byte) error
	DeleteAlpenglow(key string) error
}

type Config struct {
	// BlockTime is the interval between the blocks of a leader window.
	BlockTime time.Duration
	// Timeout is how long a node waits, on top of the block times, for a
	// leader's block before it votes to skip the slot.
	Timeout time.Duration
	// Standstill is how long finality may stall before the node
	// re-broadcasts its certificates and votes.
	Standstill time.Duration
}

func DefaultConfig() Config {
	return Config{
		BlockTime:  400 * time.Millisecond,
		Timeout:    1200 * time.Millisecond,
		Standstill: 10 * time.Second,
	}
}

const (
	tickInterval    = 250 * time.Millisecond
	repairRetry     = time.Second
	repairGiveUp    = time.Minute
	applyBackoff    = time.Second
	maxRepairBlocks = 64
	maxRepairBytes  = 8 << 20
	// maxRepairPerTick bounds the repair requests served to one peer per
	// tick: each one costs execution-layer reads on the consensus goroutine.
	maxRepairPerTick = 4
	// proposalLookahead is how far past the frontier a proposal may be. A
	// leader only proposes in the window right after the frontier; the
	// second window absorbs certificates that are still on their way here.
	proposalLookahead = 2 * WindowSize

	storeKeyRoot     = "root"
	storeKeyVoted    = "highwater"
	storeKeyProposed = "proposed"
)

func voteKey(slot uint64) string { return fmt.Sprintf("votes/%d", slot) }

// Root is the latest finalized block together with the certificates that
// prove its finalization (none for the genesis block).
type Root struct {
	Slot   uint64
	Hash   common.Hash
	Number uint64
	Proof  []*Certificate
}

type block struct {
	hash    common.Hash
	parent  common.Hash
	number  uint64
	slot    uint64 // the slot it was proposed in; 0 if it was fetched by hash
	payload []byte
	seen    time.Time
	applied bool // known to be executed
}

type wantedBlock struct {
	since time.Time
	asked time.Time
}

type produceJob struct {
	slot   uint64
	parent common.Hash
}

// Engine runs Alpenglow for one node. A node with a validator key votes and
// produces blocks; a node without one only follows the chain, applying blocks
// once they are finalized.
//
// All state is owned by a single goroutine. Everything that happens to the
// engine — a message, a timer, a new peer — is posted to that goroutine.
type Engine struct {
	cfg    Config
	vs     *ValidatorSet
	chain  common.Hash
	key    *SecretKey
	self   int
	exec   Executor
	net    Network
	store  StateStore
	logger tmlog.Logger

	pool  *Pool
	votor *Votor // nil for an observer

	blocks    map[common.Hash]*block
	slotBlock map[uint64]common.Hash    // the first block proposed in each slot
	known     map[common.Hash]bool      // blocks not stored here that the execution layer has
	invalid   map[common.Hash]bool      // blocks this node will not vote for
	failed    map[common.Hash]time.Time // when a block last failed to execute
	wanted    map[common.Hash]*wantedBlock

	root         Root
	rootSnapshot atomic.Pointer[Root]
	pendingFinal *Event // the highest finalized block not applied yet
	lastProgress time.Time

	// What the node must remember across restarts so that it never
	// contradicts itself. Each is stored before anything is sent.
	votedUpTo    uint64 // highest slot holding a stored vote of this node
	proposedUpTo uint64 // highest slot this node proposed a block in

	producing    uint64      // first slot of the window this node is producing
	retryProduce *produceJob // a block that could not be built yet
	paused       bool        // see PauseApply
	repairServed map[string]int

	queue []Event
	inbox chan func()
	quit  chan struct{}
	done  chan struct{}
}

// NewEngine creates an engine. key may be nil for an observer; a key that is
// not in the validator set makes the node an observer as well.
func NewEngine(cfg Config, vs *ValidatorSet, key *SecretKey, exec Executor, store StateStore, logger tmlog.Logger) (*Engine, error) {
	genesis, err := exec.GenesisHash()
	if err != nil {
		return nil, fmt.Errorf("read genesis block: %w", err)
	}
	e := &Engine{
		cfg:          cfg,
		vs:           vs,
		chain:        genesis,
		self:         -1,
		exec:         exec,
		store:        store,
		logger:       logger.With("module", "alpenglow"),
		blocks:       make(map[common.Hash]*block),
		slotBlock:    make(map[uint64]common.Hash),
		known:        make(map[common.Hash]bool),
		invalid:      make(map[common.Hash]bool),
		failed:       make(map[common.Hash]time.Time),
		wanted:       make(map[common.Hash]*wantedBlock),
		repairServed: make(map[string]int),
		root:         Root{Hash: genesis},
		inbox:        make(chan func(), 4096),
		quit:         make(chan struct{}),
		done:         make(chan struct{}),
	}
	if raw := store.ReadAlpenglow(storeKeyRoot); len(raw) > 0 {
		if err := rlp.DecodeBytes(raw, &e.root); err != nil {
			return nil, fmt.Errorf("decode stored finalized block: %w", err)
		}
	}
	if exec.HasBlock(e.root.Hash) {
		e.known[e.root.Hash] = true
	} else {
		// The execution layer lost blocks it had (it crashed before
		// persisting them, or its data was replaced). They are fetched from
		// peers again as soon as something needs them.
		e.logger.Error("execution layer does not have the finalized block, it will be fetched from peers",
			"slot", e.root.Slot, "hash", e.root.Hash)
	}
	e.votedUpTo = readSlot(store, storeKeyVoted)
	e.proposedUpTo = readSlot(store, storeKeyProposed)
	if key != nil {
		if e.self = vs.IndexOf(key.PublicKey()); e.self >= 0 {
			e.key = key
		} else {
			e.logger.Error("validator key is not in the validator set, running as an observer")
		}
	}
	root := e.root
	e.rootSnapshot.Store(&root)
	e.pool = NewPool(vs, e.chain, e.self, e.root.Slot, e.root.Hash, e.parentOf)
	if e.self >= 0 {
		e.votor = NewVotor(e, e.root.Slot)
		if err := e.restoreVotes(); err != nil {
			return nil, err
		}
	}
	return e, nil
}

func readSlot(store StateStore, key string) uint64 {
	if raw := store.ReadAlpenglow(key); len(raw) == 8 {
		return binary.BigEndian.Uint64(raw)
	}
	return 0
}

// restoreVotes replays the votes this node cast above the finalized slot
// before it stopped. Without them the node could vote differently in a slot
// it already voted in; and if every validator forgot its votes at once, the
// slots they were voting in could never be certified again.
func (e *Engine) restoreVotes() error {
	restored := 0
	for slot := e.root.Slot + 1; slot <= e.votedUpTo; slot++ {
		raw := e.store.ReadAlpenglow(voteKey(slot))
		if len(raw) == 0 {
			continue
		}
		var votes []*Vote
		if err := rlp.DecodeBytes(raw, &votes); err != nil {
			return fmt.Errorf("decode stored votes of slot %d: %w", slot, err)
		}
		for _, vote := range votes {
			if int(vote.Validator) != e.self || vote.Slot != slot {
				continue // stored under another validator key
			}
			added, _, events, err := e.pool.AddVote(vote, false)
			if err != nil {
				return fmt.Errorf("restore stored vote of slot %d: %w", slot, err)
			}
			if added {
				e.votor.Restore(vote)
				e.queue = append(e.queue, events...)
				restored++
			}
		}
	}
	if restored > 0 {
		e.logger.Info("restored own votes above the finalized slot", "votes", restored, "upToSlot", e.votedUpTo)
	}
	return nil
}

// SetNetwork must be called before Start.
func (e *Engine) SetNetwork(net Network) { e.net = net }

func (e *Engine) Start() error {
	if e.net == nil {
		return errors.New("alpenglow: network is not set")
	}
	e.logger.Info("alpenglow started",
		"validators", e.vs.Len(), "validatorIndex", e.self,
		"finalizedSlot", e.root.Slot, "finalizedBlock", e.root.Number,
		"blockTime", e.cfg.BlockTime, "timeout", e.cfg.Timeout)
	e.lastProgress = time.Now()
	go e.loop()
	e.post(func() {
		e.queue = append(e.queue, e.pool.Start()...)
		e.ensureWindowTimeouts()
	})
	return nil
}

func (e *Engine) Stop() {
	close(e.quit)
	<-e.done
}

// IsValidator reports whether this node votes, i.e. holds a key of the validator set.
func (e *Engine) IsValidator() bool { return e.self >= 0 }

// Finalized returns the latest finalized block. It is safe to call from any goroutine.
func (e *Engine) Finalized() Root { return *e.rootSnapshot.Load() }

// Deliver hands the engine a message received from a peer.
func (e *Engine) Deliver(peer string, msg Message) {
	e.post(func() { e.handle(peer, msg) })
}

// PeerAdded tells the engine about a new peer, which is then brought up to date.
func (e *Engine) PeerAdded(peer string) {
	e.post(func() { e.resync(peer) })
}

// PauseApply keeps the engine from executing blocks until ResumeApply. The
// node's L1 derivation calls it while it rewrites the execution layer's
// chain, so that the two do not write to it at the same time. It returns
// once the engine has stopped.
func (e *Engine) PauseApply() {
	paused := make(chan struct{})
	e.post(func() {
		e.paused = true
		close(paused)
	})
	select {
	case <-paused:
	case <-e.quit:
	}
}

func (e *Engine) ResumeApply() {
	e.post(func() {
		e.paused = false
		// The execution layer's chain may have changed underneath.
		e.known = make(map[common.Hash]bool)
		for _, b := range e.blocks {
			b.applied = false
		}
		e.retryBlocked()
	})
}

func (e *Engine) post(fn func()) {
	select {
	case e.inbox <- fn:
	case <-e.quit:
	}
}

func (e *Engine) after(d time.Duration, fn func()) {
	time.AfterFunc(d, func() { e.post(fn) })
}

func (e *Engine) loop() {
	defer close(e.done)
	tick := time.NewTicker(tickInterval)
	defer tick.Stop()
	for {
		select {
		case fn := <-e.inbox:
			fn()
		case <-tick.C:
			e.onTick()
		case <-e.quit:
			return
		}
		e.drain()
	}
}

// drain dispatches the Pool's events until none is left. Handling an event
// may cast votes, which may complete certificates, which queue more events.
func (e *Engine) drain() {
	for len(e.queue) > 0 {
		ev := e.queue[0]
		e.queue = e.queue[1:]
		switch ev.Kind {
		case EvFinalized:
			if e.pendingFinal == nil || ev.Slot > e.pendingFinal.Slot {
				e.pendingFinal = &ev
			}
			e.advanceFinal()
		case EvNeedBlock:
			e.want(ev.Hash)
		case EvParentReady:
			if e.votor != nil {
				e.votor.OnParentReady(ev.Slot, ev.Hash)
				e.maybeProduce(ev.Slot, ev.Hash)
			}
		case EvBlockNotarized:
			if e.votor != nil {
				e.votor.OnBlockNotarized(ev.Slot, ev.Hash)
			}
		case EvSafeToNotar:
			if e.votor != nil {
				e.votor.OnSafeToNotar(ev.Slot, ev.Hash)
			}
		case EvSafeToSkip:
			if e.votor != nil {
				e.votor.OnSafeToSkip(ev.Slot)
			}
		}
	}
}

func (e *Engine) onTick() {
	now := time.Now()
	e.repairServed = make(map[string]int)
	for hash, w := range e.wanted {
		switch {
		case e.blocks[hash] != nil || now.Sub(w.since) > repairGiveUp:
			// Whoever still needs the block asks for it again.
			delete(e.wanted, hash)
		case now.Sub(w.asked) >= repairRetry:
			e.askRepair(hash)
		}
	}
	if job := e.retryProduce; job != nil {
		e.retryProduce = nil
		e.produce(job.slot, job.parent)
	}
	e.retryBlocked()
	if now.Sub(e.lastProgress) >= e.cfg.Standstill {
		e.lastProgress = now
		e.logger.Info("no block finalized recently, re-broadcasting certificates and votes",
			"finalizedSlot", e.root.Slot, "peers", len(e.net.Peers()))
		e.resync("")
	}
}

// retryBlocked resumes the work that was waiting for a block.
func (e *Engine) retryBlocked() {
	e.queue = append(e.queue, e.pool.Recheck()...)
	e.advanceFinal()
	if e.votor != nil {
		e.votor.CheckPendingBlocks()
	}
}

// ---- messages ----

func (e *Engine) handle(peer string, msg Message) {
	switch m := msg.(type) {
	case *Proposal:
		e.handleProposal(peer, m)
	case *Vote:
		added, certs, events, err := e.pool.AddVote(m, true)
		if err != nil {
			// Votes are not relayed: a bad vote is the sender's own.
			e.net.Disconnect(peer, err)
		}
		if added {
			e.logger.Debug("received vote", "type", m.Type, "slot", m.Slot, "validator", m.Validator)
		}
		// Certificates, unlike votes, are passed on (Definition 13).
		for _, c := range certs {
			e.net.Broadcast(c, "")
		}
		e.queue = append(e.queue, events...)
	case *Certificate:
		added, events, err := e.pool.AddCert(m)
		if err != nil {
			// Nodes verify a certificate before passing it on.
			e.net.Disconnect(peer, err)
			return
		}
		if added {
			e.net.Broadcast(m, peer)
		}
		e.queue = append(e.queue, events...)
	case *RepairRequest:
		e.handleRepairRequest(peer, m)
	case *RepairResponse:
		e.handleRepairResponse(peer, m)
	}
}

func (e *Engine) handleProposal(peer string, p *Proposal) {
	if p.Slot <= e.root.Slot || p.Slot > e.pool.Frontier()+proposalLookahead {
		return
	}
	// Only the first block of a slot is voted on. Another block of the same
	// slot is fetched by hash if it ever gathers enough votes to matter.
	if _, seen := e.slotBlock[p.Slot]; seen {
		return
	}
	hash, parent, number, err := e.exec.DecodeBlock(p.Payload)
	if err != nil {
		e.net.Disconnect(peer, fmt.Errorf("proposal for slot %d: %w", p.Slot, err))
		return
	}
	leader := e.vs.Leader(e.chain, p.Slot)
	if !e.vs.Key(leader).Verify(signBytes(e.chain, kindProposal, p.Slot, hash), p.Signature) {
		e.net.Disconnect(peer, fmt.Errorf("proposal for slot %d is not signed by its leader", p.Slot))
		return
	}
	e.acceptProposal(peer, p, hash, parent, number)
}

func (e *Engine) acceptProposal(from string, p *Proposal, hash, parent common.Hash, number uint64) {
	e.storeBlock(hash, parent, number, p.Slot, p.Payload)
	e.slotBlock[p.Slot] = hash
	e.net.Broadcast(p, from)
	e.logger.Debug("block proposed", "slot", p.Slot, "number", number, "hash", hash)
	if e.votor != nil {
		e.votor.OnBlock(BlockInfo{Slot: p.Slot, Hash: hash, Parent: parent})
	}
	e.retryBlocked()
}

func (e *Engine) storeBlock(hash, parent common.Hash, number, slot uint64, payload []byte) {
	if b := e.blocks[hash]; b == nil {
		e.blocks[hash] = &block{hash: hash, parent: parent, number: number, slot: slot, payload: payload, seen: time.Now()}
	} else if b.slot == 0 {
		b.slot = slot
	}
	delete(e.wanted, hash)
}

func (e *Engine) parentOf(hash common.Hash) (common.Hash, bool) {
	if b := e.blocks[hash]; b != nil {
		return b.parent, true
	}
	return common.Hash{}, false
}

// ---- execution ----

// hasBlock asks the execution layer whether it has a block and remembers a
// positive answer.
func (e *Engine) hasBlock(hash common.Hash) bool {
	if b := e.blocks[hash]; b != nil {
		if !b.applied && e.exec.HasBlock(hash) {
			b.applied = true
		}
		return b.applied
	}
	if !e.known[hash] && e.exec.HasBlock(hash) {
		e.known[hash] = true
	}
	return e.known[hash]
}

// ensureApplied executes the block and every ancestor the execution layer is
// missing, oldest first. With validate set, the block itself must also pass
// the pre-vote checks, whether or not the execution layer already has it;
// its ancestors are certified and are not re-checked. It returns false if a
// block is missing (it is then requested from peers), invalid, or could not
// be executed.
func (e *Engine) ensureApplied(hash common.Hash, validate bool) bool {
	if e.paused || (validate && e.invalid[hash]) {
		return false
	}
	// Collect the blocks to execute by walking the stored chain, without
	// asking the execution layer about every block on the way: a node that
	// is catching up holds a long chain here and walks it often.
	var chain []*block
	for h := hash; ; {
		b := e.blocks[h]
		if b == nil {
			if e.hasBlock(h) {
				break
			}
			e.want(h)
			return false
		}
		if b.applied {
			break
		}
		chain = append(chain, b)
		h = b.parent
	}
	apply := func(b *block) error {
		if e.hasBlock(b.hash) {
			return nil
		}
		if at, ok := e.failed[b.hash]; ok && time.Since(at) < applyBackoff {
			return fmt.Errorf("%w: failed moments ago", ErrNotReady)
		}
		if err := e.exec.ApplyBlock(b.payload); err != nil {
			e.failed[b.hash] = time.Now()
			e.logger.Error("failed to execute block", "number", b.number, "hash", b.hash, "err", err)
			return err
		}
		b.applied = true
		return nil
	}
	for i := len(chain) - 1; i >= 1; i-- {
		if apply(chain[i]) != nil {
			return false
		}
	}
	if validate {
		b := e.blocks[hash]
		if b == nil {
			return false
		}
		if err := e.exec.ValidateBlock(b.payload); err != nil {
			if errors.Is(err, ErrNotReady) {
				e.logger.Debug("cannot validate proposed block yet", "number", b.number, "hash", hash, "err", err)
			} else {
				e.logger.Error("proposed block failed validation, not voting for it", "number", b.number, "hash", hash, "err", err)
				e.invalid[hash] = true
			}
			return false
		}
	}
	if len(chain) > 0 {
		if err := apply(chain[0]); err != nil {
			if validate && !errors.Is(err, ErrNotReady) {
				e.invalid[hash] = true
			}
			return false
		}
	}
	return true
}

// PrepareBlock implements VotorEnv.
func (e *Engine) PrepareBlock(b BlockInfo) bool { return e.ensureApplied(b.Hash, true) }

// advanceFinal moves the root to the highest finalized block once that block
// and its ancestors are executed.
func (e *Engine) advanceFinal() {
	pf := e.pendingFinal
	if pf == nil {
		return
	}
	if pf.Slot <= e.root.Slot {
		e.pendingFinal = nil
		return
	}
	if !e.ensureApplied(pf.Hash, false) {
		return
	}
	e.pendingFinal = nil

	old := e.root
	root := Root{Slot: pf.Slot, Hash: pf.Hash, Number: e.blockNumber(pf.Hash), Proof: e.pool.FinalityProof(pf.Slot)}
	if raw, err := rlp.EncodeToBytes(&root); err != nil {
		e.logger.Error("failed to encode finalized block", "err", err)
	} else if err := e.store.WriteAlpenglow(storeKeyRoot, raw); err != nil {
		// Not fatal: after a restart the node resumes from an older finalized block.
		e.logger.Error("failed to persist finalized block", "err", err)
	}
	e.root = root
	e.rootSnapshot.Store(&root)
	e.lastProgress = time.Now()

	// Everything at or below the finalized block is either part of the
	// finalized chain, which the execution layer now has, or dead.
	for hash, b := range e.blocks {
		if b.number <= root.Number || (b.slot != 0 && b.slot <= root.Slot) {
			delete(e.blocks, hash)
		}
	}
	for slot := range e.slotBlock {
		if slot <= root.Slot {
			delete(e.slotBlock, slot)
		}
	}
	for slot := old.Slot + 1; slot <= root.Slot && slot <= e.votedUpTo; slot++ {
		if err := e.store.DeleteAlpenglow(voteKey(slot)); err != nil {
			e.logger.Error("failed to delete stored votes", "slot", slot, "err", err)
		}
	}
	e.known = map[common.Hash]bool{root.Hash: true}
	e.invalid = make(map[common.Hash]bool)
	e.failed = make(map[common.Hash]time.Time)
	if e.votor != nil {
		e.votor.Prune(root.Slot)
	}
	e.queue = append(e.queue, e.pool.SetRoot(root.Slot, root.Hash)...)
	e.ensureWindowTimeouts()

	fast := len(root.Proof) == 1
	e.logger.Info("finalized block", "slot", root.Slot, "number", root.Number, "hash", root.Hash, "fast", fast)
}

// ensureWindowTimeouts makes sure the leader window the node is in the middle
// of has its timeouts. A window gets them when its first slot's parent
// becomes ready, which this node never sees if it starts, or catches up to, a
// finalized slot inside the window. Without them the node would neither vote
// for the rest of that window nor skip it.
func (e *Engine) ensureWindowTimeouts() {
	if e.votor == nil {
		return
	}
	if next := e.root.Slot + 1; !isWindowStart(next) {
		e.votor.EnsureTimeouts(windowStart(next))
	}
}

func (e *Engine) blockNumber(hash common.Hash) uint64 {
	if b := e.blocks[hash]; b != nil {
		return b.number
	}
	payload, err := e.exec.GetBlock(hash)
	if err != nil {
		return e.root.Number
	}
	_, _, number, err := e.exec.DecodeBlock(payload)
	if err != nil {
		return e.root.Number
	}
	return number
}

// ---- voting ----

func (e *Engine) writeSlot(key string, slot uint64) error {
	var raw [8]byte
	binary.BigEndian.PutUint64(raw[:], slot)
	return e.store.WriteAlpenglow(key, raw[:])
}

// persistVote stores a vote next to the others this node cast in its slot.
func (e *Engine) persistVote(vote *Vote, earlier []*Vote) error {
	raw, err := rlp.EncodeToBytes(append(earlier, vote))
	if err != nil {
		return err
	}
	if err := e.store.WriteAlpenglow(voteKey(vote.Slot), raw); err != nil {
		return err
	}
	if vote.Slot > e.votedUpTo {
		if err := e.writeSlot(storeKeyVoted, vote.Slot); err != nil {
			return err
		}
		e.votedUpTo = vote.Slot
	}
	return nil
}

// CastVote implements VotorEnv.
func (e *Engine) CastVote(typ VoteType, slot uint64, hash common.Hash) {
	if slot <= e.root.Slot {
		return
	}
	earlier := e.pool.OwnVotesAt(slot)
	for _, v := range earlier {
		if v.Type == typ && v.BlockHash == hash {
			return // already cast, before a restart
		}
	}
	vote := &Vote{
		Type: typ, Slot: slot, BlockHash: hash, Validator: uint16(e.self),
		Signature: e.key.Sign(signBytes(e.chain, byte(typ), slot, hash)),
	}
	// The vote is stored before it is sent: a node that forgot a vote it
	// sent could contradict it after a restart.
	if err := e.persistVote(vote, earlier); err != nil {
		e.logger.Error("failed to persist vote, not voting", "type", typ, "slot", slot, "err", err)
		return
	}
	added, certs, events, err := e.pool.AddVote(vote, false)
	if err != nil {
		e.logger.Error("failed to record own vote", "type", typ, "slot", slot, "err", err)
	}
	if !added {
		return
	}
	e.logger.Debug("cast vote", "type", typ, "slot", slot, "hash", hash)
	e.net.Broadcast(vote, "")
	for _, c := range certs {
		e.net.Broadcast(c, "")
	}
	e.queue = append(e.queue, events...)
}

// ScheduleTimeouts implements VotorEnv (Definition 17).
func (e *Engine) ScheduleTimeouts(first uint64) {
	for slot := first; slot <= windowEnd(first); slot++ {
		slot := slot
		e.after(e.cfg.Timeout+time.Duration(slot-first+1)*e.cfg.BlockTime, func() {
			if slot <= e.root.Slot {
				return
			}
			if !e.votor.HasVoted(slot) {
				e.logger.Info("slot timed out, voting to skip", "slot", slot, "leader", e.vs.Leader(e.chain, slot))
			}
			e.votor.OnTimeout(slot)
		})
	}
}

// ---- block production ----

// maybeProduce starts this node's leader window once a parent for its first
// slot is ready.
func (e *Engine) maybeProduce(slot uint64, parent common.Hash) {
	if e.vs.Leader(e.chain, slot) != e.self || slot <= e.proposedUpTo || e.producing == slot {
		return
	}
	e.producing = slot
	// Keep the block interval across the handover from the previous leader.
	var delay time.Duration
	if b := e.blocks[parent]; b != nil {
		if wait := time.Until(b.seen.Add(e.cfg.BlockTime)); wait > 0 {
			delay = wait
		}
	}
	e.after(delay, func() { e.produce(slot, parent) })
}

// produce builds, signs and broadcasts the block of a slot, then schedules
// the next slot of the window on top of it. If the block cannot be built
// right now it is tried again on the next tick, for as long as the slot is
// still open.
func (e *Engine) produce(slot uint64, parent common.Hash) {
	if slot <= e.root.Slot || slot <= e.proposedUpTo || e.votor.HasVoted(slot) {
		return // the slot was skipped or finalized past, or was proposed in before a restart
	}
	retry := func(reason string, err error) {
		e.logger.Error("cannot produce block yet", "slot", slot, "parent", parent, "reason", reason, "err", err)
		e.retryProduce = &produceJob{slot: slot, parent: parent}
	}
	if !e.ensureApplied(parent, false) {
		retry("parent is not executed", nil)
		return
	}
	payload, err := e.exec.BuildBlock(parent)
	if err != nil {
		retry("execution layer failed to build", err)
		return
	}
	hash, builtOn, number, err := e.exec.DecodeBlock(payload)
	if err != nil || builtOn != parent {
		retry("execution layer built an unusable block", err)
		return
	}
	// The slot is recorded before the proposal is sent: a leader that forgot
	// it could propose a second, different block there after a restart.
	if err := e.writeSlot(storeKeyProposed, slot); err != nil {
		e.logger.Error("failed to persist proposing state, not proposing", "slot", slot, "err", err)
		return
	}
	e.proposedUpTo = slot
	proposal := &Proposal{Slot: slot, Payload: payload, Signature: e.key.Sign(signBytes(e.chain, kindProposal, slot, hash))}
	e.acceptProposal("", proposal, hash, parent, number)
	if slot < windowEnd(slot) {
		e.after(e.cfg.BlockTime, func() { e.produce(slot+1, hash) })
	}
}

// ---- repair ----

// want requests a block that is needed but not stored.
func (e *Engine) want(hash common.Hash) {
	if e.wanted[hash] != nil || e.blocks[hash] != nil {
		return
	}
	e.wanted[hash] = &wantedBlock{since: time.Now()}
	e.askRepair(hash)
}

func (e *Engine) askRepair(hash common.Hash) {
	e.wanted[hash].asked = time.Now()
	if peers := e.net.Peers(); len(peers) > 0 {
		e.net.Send(peers[rand.Intn(len(peers))], &RepairRequest{Hash: hash, Max: maxRepairBlocks})
	}
}

func (e *Engine) handleRepairRequest(peer string, req *RepairRequest) {
	if e.repairServed[peer]++; e.repairServed[peer] > maxRepairPerTick {
		return
	}
	var (
		payloads [][]byte
		size     int
	)
	for hash := req.Hash; uint64(len(payloads)) < req.Max && len(payloads) < maxRepairBlocks && size < maxRepairBytes; {
		var (
			payload []byte
			parent  common.Hash
		)
		if b := e.blocks[hash]; b != nil {
			payload, parent = b.payload, b.parent
		} else {
			var err error
			if payload, err = e.exec.GetBlock(hash); err != nil {
				break
			}
			if _, parent, _, err = e.exec.DecodeBlock(payload); err != nil {
				break
			}
		}
		payloads = append(payloads, payload)
		size += len(payload)
		hash = parent
	}
	if len(payloads) > 0 {
		e.net.Send(peer, &RepairResponse{Payloads: payloads})
	}
}

// handleRepairResponse stores a chain of blocks. The first one must have been
// asked for; each following one must be the parent of the one before it. A
// payload is only accepted as the canonical encoding of the block its hash
// names, so a peer can neither slip in a block that was not wanted nor a
// corrupted copy of one that was.
func (e *Engine) handleRepairResponse(peer string, resp *RepairResponse) {
	var expect common.Hash
	for i, payload := range resp.Payloads {
		hash, parent, number, err := e.exec.DecodeBlock(payload)
		if err != nil {
			e.net.Disconnect(peer, fmt.Errorf("repaired block: %w", err))
			break
		}
		if (i == 0 && e.wanted[hash] == nil) || (i > 0 && hash != expect) {
			break
		}
		e.storeBlock(hash, parent, number, 0, payload)
		if e.hasBlock(parent) {
			break
		}
		expect = parent
	}
	e.retryBlocked()
}

// ---- standstill and joining ----

// resync sends a peer (or everyone, if peer is empty) what it needs to catch
// up: the proof of the latest finalization, every certificate above it, and
// this node's own votes above it (Section 3.3 of the paper).
func (e *Engine) resync(peer string) {
	var msgs []Message
	for _, c := range e.root.Proof {
		msgs = append(msgs, c)
	}
	for _, c := range e.pool.Certificates() {
		msgs = append(msgs, c)
	}
	for _, v := range e.pool.OwnVotes() {
		msgs = append(msgs, v)
	}
	for _, m := range msgs {
		if peer == "" {
			e.net.Broadcast(m, "")
		} else {
			e.net.Send(peer, m)
		}
	}
}
