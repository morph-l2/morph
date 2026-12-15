package hotstuff

import (
	"bytes"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"time"

	"github.com/morph-l2/go-ethereum/common"
	"github.com/morph-l2/go-ethereum/rlp"
	"github.com/syndtr/goleveldb/leveldb"
	"github.com/syndtr/goleveldb/leveldb/opt"
	tmlog "github.com/tendermint/tendermint/libs/log"
)

var ErrNotReady = errors.New("execution data not ready")

type Executor interface {
	GenesisHash() (common.Hash, error)
	HasBlock(common.Hash) bool
	BuildBlock(common.Hash) ([]byte, error)
	DecodeBlock([]byte) (common.Hash, common.Hash, uint64, error)
	ValidateBlock([]byte) error
	ApplyBlock([]byte) error
	GetBlock(common.Hash) ([]byte, error)
}

type Config struct{ BlockTime, Timeout time.Duration }

func DefaultConfig() Config { return Config{10 * time.Millisecond, 1500 * time.Millisecond} }

// The entire signing watermark and lock move together in one synchronous write.
// A validator never resumes voting from just its execution client's latest head.
type snapshot struct {
	Domain                   common.Hash
	Identity                 []byte
	View, Proposed           uint64
	High, Final, TC          certificate
	Prepare, Commit, Timeout ballot
}

type round struct {
	Kind uint8
	View uint64
}
type tally struct {
	seen  map[uint16]bool
	votes map[statement][]signature
}

// One owner goroutine serializes voting, timeouts and execution. The network
// only posts decoded envelopes. The clock controls progress, never validity.
type Engine struct {
	cfg                                  Config
	vs                                   *ValidatorSet
	key                                  *SecretKey
	self                                 int
	exec                                 Executor
	logger                               tmlog.Logger
	db                                   *leveldb.DB
	state                                snapshot
	genesis                              statement
	votes                                map[round]*tally
	blocks                               map[common.Hash]*block
	pending                              *proposal
	decided                              certificate
	lastProposal                         *proposal
	deadline, buildAt, retryAt, resendAt time.Time
	want                                 common.Hash
	askAt                                time.Time
	send                                 func(any)
	inbox                                chan incoming
	quit, done                           chan struct{}
	applyMu                              sync.Mutex
}

func NewEngine(cfg Config, vs *ValidatorSet, key *SecretKey, exec Executor, home string, log tmlog.Logger) (*Engine, error) {
	if cfg.BlockTime < 0 || cfg.Timeout <= cfg.BlockTime || len(vs.keys) == 0 || home == "" {
		return nil, errors.New("need a home, validators and timeout > blockTime >= 0")
	}
	genesis, err := exec.GenesisHash()
	if err != nil {
		return nil, err
	}
	e := &Engine{
		cfg: cfg, vs: vs, key: key, self: -1, exec: exec,
		logger: log.With("module", "hotstuff"),
		votes:  make(map[round]*tally), blocks: make(map[common.Hash]*block),
		inbox: make(chan incoming, 256), quit: make(chan struct{}), done: make(chan struct{}),
	}
	e.genesis = statement{Hash: genesis}
	root := certificate{Block: e.genesis}
	e.state = snapshot{View: 1, Domain: vs.domain(genesis), Final: root, High: root}
	if key != nil {
		e.state.Identity = key.PublicKey()
		for i, k := range vs.keys {
			if bytes.Equal(e.state.Identity, k) {
				e.self = i
				break
			}
		}
		if e.self < 0 {
			return nil, errors.New("validator key is not in committee")
		}
	}
	// Keep the first-use marker outside the signing database. A missing or
	// unmounted signing database is not permission to sign view 1 again.
	marker := filepath.Join(home, "hotstuff.initialized")
	initialized := false
	if key != nil {
		if key.marker != "" {
			marker = key.marker
		}
		_, err = os.Stat(marker)
		if err != nil && !os.IsNotExist(err) {
			return nil, err
		}
		initialized = err == nil
	}
	e.db, err = leveldb.OpenFile(filepath.Join(home, "hotstuff"), &opt.Options{ErrorIfMissing: initialized})
	if err != nil {
		return nil, err
	}
	raw, err := e.db.Get([]byte("state"), nil)
	if errors.Is(err, leveldb.ErrNotFound) && !initialized {
		err = e.save()
	} else if err == nil {
		var saved snapshot
		if err = rlp.DecodeBytes(raw, &saved); err == nil {
			if saved.Domain != e.state.Domain || !bytes.Equal(saved.Identity, e.state.Identity) || saved.View == 0 || !e.parentProof(saved.High) || !e.parentProof(saved.Final) {
				err = errors.New("wrong chain, committee, identity or corrupt consensus state")
			} else {
				e.state = saved
			}
		}
	}
	if err == nil && key != nil && !initialized {
		err = markInitialized(marker)
	}
	if err == nil && !exec.HasBlock(e.state.Final.Block.Hash) {
		err = errors.New("execution layer missing persisted finalized block; restore execution data before signing")
	}
	if err != nil {
		e.closeStore()
		return nil, err
	}
	return e, nil
}

