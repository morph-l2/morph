package node

import (
	"fmt"

	eth "github.com/morph-l2/go-ethereum/core/types"
	"github.com/morph-l2/go-ethereum/eth/catalyst"

	"morph-l2/node/alpenglow"
	"morph-l2/node/types"
)

// validateL1Messages checks the L1 messages of a block built on a parent
// whose next L1 message index is nextIndex:
//  1. the L1 messages precede every L2 transaction;
//  2. they continue the queue without a gap, starting at nextIndex;
//  3. each one is the message this node synced from L1 at that queue index.
//
// A message this node has not synced yet makes the block not ready
// (alpenglow.ErrNotReady) rather than invalid: the node cannot tell a deposit
// it has not seen yet from one that does not exist, and the leader may simply
// be ahead of it.
func (e *Executor) validateL1Messages(block *catalyst.ExecutableL2Data, nextIndex uint64) error {
	var included []*eth.Transaction
	l1SectionOver := false
	for i, txBz := range block.Transactions {
		if !isL1MessageTxType(txBz) {
			l1SectionOver = true
			continue
		}
		if l1SectionOver {
			return types.ErrInvalidL1MessageOrder
		}
		tx := new(eth.Transaction)
		if err := tx.UnmarshalBinary(txBz); err != nil {
			return fmt.Errorf("transaction %d is not valid: %v", i, err)
		}
		if tx.L1MessageQueueIndex() != nextIndex+uint64(len(included)) {
			return types.ErrInvalidL1MessageOrder
		}
		included = append(included, tx)
	}
	if len(included) == 0 {
		return nil
	}

	synced := e.l1MsgReader.ReadL1MessagesInRange(nextIndex, nextIndex+uint64(len(included))-1)
	for i, tx := range included {
		if i >= len(synced) || synced[i].QueueIndex != nextIndex+uint64(i) {
			return fmt.Errorf("%w: L1 message %d is not synced yet: %w",
				alpenglow.ErrNotReady, nextIndex+uint64(i), types.ErrUnknownL1Message)
		}
		if eth.NewTx(&synced[i].L1MessageTx).Hash() != tx.Hash() {
			e.logger.Error("wrong L1Message content", "index", nextIndex+uint64(i))
			return types.ErrUnknownL1Message
		}
	}
	return nil
}

func isL1MessageTxType(rlpEncoded []byte) bool {
	if len(rlpEncoded) == 0 {
		return false
	}
	return rlpEncoded[0] == eth.L1MessageTxType
}
