package derivation

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"sync"

	"github.com/morph-l2/go-ethereum/common"
	"github.com/morph-l2/go-ethereum/common/hexutil"
	"github.com/morph-l2/go-ethereum/core/types"
	"github.com/morph-l2/go-ethereum/crypto/kzg4844"
	"github.com/morph-l2/go-ethereum/params"
	tmlog "github.com/tendermint/tendermint/libs/log"
)

const (
	genesisMethod     = "eth/v1/beacon/genesis"
	specMethod        = "eth/v1/config/spec"
	blobsMethodPrefix = "eth/v1/beacon/blobs/"
)

type L1BeaconClient struct {
	cl HTTP

	initLock     sync.Mutex
	timeToSlotFn TimeToSlotFn
}

// NewL1BeaconClient returns a client for making requests to an L1 consensus layer node.
func NewL1BeaconClient(cl HTTP) *L1BeaconClient {
	return &L1BeaconClient{cl: cl}
}

func (cl *L1BeaconClient) apiReq(ctx context.Context, dest any, method string) error {
	headers := http.Header{}
	headers.Add("Accept", "application/json")
	resp, err := cl.cl.Get(ctx, method, headers)
	if err != nil {
		return fmt.Errorf("%w: http Get failed", err)
	}
	if resp.StatusCode != http.StatusOK {
		errMsg, _ := io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		return fmt.Errorf("failed request with status %d: %s", resp.StatusCode, string(errMsg))
	}
	if err := json.NewDecoder(resp.Body).Decode(dest); err != nil {
		_ = resp.Body.Close()
		return err
	}
	if err := resp.Body.Close(); err != nil {
		return fmt.Errorf("%w: failed to close response body", err)
	}
	return nil
}

type TimeToSlotFn func(timestamp uint64) (uint64, error)

// GetTimeToSlotFn returns a function that converts a timestamp to a slot number.
func (cl *L1BeaconClient) GetTimeToSlotFn(ctx context.Context) (TimeToSlotFn, error) {
	cl.initLock.Lock()
	defer cl.initLock.Unlock()
	if cl.timeToSlotFn != nil {
		return cl.timeToSlotFn, nil
	}

	var genesisResp APIGenesisResponse
	if err := cl.apiReq(ctx, &genesisResp, genesisMethod); err != nil {
		return nil, err
	}

	var configResp APIConfigResponse
	if err := cl.apiReq(ctx, &configResp, specMethod); err != nil {
		return nil, err
	}

	genesisTime := uint64(genesisResp.Data.GenesisTime)
	secondsPerSlot := uint64(configResp.Data.SecondsPerSlot)
	if secondsPerSlot == 0 {
		return nil, fmt.Errorf("got bad value for seconds per slot: %v", configResp.Data.SecondsPerSlot)
	}
	cl.timeToSlotFn = func(timestamp uint64) (uint64, error) {
		if timestamp < genesisTime {
			return 0, fmt.Errorf("provided timestamp (%v) precedes genesis time (%v)", timestamp, genesisTime)
		}
		return (timestamp - genesisTime) / secondsPerSlot, nil
	}
	return cl.timeToSlotFn, nil
}

type L1BlockRef struct {
	Hash       common.Hash `json:"hash"`
	Number     uint64      `json:"number"`
	ParentHash common.Hash `json:"parentHash"`
	Time       uint64      `json:"timestamp"`
}

