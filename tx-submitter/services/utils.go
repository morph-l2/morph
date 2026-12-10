package services

import (
	"crypto/sha256"
	"fmt"
	"math/big"

	"github.com/morph-l2/go-ethereum/common"
	ethtypes "github.com/morph-l2/go-ethereum/core/types"
	"github.com/morph-l2/go-ethereum/crypto/kzg4844"
	"github.com/morph-l2/go-ethereum/params"

	"morph-l2/common/blob"
)

const (
	// Geth requires a minimum fee bump of 10% for regular tx resubmission, 100% for blob txs
	priceBump     int64 = 10
	blobPriceBump int64 = 100
)

// new = old * (100 + priceBump) / 100
var priceBumpPercent = big.NewInt(100 + priceBump)
var blobPriceBumpPercent = big.NewInt(100 + blobPriceBump)
var oneHundred = big.NewInt(100)

var blobCommitmentVersionKZG uint8 = 0x01

// kZGToVersionedHash implements kzg_to_versioned_hash from EIP-4844
func kZGToVersionedHash(kzg kzg4844.Commitment) common.Hash {
	h := sha256.Sum256(kzg[:])
	h[0] = blobCommitmentVersionKZG

	return h
}

// emptyBlobSidecar builds a single zero-blob sidecar of the given version,
// with a blob proof (v0) or the cell proofs (v1, Osaka and later).
func emptyBlobSidecar(version byte) (*ethtypes.BlobTxSidecar, error) {
	blobs := []kzg4844.Blob{{}}
	commitment, err := kzg4844.BlobToCommitment(&blobs[0])
	if err != nil {
		return nil, fmt.Errorf("failed to create empty blob commitment: %w", err)
	}
	commitments := []kzg4844.Commitment{commitment}
	var proofs []kzg4844.Proof
	switch version {
	case ethtypes.BlobSidecarVersion0:
		proofs, err = blob.MakeBlobProof(blobs, commitments)
	case ethtypes.BlobSidecarVersion1:
		proofs, err = blob.MakeCellProof(blobs)
	default:
		return nil, fmt.Errorf("unsupported blob sidecar version %d", version)
	}
	if err != nil {
		return nil, fmt.Errorf("failed to create empty blob proof: %w", err)
	}
	return ethtypes.NewBlobTxSidecar(version, blobs, commitments, proofs), nil
}

// rebuildEmptyBlobSidecar regenerates the sidecar of a cancel blob tx (one
// empty blob) that lost it, e.g. after a journal restore. Any other blob tx
// cannot be rebuilt here.
func rebuildEmptyBlobSidecar(tx *ethtypes.Transaction, version byte) (*ethtypes.BlobTxSidecar, error) {
	sidecar, err := emptyBlobSidecar(version)
	if err != nil {
		return nil, err
	}
	hashes := tx.BlobHashes()
	if len(hashes) != 1 || hashes[0] != kZGToVersionedHash(sidecar.Commitments[0]) {
		return nil, fmt.Errorf("blob tx %s has no sidecar and cannot be rebuilt", tx.Hash().Hex())
	}
	return sidecar, nil
}

// calcThresholdValue returns x * priceBumpPercent / 100
func calcThresholdValue(x *big.Int, isBlobTx bool) *big.Int {
	var percent *big.Int
	if isBlobTx {
		percent = blobPriceBumpPercent
	} else {
		percent = priceBumpPercent
	}
	threshold := new(big.Int).Mul(percent, x)
	threshold = threshold.Div(threshold, oneHundred)
	return threshold
}

// calcFee calculates the total transaction fee in ETH
// For regular transactions: fee = gasUsed * effectiveGasPrice
// For blob transactions: fee = (gasUsed * effectiveGasPrice) + (blobGasUsed * blobGasPrice)
func calcFee(tx *ethtypes.Transaction, receipt *ethtypes.Receipt) *big.Float {
	if receipt == nil || tx == nil {
		return new(big.Float).SetUint64(0)
	}

	// Calculate base transaction fee
	gasUsed := new(big.Float).SetUint64(receipt.GasUsed)
	effectiveGasPrice := new(big.Float)
	if receipt.EffectiveGasPrice != nil {
		effectiveGasPrice.SetInt(receipt.EffectiveGasPrice)
	}
	txFee := new(big.Float).Mul(gasUsed, effectiveGasPrice)

	// Convert to ETH
	ethDenominator := new(big.Float).SetInt(big.NewInt(params.Ether))
	txFeeEth := new(big.Float).Quo(txFee, ethDenominator)

	// Add blob fee for blob transactions
	if tx.Type() == ethtypes.BlobTxType {
		blobGasUsed := new(big.Float).SetUint64(tx.BlobGas())
		blobGasPrice := new(big.Float)
		if receipt.BlobGasPrice != nil {
			blobGasPrice.SetInt(receipt.BlobGasPrice)
		}
		blobFee := new(big.Float).Mul(blobGasUsed, blobGasPrice)
		blobFeeEth := new(big.Float).Quo(blobFee, ethDenominator)
		txFeeEth.Add(txFeeEth, blobFeeEth)
	}

	return txFeeEth
}

func ToEtherFloat(weiAmt *big.Int) float64 {
	if weiAmt == nil {
		return 0
	}
	etherAmt := new(big.Rat).SetFrac(weiAmt, big.NewInt(params.Ether))
	fEtherAmt, _ := etherAmt.Float64()
	return fEtherAmt

}
