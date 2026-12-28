package db

import (
	"fmt"
	"math/big"

	"github.com/morph-l2/go-ethereum/common"
	"github.com/morph-l2/go-ethereum/ethdb"
	"github.com/morph-l2/go-ethereum/rlp"
)

// LocalBatchRoots is the local execution result of a monitored batch: the
// state root and withdrawal root at the batch's last L2 block. Derivation
// fault detection keeps one per batch index so a blobless recommit can be
// judged without executing the blocks again.
type LocalBatchRoots struct {
	BatchIndex      uint64
	LastBlockNumber uint64
	StateRoot       common.Hash
	WithdrawalRoot  common.Hash
}

// FaultyBatch is a batch commit on L1 whose declared roots differ from the
// local execution result. The roots are the ones declared by the commit tx;
// BatchHash and TxHash locate that commit.
type FaultyBatch struct {
	BatchIndex       uint64
	BatchHash        common.Hash
	L1BlockNumber    uint64
	TxHash           common.Hash
	L1StateRoot      common.Hash
	L1WithdrawalRoot common.Hash
}

// FaultDetectionUpdate is the change one derivation step makes to the fault
// detection state.
type FaultDetectionUpdate struct {
	// FaultyBatches replaces the stored list.
	FaultyBatches []*FaultyBatch
	// LocalRoots are written, one entry per batch index.
	LocalRoots []*LocalBatchRoots
	// PrunedLocalRoots are the batch indexes whose roots are deleted.
	PrunedLocalRoots []uint64
}

// ReadFaultyBatches returns the faulty batch commits in ascending batch index
// order. The second result is false when fault detection has never been
// initialized on this database.
func (s *Store) ReadFaultyBatches() ([]*FaultyBatch, bool) {
	data, err := s.db.Get(faultyBatchesKey)
	if err != nil && !isNotFoundErr(err) {
		panic(fmt.Sprintf("failed to read faulty batches, err: %v", err))
	}
	if len(data) == 0 {
		return nil, false
	}
	var batches []*FaultyBatch
	if err := rlp.DecodeBytes(data, &batches); err != nil {
		panic(fmt.Sprintf("invalid faulty batches RLP, err: %v", err))
	}
	return batches, true
}

// ReadLocalBatchRoots returns every stored LocalBatchRoots.
func (s *Store) ReadLocalBatchRoots() []*LocalBatchRoots {
	it := s.db.NewIterator(localBatchRootsPrefix, nil)
	defer it.Release()

	var all []*LocalBatchRoots
	for it.Next() {
		if len(it.Key()) != len(localBatchRootsPrefix)+8 {
			continue
		}
		var roots LocalBatchRoots
		if err := rlp.DecodeBytes(it.Value(), &roots); err != nil {
			panic(fmt.Sprintf("invalid local batch roots RLP, err: %v", err))
		}
		all = append(all, &roots)
	}
	if err := it.Error(); err != nil {
		panic(fmt.Sprintf("failed to iterate local batch roots, err: %v", err))
	}
	return all
}

// WriteDerivationProgressWithFaults moves the derivation L1 cursor and applies
// a fault detection update in one write, so the fault detection state always
// matches the L1 range the cursor has passed. A non-nil batches also replaces
// the retained batch records, as WriteDerivationProgress does; nil leaves them
// untouched.
func (s *Store) WriteDerivationProgressWithFaults(l1Height uint64, batches []*DerivationBatch, update *FaultDetectionUpdate) {
	batch := s.db.NewBatch()
	if batches != nil {
		data, err := rlp.EncodeToBytes(batches)
		if err != nil {
			panic(fmt.Sprintf("failed to RLP encode derivation batches, err: %v", err))
		}
		if err := batch.Put(derivationBatchesKey, data); err != nil {
			panic(fmt.Sprintf("failed to store derivation batches, err: %v", err))
		}
	}
	putFaultDetectionUpdate(batch, update)
	if err := batch.Put(derivationL1HeightKey, new(big.Int).SetUint64(l1Height).Bytes()); err != nil {
		panic(fmt.Sprintf("failed to update derivation synced L1 height, err: %v", err))
	}
	if err := batch.Write(); err != nil {
		panic(fmt.Sprintf("failed to write derivation progress, err: %v", err))
	}
}

func putFaultDetectionUpdate(batch ethdb.Batch, update *FaultDetectionUpdate) {
	faulty := update.FaultyBatches
	if faulty == nil {
		faulty = []*FaultyBatch{}
	}
	data, err := rlp.EncodeToBytes(faulty)
	if err != nil {
		panic(fmt.Sprintf("failed to RLP encode faulty batches, err: %v", err))
	}
	if err := batch.Put(faultyBatchesKey, data); err != nil {
		panic(fmt.Sprintf("failed to store faulty batches, err: %v", err))
	}
	for _, roots := range update.LocalRoots {
		data, err := rlp.EncodeToBytes(roots)
		if err != nil {
			panic(fmt.Sprintf("failed to RLP encode local batch roots, err: %v", err))
		}
		if err := batch.Put(LocalBatchRootsKey(roots.BatchIndex), data); err != nil {
			panic(fmt.Sprintf("failed to store local batch roots, err: %v", err))
		}
	}
	for _, batchIndex := range update.PrunedLocalRoots {
		if err := batch.Delete(LocalBatchRootsKey(batchIndex)); err != nil {
			panic(fmt.Sprintf("failed to delete local batch roots, err: %v", err))
		}
	}
}

// DeleteFaultDetectionState removes the faulty batch list and every stored
// LocalBatchRoots, returning the database to the never-initialized state.
func (s *Store) DeleteFaultDetectionState() {
	batch := s.db.NewBatch()
	if err := batch.Delete(faultyBatchesKey); err != nil {
		panic(fmt.Sprintf("failed to delete faulty batches, err: %v", err))
	}
	it := s.db.NewIterator(localBatchRootsPrefix, nil)
	defer it.Release()
	for it.Next() {
		if err := batch.Delete(common.CopyBytes(it.Key())); err != nil {
			panic(fmt.Sprintf("failed to delete local batch roots, err: %v", err))
		}
	}
	if err := it.Error(); err != nil {
		panic(fmt.Sprintf("failed to iterate local batch roots, err: %v", err))
	}
	if err := batch.Write(); err != nil {
		panic(fmt.Sprintf("failed to delete fault detection state, err: %v", err))
	}
}