// GetBlobs fetches the blobs confirmed in the specified L1 block, asking the
// beacon to filter by the given versioned hashes. If the filtered request fails
// or returns fewer blobs than requested, the whole slot is fetched instead.
// Blob data is not checked for validity.
//
// blob_sidecars is not used: it is deprecated and rejects every block from
// Gloas (Glamsterdam) onwards.
func (cl *L1BeaconClient) GetBlobs(ctx context.Context, ref L1BlockRef, hashes []common.Hash) ([]hexutil.Bytes, error) {
	slotFn, err := cl.GetTimeToSlotFn(ctx)
	if err != nil {
		return nil, fmt.Errorf("%w: failed to get time to slot function", err)
	}
	slot, err := slotFn(ref.Time)
	if err != nil {
		return nil, fmt.Errorf("%w: error in converting ref.Time to slot", err)
	}
	method := blobsMethodPrefix + strconv.FormatUint(slot, 10)

	v := url.Values{}
	for _, h := range hashes {
		v.Add("versioned_hashes", h.Hex())
	}
	var filtered APIGetBlobsResponse
	err = cl.apiReq(ctx, &filtered, method+"?"+v.Encode())
	if err == nil && len(filtered.Data) >= len(hashes) {
		return filtered.Data, nil
	}
	if ctxErr := ctx.Err(); ctxErr != nil {
		return nil, ctxErr
	}

	var all APIGetBlobsResponse
	if err := cl.apiReq(ctx, &all, method); err != nil {
		return nil, fmt.Errorf("%w: failed to fetch blobs for slot %v", err, slot)
	}
	return all.Data, nil
}

func KZGToVersionedHash(commitment kzg4844.Commitment) (out common.Hash) {
	// EIP-4844 spec:
	//	def kzg_to_versioned_hash(commitment: KZGCommitment) -> VersionedHash:
	//		return VERSIONED_HASH_VERSION_KZG + sha256(commitment)[1:]
	h := sha256.New()
	h.Write(commitment[:])
	_ = h.Sum(out[:0])
	out[0] = params.BlobTxHashVersion
	return out
}

// FallbackBeaconClient queries several beacon nodes in order and rotates to
// the next one when an endpoint cannot serve verified blobs (error, missing
// data, or content failing hash verification). Failing endpoints are recorded
// in the beacon_request_failure_total metric.
//
// Scope: fallback only covers per-endpoint data faults (corruption, pruned or
// unsynced data, client bugs). It is not a consistency mechanism and should
// not grow into one — safety against bad data comes from the KZG hash
// verification itself, and EL/CL fork mismatches near the chain head are
// eliminated by running derivation with confirmations=finalized, not by
// trying more beacons.
type FallbackBeaconClient struct {
	clients []*L1BeaconClient
	// endpoints is parallel to clients and used only for logs/metrics; entries
	// are pre-redacted to scheme://host so credentials embedded in the
	// configured URLs never reach the metrics endpoint or log output.
	endpoints []string
	log       tmlog.Logger
	metrics   *Metrics
}

// redactBeaconEndpoint reduces a beacon URL to scheme://host for use in
// metrics labels and logs. Hosted beacon providers commonly embed basic-auth
// userinfo or API keys in the URL (https://user:pass@host, ?apikey=...);
// exposing the raw string on /metrics or in aggregated logs would leak them.
// An endpoint that does not parse as an absolute URL collapses to a
// placeholder rather than echoing the raw string.
func redactBeaconEndpoint(raw string) string {
	parsed, err := url.Parse(raw)
	if err != nil || parsed.Scheme == "" || parsed.Host == "" {
		return "<invalid-endpoint>"
	}
	return parsed.Scheme + "://" + parsed.Host
}

func NewFallbackBeaconClient(endpoints []string, log tmlog.Logger, metrics *Metrics) *FallbackBeaconClient {
	clients := make([]*L1BeaconClient, 0, len(endpoints))
	redacted := make([]string, 0, len(endpoints))
	for _, endpoint := range endpoints {
		clients = append(clients, NewL1BeaconClient(NewBasicHTTPClient(endpoint, log)))
		redacted = append(redacted, redactBeaconEndpoint(endpoint))
	}
	return &FallbackBeaconClient{
		clients:   clients,
		endpoints: redacted,
		log:       log,
		metrics:   metrics,
	}
}

