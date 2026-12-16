package derivation

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/morph-l2/go-ethereum/common"
	"github.com/morph-l2/go-ethereum/common/hexutil"
	"github.com/morph-l2/go-ethereum/core/types"
	"github.com/morph-l2/go-ethereum/crypto/kzg4844"
	"github.com/stretchr/testify/require"
)

// The fallback verifies blob content, so accept-path stubs must serve a real
// blob; the all-zero blob is the cheapest valid one.
var (
	zeroBlobHex  = "0x" + strings.Repeat("00", BlobSize)
	zeroBlobHash = mustBlobHash(zeroBlobHex)

	// A valid blob that is not the requested one.
	otherBlobHex  = "0x01" + strings.Repeat("00", BlobSize-1)
	otherBlobHash = mustBlobHash(otherBlobHex)
)

func mustBlobHash(blobHex string) common.Hash {
	var blob kzg4844.Blob
	copy(blob[:], hexutil.MustDecode(blobHex))
	commitment, err := kzg4844.BlobToCommitment(&blob)
	if err != nil {
		panic(err)
	}
	return KZGToVersionedHash(commitment)
}

// beaconBehavior controls what a stub beacon returns for blobs.
type beaconBehavior int

const (
	beaconServesBlob      beaconBehavior = iota // 200 with the requested blob
	beaconServesEmpty                           // 200 with an empty list (pruned / not indexed)
	beaconServerError                           // 500
	beaconServesOtherBlob                       // 200, right count, blob bytes hash to something else
	beaconServesNullBlob                        // 200, JSON null entry in the blob list
	beaconServesShortBlob                       // 200, entry of the wrong length
	beaconRejectsFilter                         // 400 on versioned_hashes, whole slot otherwise
	beaconServesWholeSlot                       // ignores the filter, serves both blobs in block order
)

// newStubBeacon serves the genesis + spec endpoints (needed for slot math) and
// answers blobs according to behavior. It returns the base URL and a counter
// of blobs requests received.
func newStubBeacon(t *testing.T, behavior beaconBehavior) (string, *int32) {
	t.Helper()
	var blobHits int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.Contains(r.URL.Path, genesisMethod):
			_, _ = w.Write([]byte(`{"data":{"genesis_time":"0"}}`))
		case strings.Contains(r.URL.Path, specMethod):
			_, _ = w.Write([]byte(`{"data":{"SECONDS_PER_SLOT":"12"}}`))
		case strings.Contains(r.URL.Path, blobsMethodPrefix):
			atomic.AddInt32(&blobHits, 1)
			switch behavior {
			case beaconServesBlob:
				_, _ = fmt.Fprintf(w, `{"data":[%q]}`, zeroBlobHex)
			case beaconServesEmpty:
				_, _ = w.Write([]byte(`{"data":[]}`))
			case beaconServerError:
				w.WriteHeader(http.StatusInternalServerError)
			case beaconServesOtherBlob:
				_, _ = fmt.Fprintf(w, `{"data":[%q]}`, otherBlobHex)
			case beaconServesNullBlob:
				_, _ = w.Write([]byte(`{"data":[null]}`))
			case beaconServesShortBlob:
				_, _ = w.Write([]byte(`{"data":["0x00"]}`))
			case beaconRejectsFilter:
				if r.URL.Query().Has("versioned_hashes") {
					w.WriteHeader(http.StatusBadRequest)
					return
				}
				_, _ = fmt.Fprintf(w, `{"data":[%q,%q]}`, otherBlobHex, zeroBlobHex)
			case beaconServesWholeSlot:
				_, _ = fmt.Fprintf(w, `{"data":[%q,%q]}`, otherBlobHex, zeroBlobHex)
			}
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(srv.Close)
	return srv.URL, &blobHits
}

// wantHashes is the verification set the caller has (tx.BlobHashes()).
func wantHashes() []common.Hash {
	return []common.Hash{zeroBlobHash}
}

type canceledHTTP struct {
	calls *int32
}

func (h canceledHTTP) Get(ctx context.Context, _ string, _ http.Header) (*http.Response, error) {
	atomic.AddInt32(h.calls, 1)
	return nil, ctx.Err()
}