func markInitialized(path string) error {
	f, err := os.OpenFile(filepath.Clean(path), os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
	if err != nil {
		return err
	}
	if err = errors.Join(f.Sync(), f.Close()); err != nil {
		return err
	}
	dir, err := os.Open(filepath.Dir(path))
	if err != nil {
		return err
	}
	return errors.Join(dir.Sync(), dir.Close())
}

func (e *Engine) closeStore() {
	if err := e.db.Close(); err != nil {
		e.logger.Error("closing consensus store", "err", err)
	}
}

func (e *Engine) save() error {
	raw, err := rlp.EncodeToBytes(&e.state)
	if err != nil {
		return err
	}
	return e.db.Put([]byte("state"), raw, &opt.WriteOptions{Sync: true})
}

func (e *Engine) persist() {
	if err := e.save(); err != nil {
		panic(fmt.Errorf("refusing to sign without durable hotstuff state: %w", err))
	}
}

func (e *Engine) IsValidator() bool { return e.self >= 0 }

func (e *Engine) PauseApply() { e.applyMu.Lock() }

func (e *Engine) ResumeApply() { e.applyMu.Unlock() }

func (e *Engine) Start() error {
	if e.send == nil {
		e.closeStore()
		return errors.New("network not set")
	}
	e.logger.Info("hotstuff started", "validatorIndex", e.self, "validators", len(e.vs.keys), "finalizedBlock", e.state.Final.Block.Height, "view", e.state.View)
	e.reset(time.Now())
	go e.loop()
	return nil
}

func (e *Engine) Stop() { close(e.quit); <-e.done; e.closeStore() }

func (e *Engine) loop() {
	defer close(e.done)
	tick := time.NewTicker(2 * time.Millisecond)
	defer tick.Stop()
	for {
		select {
		case <-e.quit:
			return
		case in := <-e.inbox:
			switch m := in.msg.(type) {
			case *request:
				e.answer(in.peer, m)
			case nil:
				e.resend()
			default:
				e.receive(m, time.Now())
			}
		case <-tick.C:
		}
		e.step(time.Now())
	}
}

// On the normal path the previous view's QC is already the highest possible
// lock. After a timeout, give stragglers time to relay higher locks before
// proposing. The wait only aids liveness: replicas always check their lock.
func (e *Engine) reset(now time.Time) {
	e.deadline = now.Add(e.cfg.Timeout)
	e.retryAt = time.Time{}
	e.pending = nil
	e.lastProposal = nil
	e.buildAt = now.Add(e.cfg.BlockTime)
	if e.state.High.Block.View+1 < e.state.View {
		e.buildAt = now.Add(max(e.cfg.Timeout/3, e.cfg.BlockTime))
	}
	for r := range e.votes {
		if r.View+32 < e.state.View {
			delete(e.votes, r)
		}
	}
}

func (e *Engine) resend() {
	s := e.state
	for _, q := range []certificate{s.Final, s.High, s.TC} {
		if q.Block.View > 0 {
			c := q
			e.send(&c)
		}
	}
	if !e.IsValidator() {
		return
	}
	for _, v := range []ballot{s.Prepare, s.Commit, s.Timeout} {
		if v.Block.View > 0 && v.Block.View >= s.Final.Block.View {
			// A restarted voter needs its own durable ballot in the local
			// quorum too. A 3/4 surviving committee needs all three votes.
			e.cast(v, time.Now())
		}
	}
	if e.lastProposal != nil {
		e.send(e.lastProposal)
	}
}

func (e *Engine) sign(b statement) ballot { return ballot{b, e.key.sign(e.state.Domain, b, e.self)} }

func (e *Engine) cast(b ballot, now time.Time) { e.send(&b); e.count(b, now) }

func (e *Engine) step(now time.Time) {
	if now.After(e.resendAt) {
		e.resendAt = now.Add(time.Second)
		e.resend()
	}
	if e.decided.Block.Height > e.state.Final.Block.Height && !now.Before(e.retryAt) {
		e.advance(now)
	}
	if !e.IsValidator() {
		return
	}
	s := &e.state
	if !now.Before(e.deadline) && s.Timeout.Block.View != s.View {
		e.logger.Info("view timed out", "view", s.View, "leader", e.vs.leader(s.View))
		s.Timeout = e.sign(statement{Kind: timeout, View: s.View})
		e.persist()
		if s.High.Block.View > 0 {
			q := s.High
			e.send(&q)
		}
		e.cast(s.Timeout, now)
		return
	}
	if s.Timeout.Block.View == s.View || s.Prepare.Block.View == s.View || now.Before(e.retryAt) {
		return
	}
	if e.pending != nil {
		e.tryPrepare(now)
		return
	}
	if e.vs.leader(s.View) != e.self || s.Proposed >= s.View || now.Before(e.buildAt) {
		return
	}
	parent := s.High.Block
	if !e.execute(parent, now) {
		return
	}
	raw, err := e.exec.BuildBlock(parent.Hash)
	if err != nil {
		e.retryAt = now.Add(50 * time.Millisecond)
		e.logger.Error("cannot build", "err", err)
		return
	}
	b := e.decode(raw)
	if b == nil || b.parent != parent.Hash || b.height != parent.Height+1 {
		e.retryAt = now.Add(100 * time.Millisecond)
		return
	}
	p := &proposal{Parent: s.High, Payload: raw}
	if parent.View+1 < s.View {
		if s.TC.Block.View+1 != s.View {
			return
		}
		p.Timeout = s.TC
	}
	s.Proposed = s.View
	e.persist()
	p.Leader = e.sign(statement{propose, s.View, b.height, b.hash})
	e.lastProposal = p
	e.logger.Info("block proposed", "number", b.height, "view", s.View, "hash", b.hash)
	e.send(p)
	e.pending = p
	e.blocks[b.hash] = b
	e.tryPrepare(now)
}

func (e *Engine) receive(msg any, now time.Time) {
	switch m := msg.(type) {
	case *proposal:
		e.offer(m, now)
	case *ballot:
		b := m.Block
		if b.Kind == propose || b.View+32 < e.state.View || b.View > e.state.View+2 || !e.vs.auth(e.state.Domain, b, m.Signature) {
			return
		}
		e.count(*m, now)
	case *certificate:
		if e.relevant(m.Block) && e.vs.verify(e.state.Domain, *m) {
			e.observe(*m, now)
		}
	case *response:
		if e.want == (common.Hash{}) {
			return
		}
		expected := e.want
		for _, raw := range m.Payloads {
			b := e.decode(raw)
			if b == nil || b.hash != expected || b.height <= e.state.Final.Block.Height {
				break
			}
			e.blocks[b.hash] = b
			expected = b.parent
			e.want = common.Hash{}
			e.retryAt = time.Time{}
		}
	}
}

func (e *Engine) parentProof(q certificate) bool {
	if q.Block == e.genesis {
		return len(q.Signatures) == 0
	}
	return (q.Block.Kind == prepare || q.Block.Kind == commit) && e.vs.verify(e.state.Domain, q)
}

func (e *Engine) offer(p *proposal, now time.Time) {
	b := p.Leader.Block
	s := &e.state
	parent := p.Parent.Block
	if b.Kind != propose || b.View < s.View || int(p.Leader.Signature.Index) != e.vs.leader(b.View) || !e.vs.auth(s.Domain, b, p.Leader.Signature) {
		return
	}
	if b.Height != parent.Height+1 || parent.View >= b.View || !e.safeParent(parent) || !e.parentProof(p.Parent) {
		return
	}
	if parent.View+1 != b.View {
		tc := p.Timeout
		if tc.Block.Kind != timeout || tc.Block.View+1 != b.View || !e.vs.verify(s.Domain, tc) {
			return
		}
		e.observe(tc, now)
	}
	if parent.View > 0 {
		e.observe(p.Parent, now)
	}
	if b.View != s.View || s.Timeout.Block.View == b.View || s.Prepare.Block.View == b.View || e.pending != nil {
		return
	}
	x := e.decode(p.Payload)
	if x == nil || x.hash != b.Hash || x.parent != parent.Hash || x.height != b.Height {
		return
	}
	e.blocks[b.Hash] = x
	e.pending = p
	if e.IsValidator() {
		e.retryAt = time.Time{}
		e.tryPrepare(now)
	}
}

// The lock is the block for which this replica actually cast a second vote.
// High is a proposal hint: a withheld QC learned after a timeout may raise
// High, but cannot retroactively create a commit vote or a new veto.
func (e *Engine) safeParent(parent statement) bool {
	lock := e.state.Commit.Block
	if final := e.state.Final.Block; final.View > lock.View {
		lock = final
	}
	if e.decided.Block.View > lock.View {
		lock = e.decided.Block
	}
	return parent.View > lock.View || (parent.View == lock.View && (lock.View == 0 || parent.Hash == lock.Hash))
}

func (e *Engine) tryPrepare(now time.Time) {
	s := &e.state
	p := e.pending
	b := p.Leader.Block
	// Recheck on every retry: a newer lock can arrive while waiting for data.
	if !e.safeParent(p.Parent.Block) {
		e.pending = nil
		return
	}
	if !e.execute(b, now) {
		return
	}
	b.Kind = prepare
	s.Prepare = e.sign(b)
	e.persist()
	e.pending = nil
	e.cast(s.Prepare, now)
}

func (e *Engine) relevant(b statement) bool {
	switch b.Kind {
	case prepare:
		return b.View > e.state.High.Block.View
	case commit:
		return b.Height > e.state.Final.Block.Height && b.Height > e.decided.Block.Height
	case timeout:
		return b.View >= e.state.View
	}
	return false
}

func (e *Engine) count(v ballot, now time.Time) {
	b := v.Block
	if !e.relevant(b) {
		return
	}
	r := round{b.Kind, b.View}
	t := e.votes[r]
	if t == nil {
		t = &tally{make(map[uint16]bool), make(map[statement][]signature)}
		e.votes[r] = t
	}
	if t.seen[v.Signature.Index] {
		return
	}
	t.seen[v.Signature.Index] = true
	t.votes[b] = append(t.votes[b], v.Signature)
	if len(t.votes[b]) == e.vs.quorum() {
		q := certificate{b, t.votes[b]}
		e.observe(q, now)
		if b.Kind == timeout || e.vs.leader(b.View+1) == e.self {
			e.send(&q)
		}
	}
}

// A prepare QC allows a lock, NOT finality. Atomically move the lock and view
// forward before issuing the second vote. This lets view v+1 overlap the
// collection of commit votes for v. No second vote after leaving v or timing out.
func (e *Engine) observe(q certificate, now time.Time) {
	b := q.Block
	s := &e.state
	if !e.relevant(b) {
		return
	}
	if b.Kind == timeout {
		s.TC = q
		s.View = b.View + 1
		e.reset(now)
		e.persist()
		return
	}
	if b.Kind == commit && e.decided.Block.Height <= s.Final.Block.Height {
		// Pin a repair target while a lagging replica walks the ancestor chain.
		// A newer decision can otherwise move faster than repair requests.
		e.decided = q
	}
	if b.View > s.High.Block.View {
		second := e.IsValidator() && b.Kind == prepare && b.View >= s.View && s.Timeout.Block.View < b.View
		s.High = q
		if b.View >= s.View {
			s.View = b.View + 1
			e.reset(now)
		}
		if second {
			v := b
			v.Kind = commit
			s.Commit = e.sign(v)
		}
		e.persist()
		if second {
			e.cast(s.Commit, now)
		}
	}
}