// GetVerifiedBlobSidecar fetches and content-verifies the blobs identified by
// wantHashes — the L1 tx's versioned blob hashes, in tx order — trying each
// configured beacon in turn and returning the assembled BlobTxSidecar. A
// beacon that errors or serves an incomplete/invalid set is recorded as a
// failure and skipped; if every beacon fails, the last error is returned.
func (c *FallbackBeaconClient) GetVerifiedBlobSidecar(ctx context.Context, ref L1BlockRef, wantHashes []common.Hash) (types.BlobTxSidecar, error) {
	if len(wantHashes) == 0 {
		return types.BlobTxSidecar{}, nil
	}
	// Guards direct construction; config validation already rejects an empty
	// beacon list at startup.
	if len(c.clients) == 0 {
		return types.BlobTxSidecar{}, errors.New("no beacon endpoints configured")
	}
	var lastErr error
	for i, cl := range c.clients {
		blobs, err := cl.GetBlobs(ctx, ref, wantHashes)
		// Empty list (slot pruned / not yet indexed) is an availability
		// failure of this endpoint.
		if err == nil && len(blobs) == 0 {
			err = errors.New("beacon returned no blobs for slot")
		}
		if err == nil {
			var verified types.BlobTxSidecar
			verified, err = sidecarFromBlobs(blobs, wantHashes)
			if err == nil {
				return verified, nil
			}
		}
		if ctxErr := ctx.Err(); ctxErr != nil {
			return types.BlobTxSidecar{}, ctxErr
		}
		if c.metrics != nil {
			c.metrics.IncBeaconRequestFailure(c.endpoints[i])
		}
		if c.log != nil {
			c.log.Error("beacon failed to serve blobs, trying next endpoint",
				"endpoint", c.endpoints[i], "err", err)
		}
		lastErr = err
	}
	return types.BlobTxSidecar{}, lastErr
}

// sidecarFromBlobs authenticates beacon-served blobs against the L1-signed
// versioned hashes and assembles the result in wantHashes (i.e. tx) order —
// batches are decoded by concatenating blob bodies, so order matters.
//
// The beacon returns bare blobs, so each one is identified by recomputing its
// KZG commitment locally: a blob is only accepted under the hash its own bytes
// produce. Extra blobs are ignored. Proofs are intentionally left empty: no
// consumer needs them and computing them costs an extra KZG op per blob.
func sidecarFromBlobs(blobs []hexutil.Bytes, wantHashes []common.Hash) (types.BlobTxSidecar, error) {
	type verifiedBlob struct {
		blob       *kzg4844.Blob
		commitment kzg4844.Commitment
	}
	wanted := make(map[common.Hash]struct{}, len(wantHashes))
	for _, h := range wantHashes {
		wanted[h] = struct{}{}
	}
	byHash := make(map[common.Hash]verifiedBlob, len(wanted))
	for _, b := range blobs {
		if len(byHash) == len(wanted) {
			break
		}
		// Null or malformed entries are skipped and surface as a
		// "not found" error below.
		if len(b) != BlobSize {
			continue
		}
		blob := new(kzg4844.Blob)
		copy(blob[:], b)
		commitment, err := kzg4844.BlobToCommitment(blob)
		if err != nil {
			continue
		}
		hash := KZGToVersionedHash(commitment)
		if _, ok := wanted[hash]; ok {
			byHash[hash] = verifiedBlob{blob: blob, commitment: commitment}
		}
	}
	out := types.BlobTxSidecar{
		Blobs:       make([]kzg4844.Blob, 0, len(wantHashes)),
		Commitments: make([]kzg4844.Commitment, 0, len(wantHashes)),
	}
	for i, expected := range wantHashes {
		v, ok := byHash[expected]
		if !ok {
			return types.BlobTxSidecar{}, fmt.Errorf("blob %d (hash=%s) not found in beacon blobs", i, expected.Hex())
		}
		out.Blobs = append(out.Blobs, *v.blob)
		out.Commitments = append(out.Commitments, v.commitment)
	}
	return out, nil
}
