package node

import (
	"fmt"
	"math"

	eth "github.com/morph-l2/go-ethereum/core/types"
	"github.com/morph-l2/go-ethereum/eth/catalyst"

	"morph-l2/node/hotstuff"
	"morph-l2/node/types"
)

// validateL1Messages derives NextL1MessageIndex on success. It checks
// the L1 messages of a block whose parent has queue cursor nextIndex:
//  1. the L1 messages precede every L2 transaction;
//  2. they continue the queue without a gap, starting at nextIndex;
//  3. each one is the message this node synced from L1 at that queue index.
//
// A message this node has not synced yet makes the block not ready
// (hotstuff.ErrNotReady) rather than invalid: the node cannot tell a deposit
// it has not seen yet from one that does not exist, and the leader may simply
// be ahead of it.
func (e *Executor) validateL1Messages(block *catalyst.ExecutableL2Data, nextIndex uint64) error {
	var included []*eth.Transaction
	limit := min(e.maxL1MsgNumPerBlock, math.MaxUint64-nextIndex)
	for i, txBz := range block.Transactions {
		if !isL1MessageTxType(txBz) {
			continue
		}
		if i != len(included) || uint64(i) >= limit {
			return types.ErrInvalidL1MessageOrder
		}
		tx := new(eth.Transaction)
		if err := tx.UnmarshalBinary(txBz); err != nil {
			return fmt.Errorf("transaction %d is not valid: %v", i, err)
		}
		if tx.L1MessageQueueIndex() != nextIndex+uint64(i) {
			return types.ErrInvalidL1MessageOrder
		}
		included = append(included, tx)
	}
	block.NextL1MessageIndex = nextIndex
	if len(included) == 0 {
		return nil
	}

	synced := e.l1MsgReader.ReadL1MessagesInRange(nextIndex, nextIndex+uint64(len(included))-1)
	for i, tx := range included {
		if i >= len(synced) || synced[i].QueueIndex != nextIndex+uint64(i) {
			return fmt.Errorf("%w: L1 message %d is not synced yet: %w",
				hotstuff.ErrNotReady, nextIndex+uint64(i), types.ErrUnknownL1Message)
		}
		if eth.NewTx(&synced[i].L1MessageTx).Hash() != tx.Hash() {
			e.logger.Error("wrong L1Message content", "index", nextIndex+uint64(i))
			return types.ErrUnknownL1Message
		}
	}
	block.NextL1MessageIndex += uint64(len(included))
	return nil
}

func isL1MessageTxType(rlpEncoded []byte) bool {
	if len(rlpEncoded) == 0 {
		return false
	}
	return rlpEncoded[0] == eth.L1MessageTxType
}