func fetch(t *testing.T, c *FallbackBeaconClient) (types.BlobTxSidecar, error) {
	t.Helper()
	return c.GetVerifiedBlobSidecar(context.Background(), L1BlockRef{Time: 12}, wantHashes())
}

// The primary serves the blob and the fallback is never queried.
func TestFallbackBeacon_PrimaryServesBlob(t *testing.T) {
	primary, primaryHits := newStubBeacon(t, beaconServesBlob)
	fallback, fallbackHits := newStubBeacon(t, beaconServesBlob)

	c := NewFallbackBeaconClient([]string{primary, fallback}, nil, nil)
	sidecars, err := fetch(t, c)
	require.NoError(t, err)
	require.Len(t, sidecars.Blobs, 1)
	require.EqualValues(t, 1, atomic.LoadInt32(primaryHits))
	require.EqualValues(t, 0, atomic.LoadInt32(fallbackHits), "fallback must not be queried while primary serves the blob")
}

// The key case: primary answers 200 but with NO sidecars (pruned / not indexed).
// This must fall back to a beacon that actually has the blob.
func TestFallbackBeacon_FallsBackOnEmptyResult(t *testing.T) {
	primary, primaryHits := newStubBeacon(t, beaconServesEmpty)
	fallback, fallbackHits := newStubBeacon(t, beaconServesBlob)

	c := NewFallbackBeaconClient([]string{primary, fallback}, nil, nil)
	sidecars, err := fetch(t, c)
	require.NoError(t, err)
	require.Len(t, sidecars.Blobs, 1)
	require.Positive(t, atomic.LoadInt32(primaryHits))
	require.Positive(t, atomic.LoadInt32(fallbackHits))
}

// A 5xx on the primary also falls back.
func TestFallbackBeacon_FallsBackOnServerError(t *testing.T) {
	primary, _ := newStubBeacon(t, beaconServerError)
	fallback, fallbackHits := newStubBeacon(t, beaconServesBlob)

	c := NewFallbackBeaconClient([]string{primary, fallback}, nil, nil)
	sidecars, err := fetch(t, c)
	require.NoError(t, err)
	require.Len(t, sidecars.Blobs, 1)
	require.Positive(t, atomic.LoadInt32(fallbackHits))
}

// An unreachable primary (transport error) falls back.
func TestFallbackBeacon_FallsBackOnTransportError(t *testing.T) {
	fallback, fallbackHits := newStubBeacon(t, beaconServesBlob)

	c := NewFallbackBeaconClient([]string{"http://127.0.0.1:0", fallback}, nil, nil)
	sidecars, err := fetch(t, c)
	require.NoError(t, err)
	require.Len(t, sidecars.Blobs, 1)
	require.Positive(t, atomic.LoadInt32(fallbackHits))
}

// 200 with the right count but blob bytes that do not hash to the requested
// versioned hash (corruption, or another fork's blobs at the same slot) must
// trigger fallback instead of handing bad bytes downstream.
func TestFallbackBeacon_FallsBackOnUnverifiableBlob(t *testing.T) {
	for name, behavior := range map[string]beaconBehavior{
		"other blob": beaconServesOtherBlob,
		"null entry": beaconServesNullBlob,
		"bad length": beaconServesShortBlob,
	} {
		t.Run(name, func(t *testing.T) {
			primary, primaryHits := newStubBeacon(t, behavior)
			fallback, fallbackHits := newStubBeacon(t, beaconServesBlob)

			c := NewFallbackBeaconClient([]string{primary, fallback}, nil, nil)
			sidecars, err := fetch(t, c)
			require.NoError(t, err)
			require.Len(t, sidecars.Blobs, 1)
			require.Positive(t, atomic.LoadInt32(primaryHits))
			require.Positive(t, atomic.LoadInt32(fallbackHits))
		})
	}
}

