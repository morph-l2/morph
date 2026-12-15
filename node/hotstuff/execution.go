package hotstuff

import (
	"errors"
	"time"

	"github.com/morph-l2/go-ethereum/common"
)

type block struct {
	hash, parent common.Hash
	height       uint64
	raw          []byte
	applied      bool
}

func (e *Engine) decode(raw []byte) *block {
	if len(raw) == 0 || len(raw) > maxPayload {
		return nil
	}
	h, p, n, err := e.exec.DecodeBlock(raw)
	if err != nil || n == 0 || p == h {
		return nil
	}
	return &block{hash: h, parent: p, height: n, raw: raw}
}

// A recovered payload is trusted only by its locally recomputed EVM hash.
// A new tip never displaces an outstanding repair while the chain catches up.
func (e *Engine) lookup(hash common.Hash, count uint64, now time.Time) *block {
	if b := e.blocks[hash]; b != nil {
		return b
	}
	if raw, err := e.exec.GetBlock(hash); err == nil {
		if b := e.decode(raw); b != nil && b.hash == hash {
			e.blocks[hash] = b
			return b
		}
	}
	if e.want == (common.Hash{}) || !now.Before(e.askAt) {
		e.want = hash
		e.askAt = now.Add(time.Second)
		e.send(&request{hash, min(count, 32)})
	}
	return nil
}

// Walk to the persisted finalized anchor, not to geth's optimistic latest.
// Both live proposals and repaired ancestors are checked against local L1.
func (e *Engine) execute(tip statement, now time.Time) bool {
	if !e.applyMu.TryLock() {
		return false
	}
	defer e.applyMu.Unlock()
	root := e.state.Final.Block
	h := tip.Hash
	chain := make([]*block, 0, 4)
	for n := tip.Height; n > root.Height; n-- {
		b := e.lookup(h, n-root.Height, now)
		if b == nil || b.height != n {
			e.retryAt = now.Add(50 * time.Millisecond)
			return false
		}
		chain = append(chain, b)
		h = b.parent
	}
	if h != root.Hash || tip.Height < root.Height {
		return false
	}
	for i := len(chain) - 1; i >= 0; i-- {
		b := chain[i]
		if b.applied {
			continue
		}
		// ApplyBlock includes the same parent and L1 checks as ValidateBlock.
		var err error
		if e.exec.HasBlock(b.hash) {
			err = e.exec.ValidateBlock(b.raw)
		} else {
			err = e.exec.ApplyBlock(b.raw)
		}
		if err != nil {
			if !errors.Is(err, ErrNotReady) {
				e.logger.Error("rejected block", "number", b.height, "err", err)
			}
			e.retryAt = now.Add(100 * time.Millisecond)
			return false
		}
		b.applied = true
	}
	return true
}

func (e *Engine) advance(now time.Time) {
	b := e.decided.Block
	if !e.execute(b, now) {
		return
	}
	e.state.Final = e.decided
	e.persist()
	for hash, p := range e.blocks {
		if p.height <= b.Height {
			delete(e.blocks, hash)
		}
	}
	e.logger.Info("finalized block", "view", b.View, "number", b.Height, "hash", b.Hash)
}

// A repair is a contiguous, newest-first segment. The requested block hash
// commits transitively to all the preceding hashes; never trust peer heights.
func (e *Engine) repair(m *request) *response {
	var out response
	h := m.Hash
	size := 0
	for i := uint64(0); i < min(m.Count, 32); i++ {
		raw, err := e.exec.GetBlock(h)
		if err != nil || len(raw) == 0 || size+len(raw) > maxPayload {
			break
		}
		b := e.decode(raw)
		if b == nil || b.hash != h {
			break
		}
		out.Payloads = append(out.Payloads, raw)
		size += len(raw)
		h = b.parent
	}
	if len(out.Payloads) == 0 {
		return nil
	}
	return &out
}