// A beacon that rejects the versioned_hashes filter is retried without it and
// the wanted blob is picked out of the whole slot by hash.
func TestFallbackBeacon_FetchesWholeSlotWhenFilterRejected(t *testing.T) {
	primary, primaryHits := newStubBeacon(t, beaconRejectsFilter)

	c := NewFallbackBeaconClient([]string{primary}, nil, nil)
	sidecar, err := fetch(t, c)
	require.NoError(t, err)
	require.Len(t, sidecar.Blobs, 1)
	require.EqualValues(t, 2, atomic.LoadInt32(primaryHits))
}

// The result follows the tx's hash order, not the beacon's block order.
func TestFallbackBeacon_ReturnsBlobsInWantedOrder(t *testing.T) {
	primary, _ := newStubBeacon(t, beaconServesWholeSlot)

	c := NewFallbackBeaconClient([]string{primary}, nil, nil)
	want := []common.Hash{zeroBlobHash, otherBlobHash}
	sidecar, err := c.GetVerifiedBlobSidecar(context.Background(), L1BlockRef{Time: 12}, want)
	require.NoError(t, err)
	require.Len(t, sidecar.Blobs, 2)
	for i, commitment := range sidecar.Commitments {
		require.Equal(t, want[i], KZGToVersionedHash(commitment))
	}
	require.Equal(t, hexutil.MustDecode(zeroBlobHex), sidecar.Blobs[0][:])
}

// A client constructed with no endpoints must error instead of silently
// returning an empty sidecar as success.
func TestFallbackBeacon_NoEndpointsReturnsError(t *testing.T) {
	c := NewFallbackBeaconClient(nil, nil, nil)
	sidecar, err := c.GetVerifiedBlobSidecar(context.Background(), L1BlockRef{Time: 12}, wantHashes())
	require.Error(t, err)
	require.Empty(t, sidecar.Blobs)
}

func TestFallbackBeacon_StopsOnContextCancellation(t *testing.T) {
	var primaryCalls, fallbackCalls int32
	c := &FallbackBeaconClient{
		clients: []*L1BeaconClient{
			NewL1BeaconClient(canceledHTTP{calls: &primaryCalls}),
			NewL1BeaconClient(canceledHTTP{calls: &fallbackCalls}),
		},
		endpoints: []string{"primary", "fallback"},
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	sidecars, err := c.GetVerifiedBlobSidecar(ctx, L1BlockRef{Time: 12}, wantHashes())

	require.ErrorIs(t, err, context.Canceled)
	require.Empty(t, sidecars.Blobs)
	require.Positive(t, atomic.LoadInt32(&primaryCalls))
	require.Zero(t, atomic.LoadInt32(&fallbackCalls))
}

// Every configured beacon answers 200 with an empty blob list (blob
// pruned everywhere / not yet indexed): the caller must get an error, never
// an empty sidecar as success.
func TestFallbackBeacon_AllEmptyReturnsError(t *testing.T) {
	primary, primaryHits := newStubBeacon(t, beaconServesEmpty)
	fallback, fallbackHits := newStubBeacon(t, beaconServesEmpty)

	c := NewFallbackBeaconClient([]string{primary, fallback}, nil, nil)
	sidecar, err := fetch(t, c)
	require.Error(t, err)
	require.Contains(t, err.Error(), "no blobs")
	require.Empty(t, sidecar.Blobs)
	require.Positive(t, atomic.LoadInt32(primaryHits))
	require.Positive(t, atomic.LoadInt32(fallbackHits))
}

// When every beacon fails to serve a valid blob, an error is returned and
// every endpoint's failure is recorded in metrics.
func TestFallbackBeacon_AllFailReturnsError(t *testing.T) {
	primary, primaryHits := newStubBeacon(t, beaconServesEmpty)
	fallback, fallbackHits := newStubBeacon(t, beaconServesOtherBlob)

	m := PrometheusMetrics("morphnode_test_" + t.Name())
	c := NewFallbackBeaconClient([]string{primary, fallback}, nil, m)
	sidecars, err := fetch(t, c)
	require.Error(t, err)
	require.Empty(t, sidecars.Blobs)
	require.Positive(t, atomic.LoadInt32(primaryHits))
	require.Positive(t, atomic.LoadInt32(fallbackHits))
}
