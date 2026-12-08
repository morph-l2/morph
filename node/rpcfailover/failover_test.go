package rpcfailover

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/http/httptrace"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	stdprometheus "github.com/prometheus/client_golang/prometheus"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	tmlog "github.com/tendermint/tendermint/libs/log"
)

const probeBody = `{"jsonrpc":"2.0","id":1,"method":"eth_blockNumber","params":[]}`

// recorder is a test endpoint that counts requests and remembers what it saw.
type recorder struct {
	server  *httptest.Server
	hits    atomic.Int32
	healthy atomic.Bool // used by newRecoverableEndpoint to bring an endpoint back
	bodies  chan string
	auths   chan string
}

// newEndpoint starts a test endpoint that replies with the given status. A 200
// reply carries a valid eth_blockNumber result so the same helper can be driven
// through ethclient.
func newEndpoint(t *testing.T, status int) *recorder {
	t.Helper()
	r := &recorder{
		bodies: make(chan string, 8),
		auths:  make(chan string, 8),
	}
	r.server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		r.hits.Add(1)
		body, _ := io.ReadAll(req.Body)
		r.bodies <- string(body)
		r.auths <- req.Header.Get("Authorization")

		if status != http.StatusOK {
			w.WriteHeader(status)
			return
		}
		var call struct {
			ID json.RawMessage `json:"id"`
		}
		_ = json.Unmarshal(body, &call)
		if len(call.ID) == 0 {
			call.ID = json.RawMessage("1")
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"jsonrpc":"2.0","id":` + string(call.ID) + `,"result":"0x10"}`))
	}))
	t.Cleanup(r.server.Close)
	return r
}

// url returns the endpoint URL, optionally with basic-auth userinfo spliced in.
func (r *recorder) url(userinfo string) string {
	if userinfo == "" {
		return r.server.URL
	}
	return strings.Replace(r.server.URL, "http://", "http://"+userinfo+"@", 1)
}

func newTestTransport(t *testing.T, rawURLs ...string) *failoverTransport {
	t.Helper()
	endpoints := make([]*url.URL, 0, len(rawURLs))
	redacted := make([]string, 0, len(rawURLs))
	manageAuth := false
	for _, raw := range rawURLs {
		u, err := url.Parse(raw)
		require.NoError(t, err)
		if u.User != nil {
			manageAuth = true
		}
		endpoints = append(endpoints, u)
		redacted = append(redacted, redactEndpoint(raw))
	}
	tr := &failoverTransport{
		name:          "L1",
		base:          newBaseTransport(defaultAttemptTimeouts()),
		endpoints:     endpoints,
		redacted:      redacted,
		manageAuth:    manageAuth,
		failbackAfter: defaultFailbackAfter,
		log:           tmlog.NewNopLogger(),
	}
	tr.lastProbe.Store(time.Now().UnixNano()) // as Dial does
	return tr
}

// post issues a request shaped like the one rpc/http.go builds: a POST whose body
// is wrapped in a NopCloser, which leaves GetBody nil.
func post(t *testing.T, tr http.RoundTripper) (*http.Response, error) {
	t.Helper()
	req, err := http.NewRequest(http.MethodPost, "http://placeholder.invalid", io.NopCloser(strings.NewReader(probeBody)))
	require.NoError(t, err)
	require.Nil(t, req.GetBody, "test request must mimic rpc/http.go, which leaves GetBody nil")
	req.ContentLength = int64(len(probeBody))
	req.Header.Set("Content-Type", "application/json")
	return tr.RoundTrip(req)
}

func TestFailoverSwitchesOnServerError(t *testing.T) {
	primary := newEndpoint(t, http.StatusServiceUnavailable)
	secondary := newEndpoint(t, http.StatusOK)
	tr := newTestTransport(t, primary.url(""), secondary.url(""))

	resp, err := post(t, tr)
	require.NoError(t, err)
	defer resp.Body.Close()

	assert.Equal(t, http.StatusOK, resp.StatusCode)
	assert.Equal(t, int32(1), primary.hits.Load())
	assert.Equal(t, int32(1), secondary.hits.Load())

	// The buffered request body must be replayed intact onto the second attempt.
	assert.Equal(t, probeBody, <-primary.bodies)
	assert.Equal(t, probeBody, <-secondary.bodies)

	// The response must reach the caller unread, for the rpc layer to decode.
	body, err := io.ReadAll(resp.Body)
	require.NoError(t, err)
	assert.Contains(t, string(body), `"result":"0x10"`)
}

func TestFailoverSwitchesOnConnectionRefused(t *testing.T) {
	dead := newEndpoint(t, http.StatusOK)
	deadURL := dead.url("")
	dead.server.Close() // nothing is listening any more

	secondary := newEndpoint(t, http.StatusOK)
	tr := newTestTransport(t, deadURL, secondary.url(""))

	resp, err := post(t, tr)
	require.NoError(t, err)
	defer resp.Body.Close()

	assert.Equal(t, http.StatusOK, resp.StatusCode)
	assert.Equal(t, int32(1), secondary.hits.Load())
}

func TestFailoverSticksToNewEndpoint(t *testing.T) {
	primary := newEndpoint(t, http.StatusInternalServerError)
	secondary := newEndpoint(t, http.StatusOK)
	tr := newTestTransport(t, primary.url(""), secondary.url(""))

	for i := 0; i < 3; i++ {
		resp, err := post(t, tr)
		require.NoError(t, err)
		resp.Body.Close()
	}

	// The dead primary is probed once, on the call that triggered the switch.
	// Later calls must not pay its cost again.
	assert.Equal(t, int32(1), primary.hits.Load())
	assert.Equal(t, int32(3), secondary.hits.Load())
}

func TestFailoverOnBadRequest(t *testing.T) {
	primary := newEndpoint(t, http.StatusBadRequest)
	secondary := newEndpoint(t, http.StatusOK)
	tr := newTestTransport(t, primary.url(""), secondary.url(""))

	resp, err := post(t, tr)
	require.NoError(t, err)
	defer resp.Body.Close()

	// A 400 is the gateway talking, not the node: a plan limit that differs per
	// provider, or plain HTTP sent to a TLS port. The next endpoint gets a turn.
	assert.Equal(t, http.StatusOK, resp.StatusCode)
	assert.Equal(t, int32(1), primary.hits.Load())
	assert.Equal(t, int32(1), secondary.hits.Load())
}

// newRawEndpoint starts an endpoint that replies with a fixed status, content
// type and body, for responses that are not valid JSON-RPC.
func newRawEndpoint(t *testing.T, status int, contentType, body string) *recorder {
	t.Helper()
	r := &recorder{bodies: make(chan string, 8), auths: make(chan string, 8)}
	r.server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		r.hits.Add(1)
		b, _ := io.ReadAll(req.Body)
		r.bodies <- string(b)
		r.auths <- req.Header.Get("Authorization")
		if contentType != "" {
			w.Header().Set("Content-Type", contentType)
		}
		w.WriteHeader(status)
		_, _ = w.Write([]byte(body))
	}))
	t.Cleanup(r.server.Close)
	return r
}

// TestFailoverOnHTMLBlockPage reproduces the failure seen on the devnet: when an
// endpoint's host stops existing, the corporate DNS resolver answers with a
// captive-portal address that serves HTTP 200 and an HTML block page. Judged on
// status alone that looks like success, so the node kept using a dead endpoint
// and every L1 read failed one layer up with "invalid character '<'".
func TestFailoverOnHTMLBlockPage(t *testing.T) {
	primary := newRawEndpoint(t, http.StatusOK, "text/html;charset=utf-8",
		"<!DOCTYPE html>\n<html lang=\"en\"><head><meta charset=\"UTF-8\">")
	secondary := newEndpoint(t, http.StatusOK)
	tr := newTestTransport(t, primary.url(""), secondary.url(""))

	resp, err := post(t, tr)
	require.NoError(t, err)
	defer resp.Body.Close()

	assert.Equal(t, int32(1), primary.hits.Load())
	assert.Equal(t, int32(1), secondary.hits.Load(), "an HTML body must be treated as endpoint failure")

	body, err := io.ReadAll(resp.Body)
	require.NoError(t, err)
	assert.Contains(t, string(body), `"result":"0x10"`)
}

// TestFailoverOnEmptyBody covers a 200 with nothing in it, which is not a
// JSON-RPC reply either.
func TestFailoverOnEmptyBody(t *testing.T) {
	primary := newRawEndpoint(t, http.StatusOK, "application/json", "")
	secondary := newEndpoint(t, http.StatusOK)
	tr := newTestTransport(t, primary.url(""), secondary.url(""))

	resp, err := post(t, tr)
	require.NoError(t, err)
	defer resp.Body.Close()
	assert.Equal(t, int32(1), secondary.hits.Load())
}

// TestNoFailoverOnJSONRPCError is the other half of the contract: when the
// endpoint answers with a well-formed JSON-RPC error, it is doing its job. The
// error belongs to the caller and must not send us to another endpoint, which
// would multiply load and return the same error anyway.
func TestNoFailoverOnJSONRPCError(t *testing.T) {
	primary := newRawEndpoint(t, http.StatusOK, "application/json",
		`{"jsonrpc":"2.0","id":1,"error":{"code":-32000,"message":"execution reverted"}}`)
	secondary := newEndpoint(t, http.StatusOK)
	tr := newTestTransport(t, primary.url(""), secondary.url(""))

	resp, err := post(t, tr)
	require.NoError(t, err)
	defer resp.Body.Close()

	assert.Equal(t, int32(1), primary.hits.Load())
	assert.Equal(t, int32(0), secondary.hits.Load(), "a JSON-RPC error is an answer, not an endpoint failure")
	body, err := io.ReadAll(resp.Body)
	require.NoError(t, err)
	assert.Contains(t, string(body), "execution reverted")
}

// TestNoFailoverOnBatchResponse guards the array form: batch replies are valid
// JSON-RPC and must survive the check.
func TestNoFailoverOnBatchResponse(t *testing.T) {
	primary := newRawEndpoint(t, http.StatusOK, "application/json",
		`[{"jsonrpc":"2.0","id":1,"result":"0x1"}]`)
	secondary := newEndpoint(t, http.StatusOK)
	tr := newTestTransport(t, primary.url(""), secondary.url(""))

	resp, err := post(t, tr)
	require.NoError(t, err)
	defer resp.Body.Close()
	assert.Equal(t, int32(0), secondary.hits.Load())
	body, err := io.ReadAll(resp.Body)
	require.NoError(t, err)
	assert.Equal(t, `[{"jsonrpc":"2.0","id":1,"result":"0x1"}]`, string(body),
		"the peeked byte must be handed back to the caller intact")
}

// TestNoFailoverOnLeadingWhitespace allows a body that starts with whitespace.
func TestNoFailoverOnLeadingWhitespace(t *testing.T) {
	primary := newRawEndpoint(t, http.StatusOK, "application/json",
		"\r\n  {\"jsonrpc\":\"2.0\",\"id\":1,\"result\":\"0x2\"}")
	secondary := newEndpoint(t, http.StatusOK)
	tr := newTestTransport(t, primary.url(""), secondary.url(""))

	resp, err := post(t, tr)
	require.NoError(t, err)
	defer resp.Body.Close()
	assert.Equal(t, int32(0), secondary.hits.Load())
	body, err := io.ReadAll(resp.Body)
	require.NoError(t, err)
	assert.Contains(t, string(body), `"result":"0x2"`)
}

// TestNoPeekOnCompressedBody: a compressed body cannot be inspected cheaply, so
// it is passed through rather than guessed at. Go's transport strips
// Content-Encoding when it does the decompression itself, so this only applies
// when a caller set Accept-Encoding explicitly via rpc.WithHeader.
func TestNoPeekOnCompressedBody(t *testing.T) {
	primary := &recorder{bodies: make(chan string, 8), auths: make(chan string, 8)}
	primary.server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		primary.hits.Add(1)
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Content-Encoding", "gzip")
		// Deliberately not valid JSON and not valid gzip: the point is that the
		// body is never looked at when it announces an encoding.
		_, _ = w.Write([]byte("\x1f\x8b\x08 not-json-but-compressed"))
	}))
	t.Cleanup(primary.server.Close)

	secondary := newEndpoint(t, http.StatusOK)
	tr := newTestTransport(t, primary.url(""), secondary.url(""))

	// Go's transport only leaves Content-Encoding on the response when it did not
	// add Accept-Encoding itself — otherwise it decompresses and strips the
	// header. Setting it explicitly reproduces the one condition under which the
	// guard is reachable, which is a caller using rpc.WithHeader.
	req, err := http.NewRequest(http.MethodPost, "http://placeholder.invalid", io.NopCloser(strings.NewReader(probeBody)))
	require.NoError(t, err)
	req.Header.Set("Accept-Encoding", "gzip")
	req.ContentLength = int64(len(probeBody))

	resp, err := tr.RoundTrip(req)
	require.NoError(t, err)
	defer resp.Body.Close()
	require.Equal(t, "gzip", resp.Header.Get("Content-Encoding"),
		"precondition: the transport must not have stripped Content-Encoding")
	assert.Equal(t, int32(1), primary.hits.Load())
	assert.Equal(t, int32(0), secondary.hits.Load(), "a compressed body must be passed through unexamined")
}

// TestFailoverOnHTMLBlockPageWithoutContentType pins that the decision is made
// on the body, not the header: the same block page with no Content-Type at all
// must still be rejected.
func TestFailoverOnHTMLBlockPageWithoutContentType(t *testing.T) {
	primary := newRawEndpoint(t, http.StatusOK, "", "<!DOCTYPE html><html></html>")
	secondary := newEndpoint(t, http.StatusOK)
	tr := newTestTransport(t, primary.url(""), secondary.url(""))

	resp, err := post(t, tr)
	require.NoError(t, err)
	defer resp.Body.Close()
	assert.Equal(t, int32(1), secondary.hits.Load())
}

// TestFailoverOnClientErrorWithHTMLBody: a 4xx carrying an HTML page is the
// shape of a gateway rejecting the request before the node ever sees it (wrong
// path, revoked key). It used to be returned verbatim; it now fails over.
func TestFailoverOnClientErrorWithHTMLBody(t *testing.T) {
	primary := newRawEndpoint(t, http.StatusNotFound, "text/html", "<html>not found</html>")
	secondary := newEndpoint(t, http.StatusOK)
	tr := newTestTransport(t, primary.url(""), secondary.url(""))

	resp, err := post(t, tr)
	require.NoError(t, err)
	defer resp.Body.Close()
	assert.Equal(t, http.StatusOK, resp.StatusCode)
	assert.Equal(t, int32(1), secondary.hits.Load())
}

// breakableConn fails writes once the test flips its flag, while reads keep
// delegating to the real connection. That combination is what produces net/http's
// nothingWrittenError: the write fails before a single byte reaches the wire, and
// because the read side never sees a close, readLoop does not evict the
// connection from the idle pool first (transport.go removeIdleConn).
type breakableConn struct {
	net.Conn
	broken *atomic.Bool
}

func (c *breakableConn) Write(b []byte) (int, error) {
	if c.broken.Load() {
		return 0, errors.New("simulated dead pooled connection")
	}
	return c.Conn.Write(b)
}

// TestStalePooledConnectionRetriesSameEndpoint pins that a connection dying in
// the pool is not mistaken for the endpoint being down.
//
// net/http can re-send such a request on a fresh connection by itself, but only
// if it can rewind the body: shouldRetryRequest's nothingWrittenError branch
// returns `req.outgoingLength() == 0 || req.GetBody != nil`, and a POST with a
// body and no GetBody fails both. Without GetBody the error surfaces here
// instead, and the sticky failover then demotes a perfectly healthy primary for
// the rest of the process's life.
func TestStalePooledConnectionRetriesSameEndpoint(t *testing.T) {
	primary := newEndpoint(t, http.StatusOK)
	secondary := newEndpoint(t, http.StatusOK)

	var broken atomic.Bool
	var dials atomic.Int32
	dialer := &net.Dialer{Timeout: 5 * time.Second}
	base := http.DefaultTransport.(*http.Transport).Clone()
	base.DialContext = func(ctx context.Context, network, addr string) (net.Conn, error) {
		conn, err := dialer.DialContext(ctx, network, addr)
		if err != nil {
			return nil, err
		}
		// Only the first connection — the one that will be reused — is breakable.
		// A redial must succeed, which is what the retry depends on.
		if dials.Add(1) == 1 {
			return &breakableConn{Conn: conn, broken: &broken}, nil
		}
		return conn, nil
	}

	tr := newTestTransport(t, primary.url(""), secondary.url(""))
	tr.base = base

	// First call establishes the connection. Draining the body is what returns it
	// to the idle pool.
	resp, err := post(t, tr)
	require.NoError(t, err)
	_, err = io.Copy(io.Discard, resp.Body)
	require.NoError(t, err)
	require.NoError(t, resp.Body.Close())
	require.Equal(t, int32(1), primary.hits.Load())

	// The pooled connection dies without the client noticing.
	broken.Store(true)

	resp, err = post(t, tr)
	require.NoError(t, err)
	defer resp.Body.Close()

	assert.Equal(t, int32(0), secondary.hits.Load(),
		"a connection that died in the pool is not an endpoint failure and must not trigger failover")
	assert.Equal(t, int32(2), primary.hits.Load(),
		"the request should have been re-sent to the same endpoint on a fresh connection")
	assert.Equal(t, int32(0), tr.cur.Load(), "the sticky endpoint must still be the primary")

	body, err := io.ReadAll(resp.Body)
	require.NoError(t, err)
	assert.Contains(t, string(body), `"result":"0x10"`)
}

// TestAttemptSuppliesGetBody is the narrow contract the retry above depends on.
func TestAttemptSuppliesGetBody(t *testing.T) {
	only := newEndpoint(t, http.StatusOK)
	tr := newTestTransport(t, only.url(""), only.url(""))

	var captured *http.Request
	tr.base = roundTripFunc(func(req *http.Request) (*http.Response, error) {
		captured = req
		return &http.Response{
			StatusCode: http.StatusOK,
			Header:     http.Header{"Content-Type": {"application/json"}},
			Body:       io.NopCloser(strings.NewReader(`{"jsonrpc":"2.0","id":1,"result":"0x1"}`)),
		}, nil
	})

	resp, err := post(t, tr)
	require.NoError(t, err)
	defer resp.Body.Close()

	require.NotNil(t, captured)
	require.NotNil(t, captured.GetBody, "net/http needs GetBody to rewind a POST body")
	rewound, err := captured.GetBody()
	require.NoError(t, err)
	replayed, err := io.ReadAll(rewound)
	require.NoError(t, err)
	assert.Equal(t, probeBody, string(replayed), "GetBody must yield the full original body")
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(req *http.Request) (*http.Response, error) { return f(req) }

// --- #4: credentials are per endpoint, so 401/403 must move on ---

// TestFailoverOnUnauthorized covers an expired or revoked key on the primary.
// Endpoints can carry their own credentials, so 401 on one says nothing about
// the next; refusing to move would blind the caller while a working fallback
// sat idle.
func TestFailoverOnUnauthorized(t *testing.T) {
	primary := newEndpoint(t, http.StatusUnauthorized)
	secondary := newEndpoint(t, http.StatusOK)
	tr := newTestTransport(t, primary.url("alice:expired"), secondary.url("bob:valid"))

	resp, err := post(t, tr)
	require.NoError(t, err)
	defer resp.Body.Close()

	assert.Equal(t, http.StatusOK, resp.StatusCode)
	assert.Equal(t, int32(1), secondary.hits.Load())
}

// TestFailoverOnForbidden covers an exhausted quota, which hosted providers
// report as 403.
func TestFailoverOnForbidden(t *testing.T) {
	primary := newEndpoint(t, http.StatusForbidden)
	secondary := newEndpoint(t, http.StatusOK)
	tr := newTestTransport(t, primary.url(""), secondary.url(""))

	resp, err := post(t, tr)
	require.NoError(t, err)
	defer resp.Body.Close()
	assert.Equal(t, int32(1), secondary.hits.Load())
}

// TestFailoverOnAnyNon200 pins the rule that only 200 counts as an answer. The
// 4xx here were all observed from real providers for reasons that are the
// endpoint's, not the request's: 400 for a per-plan eth_getLogs range limit and
// for plain HTTP sent to a TLS port, 402 for an exhausted quota, 404 for a wrong
// path, 410 for a discontinued endpoint. 202 and 204 are successes that carry no
// JSON-RPC reply.
func TestFailoverOnAnyNon200(t *testing.T) {
	for _, status := range []int{
		http.StatusAccepted, http.StatusNoContent,
		http.StatusBadRequest, http.StatusPaymentRequired, http.StatusNotFound,
		http.StatusMethodNotAllowed, http.StatusGone,
	} {
		primary := newEndpoint(t, status)
		secondary := newEndpoint(t, http.StatusOK)
		tr := newTestTransport(t, primary.url(""), secondary.url(""))

		resp, err := post(t, tr)
		require.NoError(t, err, "status %d", status)
		resp.Body.Close()
		assert.Equal(t, http.StatusOK, resp.StatusCode, "status %d must fail over", status)
		assert.Equal(t, int32(1), secondary.hits.Load(), "status %d must fail over", status)
		assert.Equal(t, int32(1), tr.cur.Load(), "status %d must move off the primary", status)
	}
}

// TestAllEndpointsRejectingDoesNotFlap: a request every endpoint answers with a
// non-200 costs one attempt each and ends in an error. cur must not move, since
// it only follows an endpoint that succeeded — otherwise a genuinely bad request
// would bounce the node between endpoints.
func TestAllEndpointsRejectingDoesNotFlap(t *testing.T) {
	primary := newEndpoint(t, http.StatusBadRequest)
	secondary := newEndpoint(t, http.StatusBadRequest)
	tr := newTestTransport(t, primary.url(""), secondary.url(""))

	for i := 0; i < 3; i++ {
		resp, err := post(t, tr)
		if resp != nil {
			_ = resp.Body.Close()
		}
		require.Error(t, err)
		require.Nil(t, resp)
		<-primary.bodies
		<-primary.auths
		<-secondary.bodies
		<-secondary.auths
	}
	assert.Equal(t, int32(0), tr.cur.Load(), "cur must stay put when nothing succeeded")
	assert.Equal(t, int32(3), primary.hits.Load())
	assert.Equal(t, int32(3), secondary.hits.Load())
}

// --- #5: a malformed endpoint must not leak its credentials into the error ---

func TestDialErrorDoesNotLeakCredentials(t *testing.T) {
	const secret = "s3cr3t-api-key"
	// A control character makes url.Parse fail; its own error text embeds the raw
	// URL, which is exactly what must not reach the caller.
	bad := "http://user:" + secret + "@rpc.example.com/v3/" + secret + "/\x7f"

	_, err := Dial(context.Background(), "L1", bad+",http://ok.invalid", tmlog.NewNopLogger())
	require.Error(t, err)
	assert.NotContains(t, err.Error(), secret, "error must not echo credentials from the raw URL")
	assert.Contains(t, err.Error(), "is not a valid URL")
}

func TestDialRejectsEndpointWithoutHost(t *testing.T) {
	// "http://:8545" parses with a non-empty Host of ":8545" and no host at all,
	// so checking Host alone would let it through.
	for _, bad := range []string{"http://", "http://:8545"} {
		_, err := Dial(context.Background(), "L1", bad+",http://ok.invalid", tmlog.NewNopLogger())
		require.Error(t, err, "endpoint %q must be rejected", bad)
		assert.Contains(t, err.Error(), "has no host")
	}
}

// TestRuntimeErrorDoesNotLeakCredentials covers the error path that outlives
// startup: when every endpoint fails, http.Client wraps the transport error in a
// url.Error carrying the request URL, and its stripPassword only masks userinfo —
// an API key in the path would ride along into every caller's error log.
func TestRuntimeErrorDoesNotLeakCredentials(t *testing.T) {
	const secret = "s3cr3t-api-key"
	a := newEndpoint(t, http.StatusOK)
	b := newEndpoint(t, http.StatusOK)
	// The key in the path is how hosted providers embed it (Infura /v3/, Alchemy /v2/).
	urlA := a.url("") + "/v3/" + secret
	urlB := b.url("") + "/v3/" + secret
	a.server.Close() // both refuse connections, so the call fails at runtime
	b.server.Close()

	client, err := Dial(context.Background(), "L1", urlA+","+urlB, tmlog.NewNopLogger())
	require.NoError(t, err)
	defer client.Close()

	_, err = client.BlockNumber(context.Background())
	require.Error(t, err)
	assert.NotContains(t, err.Error(), secret,
		"the URL http.Client reports on a transport error must not carry the API key")
}

// TestFailoverOnRedirect: attempt() rewrites every request's URL to its endpoint,
// so a redirect target would be discarded and the same endpoint asked again until
// http.Client gives up after ten hops. Treating 3xx as an endpoint failure is
// what keeps that from happening.
func TestFailoverOnRedirect(t *testing.T) {
	redirecting := &recorder{bodies: make(chan string, 8), auths: make(chan string, 8)}
	redirecting.server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		redirecting.hits.Add(1)
		w.Header().Set("Location", "https://elsewhere.invalid/rpc")
		w.WriteHeader(http.StatusFound)
	}))
	t.Cleanup(redirecting.server.Close)

	secondary := newEndpoint(t, http.StatusOK)
	tr := newTestTransport(t, redirecting.url(""), secondary.url(""))

	resp, err := post(t, tr)
	require.NoError(t, err)
	defer resp.Body.Close()

	assert.Equal(t, http.StatusOK, resp.StatusCode)
	assert.Equal(t, int32(1), redirecting.hits.Load(), "the redirect must be asked once, not looped over")
	assert.Equal(t, int32(1), secondary.hits.Load())
}

// --- #6: a recovered primary is re-adopted ---

func TestFailsBackToPrimaryAfterWindow(t *testing.T) {
	primary := newRecoverableEndpoint(t)
	secondary := newEndpoint(t, http.StatusOK)
	tr := newTestTransport(t, primary.url(""), secondary.url(""))
	tr.failbackAfter = time.Millisecond

	primary.healthy.Store(false)
	resp, err := post(t, tr)
	require.NoError(t, err)
	resp.Body.Close()
	require.Equal(t, int32(1), tr.cur.Load(), "should have moved to the secondary")

	primary.healthy.Store(true)
	time.Sleep(2 * time.Millisecond) // let the failback window elapse

	resp, err = post(t, tr)
	require.NoError(t, err)
	resp.Body.Close()

	assert.Equal(t, int32(0), tr.cur.Load(), "a healthy primary must be re-adopted")
	assert.Equal(t, int32(1), secondary.hits.Load(), "the secondary should not have been needed again")
}

// TestFailbackProbeRejectsPrimaryAnsweringNon200 is the regression test for
// passing a status through. When 410 was handed to the caller, RoundTrip saw a
// nil error from the primary, re-adopted it on the failback probe, and stayed
// there: a working fallback was displaced by an endpoint that rejected every
// call, and nothing probes away from the primary.
func TestFailbackProbeRejectsPrimaryAnsweringNon200(t *testing.T) {
	primary := newRawEndpoint(t, http.StatusGone, "application/json",
		`{"error":"This endpoint has been discontinued."}`)
	secondary := newRecoverableEndpoint(t)
	tr := newTestTransport(t, primary.url(""), secondary.url(""))
	tr.failbackAfter = time.Millisecond
	tr.cur.Store(1) // running on the fallback

	time.Sleep(2 * time.Millisecond) // let the failback window elapse

	for i := 0; i < 3; i++ {
		resp, err := post(t, tr)
		require.NoError(t, err)
		assert.Equal(t, http.StatusOK, resp.StatusCode)
		resp.Body.Close()
		for len(primary.bodies) > 0 {
			<-primary.bodies
			<-primary.auths
		}
	}
	assert.Equal(t, int32(1), tr.cur.Load(), "a primary answering 410 must not be re-adopted")
	assert.Equal(t, int32(3), secondary.hits.Load(), "every call must have been served by the fallback")
}

// TestNormalCallDoesNotTouchProbeWindow pins that the failback clock is only
// advanced when the primary is actually tried: if every successful call restamped
// it, a busy node would never reach the window and the primary would never be
// retried.
func TestNormalCallDoesNotTouchProbeWindow(t *testing.T) {
	only := newEndpoint(t, http.StatusOK)
	tr := newTestTransport(t, only.url(""), only.url(""))
	tr.lastProbe.Store(12345)

	for i := 0; i < 3; i++ {
		resp, err := post(t, tr)
		require.NoError(t, err)
		resp.Body.Close()
	}

	assert.Equal(t, int64(12345), tr.lastProbe.Load(),
		"a call served by the endpoint already in use must not move the failback clock")
}

// TestSwitchDoesNotPostponeProbe: only dueForPrimaryProbe advances the failback
// clock. If switching endpoints stamped it too, fallbacks flapping faster than
// failbackAfter would keep pushing the next probe out and the primary would never
// be retried.
func TestSwitchDoesNotPostponeProbe(t *testing.T) {
	primary := newEndpoint(t, http.StatusServiceUnavailable)
	secondary := newEndpoint(t, http.StatusOK)
	tr := newTestTransport(t, primary.url(""), secondary.url(""))

	// Long window, so no probe is due during this call and the clock can only
	// change if the switch itself stamps it.
	tr.failbackAfter = time.Hour
	stamp := time.Now().Add(-time.Minute).UnixNano()
	tr.lastProbe.Store(stamp)

	resp, err := post(t, tr)
	require.NoError(t, err)
	resp.Body.Close()

	require.Equal(t, int32(1), tr.cur.Load(), "should have switched to the secondary")
	assert.Equal(t, stamp, tr.lastProbe.Load(), "a switch must leave the failback clock alone")
}

// TestSwitchAfterWindowElapsedReprobesOnce is the accepted cost of the above: a
// switch that happens once the window has already passed is followed by one
// immediate re-probe. That also means a primary which only blipped is picked back
// up at once rather than after a full window.
func TestSwitchAfterWindowElapsedReprobesOnce(t *testing.T) {
	primary := newRecoverableEndpoint(t)
	secondary := newEndpoint(t, http.StatusOK)
	tr := newTestTransport(t, primary.url(""), secondary.url(""))
	tr.failbackAfter = time.Millisecond

	primary.healthy.Store(false)
	resp, err := post(t, tr)
	require.NoError(t, err)
	resp.Body.Close()
	require.Equal(t, int32(1), tr.cur.Load())
	require.Equal(t, int32(1), primary.hits.Load())

	time.Sleep(2 * time.Millisecond) // window elapses while still on the fallback

	// Primary came back between the two calls, so the re-probe adopts it again.
	primary.healthy.Store(true)
	resp, err = post(t, tr)
	require.NoError(t, err)
	resp.Body.Close()

	assert.Equal(t, int32(2), primary.hits.Load(), "the primary is re-probed once the window has passed")
	assert.Equal(t, int32(0), tr.cur.Load(), "and re-adopted now that it answers")
}

func TestDoesNotProbePrimaryEveryCallWhileItIsDown(t *testing.T) {
	primary := newEndpoint(t, http.StatusServiceUnavailable)
	secondary := newEndpoint(t, http.StatusOK)
	tr := newTestTransport(t, primary.url(""), secondary.url(""))
	// Long window: the first call switches away, later calls must not re-probe.
	tr.failbackAfter = time.Hour

	for i := 0; i < 4; i++ {
		resp, err := post(t, tr)
		require.NoError(t, err)
		resp.Body.Close()
	}

	assert.Equal(t, int32(1), primary.hits.Load(),
		"the dead primary is probed once, not on every call")
	assert.Equal(t, int32(4), secondary.hits.Load())
}

// newRecoverableEndpoint serves 503 or a valid reply depending on a flag, so a
// test can bring an endpoint back up.
func newRecoverableEndpoint(t *testing.T) *recorder {
	t.Helper()
	r := &recorder{bodies: make(chan string, 8), auths: make(chan string, 8)}
	r.healthy.Store(true)
	r.server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		r.hits.Add(1)
		if !r.healthy.Load() {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"jsonrpc":"2.0","id":1,"result":"0x10"}`))
	}))
	t.Cleanup(r.server.Close)
	return r
}

// --- a body that stops arriving must be bounded, not block forever ---

// newStallingEndpoint starts an endpoint that writes its headers and prefix,
// flushes them onto the wire, and then stops writing without closing the
// connection — the shape neither ResponseHeaderTimeout nor a TCP error catches.
// The returned channel must be closed by the test before its server is torn
// down, since httptest.Server.Close waits for outstanding handlers.
func newStallingEndpoint(t *testing.T, prefix string) (*recorder, chan struct{}) {
	t.Helper()
	release := make(chan struct{})
	r := &recorder{bodies: make(chan string, 8), auths: make(chan string, 8)}
	r.server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		r.hits.Add(1)
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		if prefix != "" {
			_, _ = io.WriteString(w, prefix)
		}
		w.(http.Flusher).Flush()
		<-release
	}))
	t.Cleanup(r.server.Close)
	return r, release
}

// TestFailoverWhenBodyNeverArrives: the stall lands inside requireJSONBody's
// peek, which is still inside the attempt, so it is a normal endpoint failure and
// the next endpoint serves the call.
func TestFailoverWhenBodyNeverArrives(t *testing.T) {
	primary, release := newStallingEndpoint(t, "")
	defer close(release)
	secondary := newEndpoint(t, http.StatusOK)

	tr := newTestTransport(t, primary.url(""), secondary.url(""))
	to := defaultAttemptTimeouts()
	to.idleRead = 100 * time.Millisecond
	tr.base = newBaseTransport(to)

	started := time.Now()
	resp, err := post(t, tr)
	require.NoError(t, err)
	defer resp.Body.Close()

	assert.Equal(t, int32(1), primary.hits.Load())
	assert.Equal(t, int32(1), secondary.hits.Load(), "a body that never arrives is an endpoint failure")
	assert.Less(t, time.Since(started), 5*time.Second, "must not have waited indefinitely on the stalled endpoint")

	body, err := io.ReadAll(resp.Body)
	require.NoError(t, err)
	assert.Contains(t, string(body), `"result":"0x10"`)
}

// TestStalledBodyMidStreamFailsBounded is the residual case: enough bytes arrive
// to satisfy the peek, so the response is handed up and the stall happens past
// the failover decision point. No switch is possible there — but the read must
// fail rather than hang, which is what lets L1Tracker's loop iterate again and
// its halt gate keep working.
func TestStalledBodyMidStreamFailsBounded(t *testing.T) {
	primary, release := newStallingEndpoint(t, `{"jsonrpc":"2.0",`)
	defer close(release)
	secondary := newEndpoint(t, http.StatusOK)

	tr := newTestTransport(t, primary.url(""), secondary.url(""))
	to := defaultAttemptTimeouts()
	to.idleRead = 100 * time.Millisecond
	tr.base = newBaseTransport(to)

	resp, err := post(t, tr)
	require.NoError(t, err)
	defer resp.Body.Close()
	require.Equal(t, int32(0), secondary.hits.Load(), "the peek succeeded, so this call does not fail over")

	started := time.Now()
	_, err = io.ReadAll(resp.Body)
	require.Error(t, err, "a stalled body must fail rather than block forever")
	assert.Less(t, time.Since(started), 5*time.Second)
}

// TestReusedPooledConnectionGetsFreshIdleWindow pins idleReadConn.Write. A
// connection resting in the pool already has a Read pending, whose deadline was
// set when it went idle. Without refreshing it on the next request, the response
// only gets what is left of that window: here the connection has been idle for
// 700ms of its 1s, so a reply that takes 500ms would be cut off at 300ms and a
// healthy endpoint reported as failed.
func TestReusedPooledConnectionGetsFreshIdleWindow(t *testing.T) {
	var hits atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		_, _ = io.Copy(io.Discard, req.Body)
		if hits.Add(1) == 2 {
			time.Sleep(500 * time.Millisecond) // well inside idleRead
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"jsonrpc":"2.0","id":1,"result":"0x10"}`))
	}))
	t.Cleanup(server.Close)

	tr := newBaseTransport(attemptTimeouts{dial: time.Second, responseHeader: 5 * time.Second, idleRead: time.Second})
	t.Cleanup(tr.CloseIdleConnections)

	do := func() (reused bool, err error) {
		trace := &httptrace.ClientTrace{GotConn: func(info httptrace.GotConnInfo) { reused = info.Reused }}
		req, reqErr := http.NewRequestWithContext(httptrace.WithClientTrace(context.Background(), trace),
			http.MethodPost, server.URL, strings.NewReader(probeBody))
		require.NoError(t, reqErr)
		resp, err := tr.RoundTrip(req)
		if err != nil {
			return reused, err
		}
		_, _ = io.Copy(io.Discard, resp.Body)
		return reused, resp.Body.Close()
	}

	_, err := do()
	require.NoError(t, err)

	time.Sleep(700 * time.Millisecond) // the connection rests in the pool

	reused, err := do()
	if !reused {
		// The machine was slow enough for the idle connection to expire first, so
		// this run did not exercise the case; it is not a failure of the code.
		t.Skip("the pooled connection was not reused; timing too slow to exercise the case")
	}
	require.NoError(t, err, "a reply inside idleRead must not be cut short by time the connection spent idle")
}

// TestHTTP2IsDisabled pins the assumption idleRead rests on. Under HTTP/2 one
// connection carries many concurrent streams, so traffic on any of them would
// push a per-connection read deadline forward and a single stalled stream would
// be unbounded again. The server here offers h2 over ALPN; the transport must
// still come back on HTTP/1.1.
func TestHTTP2IsDisabled(t *testing.T) {
	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"jsonrpc":"2.0","id":1,"result":"0x10"}`))
	}))
	srv.EnableHTTP2 = true
	srv.StartTLS()
	t.Cleanup(srv.Close)

	// Control: without this the assertion below would also pass against a server
	// that never offered h2 in the first place.
	ctrl, err := srv.Client().Post(srv.URL, "application/json", strings.NewReader(probeBody))
	require.NoError(t, err)
	require.NoError(t, ctrl.Body.Close())
	require.Equal(t, "HTTP/2.0", ctrl.Proto, "precondition: the test server must offer HTTP/2")

	tr := newTestTransport(t, srv.URL, srv.URL)
	base := newBaseTransport(defaultAttemptTimeouts())
	// Trust the test server's certificate, but only that: replacing the whole TLS
	// config would re-advertise h2 over ALPN, and the server would then select a
	// protocol the HTTP/1.x code cannot read.
	base.TLSClientConfig.RootCAs = srv.Client().Transport.(*http.Transport).TLSClientConfig.RootCAs
	tr.base = base

	resp, err := post(t, tr)
	require.NoError(t, err)
	defer resp.Body.Close()

	assert.Equal(t, "HTTP/1.1", resp.Proto,
		"HTTP/2 must stay disabled: idleRead is a per-connection bound and needs one request per connection")
}

func TestFailoverOnTooManyRequests(t *testing.T) {
	primary := newEndpoint(t, http.StatusTooManyRequests)
	secondary := newEndpoint(t, http.StatusOK)
	tr := newTestTransport(t, primary.url(""), secondary.url(""))

	resp, err := post(t, tr)
	require.NoError(t, err)
	defer resp.Body.Close()

	assert.Equal(t, http.StatusOK, resp.StatusCode)
	assert.Equal(t, int32(1), secondary.hits.Load())
}

func TestFailoverAllEndpointsFail(t *testing.T) {
	primary := newEndpoint(t, http.StatusBadGateway)
	secondary := newEndpoint(t, http.StatusServiceUnavailable)
	tr := newTestTransport(t, primary.url(""), secondary.url(""))

	resp, err := post(t, tr)
	if resp != nil {
		_ = resp.Body.Close()
	}
	require.Error(t, err)
	assert.Nil(t, resp)
	assert.Contains(t, err.Error(), "all 2 rpc endpoints failed")
	assert.Equal(t, int32(1), primary.hits.Load())
	assert.Equal(t, int32(1), secondary.hits.Load())
}

func TestFailoverAppliesPerEndpointBasicAuth(t *testing.T) {
	primary := newEndpoint(t, http.StatusServiceUnavailable)
	secondary := newEndpoint(t, http.StatusOK)
	tr := newTestTransport(t, primary.url("alice:primary-secret"), secondary.url("bob:secondary-secret"))

	// http.Client.send would have stamped the primary's credentials on the
	// request before RoundTrip; reproduce that so the test covers the leak.
	req, err := http.NewRequest(http.MethodPost, primary.url("alice:primary-secret"), io.NopCloser(strings.NewReader(probeBody)))
	require.NoError(t, err)
	req.SetBasicAuth("alice", "primary-secret")
	resp, err := tr.RoundTrip(req)
	require.NoError(t, err)
	defer resp.Body.Close()

	primaryAuth, secondaryAuth := <-primary.auths, <-secondary.auths
	assert.NotEmpty(t, primaryAuth)
	assert.NotEqual(t, primaryAuth, secondaryAuth, "primary credentials must not be forwarded to the secondary endpoint")

	user, pass, ok := (&http.Request{Header: http.Header{"Authorization": {secondaryAuth}}}).BasicAuth()
	require.True(t, ok)
	assert.Equal(t, "bob", user)
	assert.Equal(t, "secondary-secret", pass)
}

func TestFailoverDropsInheritedAuthWhenEndpointHasNone(t *testing.T) {
	primary := newEndpoint(t, http.StatusServiceUnavailable)
	secondary := newEndpoint(t, http.StatusOK)
	tr := newTestTransport(t, primary.url("alice:primary-secret"), secondary.url(""))

	req, err := http.NewRequest(http.MethodPost, primary.url("alice:primary-secret"), io.NopCloser(strings.NewReader(probeBody)))
	require.NoError(t, err)
	req.SetBasicAuth("alice", "primary-secret")
	resp, err := tr.RoundTrip(req)
	require.NoError(t, err)
	defer resp.Body.Close()

	<-primary.auths
	assert.Empty(t, <-secondary.auths, "an endpoint without userinfo must not receive another endpoint's credentials")
}

// TestDialFailoverThroughEthclient checks the whole stack: a dead primary, and
// ethclient decoding a real JSON-RPC response served by the secondary.
func TestDialFailoverThroughEthclient(t *testing.T) {
	dead := newEndpoint(t, http.StatusOK)
	deadURL := dead.url("")
	dead.server.Close()

	secondary := newEndpoint(t, http.StatusOK)

	client, err := Dial(context.Background(), "L1", deadURL+" , "+secondary.url(""), tmlog.NewNopLogger())
	require.NoError(t, err)
	defer client.Close()

	height, err := client.BlockNumber(context.Background())
	require.NoError(t, err)
	assert.Equal(t, uint64(0x10), height)
	// Two requests: Dial's startup chain ID check, then the call above.
	assert.Equal(t, int32(2), secondary.hits.Load())
}

// newChainEndpoint starts an endpoint that answers eth_chainId with chainID and
// any other method with a fixed result.
func newChainEndpoint(t *testing.T, chainID string) *httptest.Server {
	t.Helper()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		var call struct {
			Method string `json:"method"`
		}
		_ = json.NewDecoder(req.Body).Decode(&call)
		result := "0x10"
		if call.Method == "eth_chainId" {
			result = chainID
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"jsonrpc":"2.0","id":1,"result":"` + result + `"}`))
	}))
	t.Cleanup(server.Close)
	return server
}

// metricValue reads one sample of a morphnode_rpc_* metric from the default
// registry: the one carrying all of the given labels. ok is false when there is
// none.
func metricValue(t *testing.T, name string, labels map[string]string) (value float64, ok bool) {
	t.Helper()
	families, err := stdprometheus.DefaultGatherer.Gather()
	require.NoError(t, err)
	for _, family := range families {
		if family.GetName() != "morphnode_rpc_"+name {
			continue
		}
	samples:
		for _, m := range family.GetMetric() {
			matched := 0
			for _, l := range m.GetLabel() {
				want, asked := labels[l.GetName()]
				if !asked {
					continue
				}
				if want != l.GetValue() {
					continue samples
				}
				matched++
			}
			if matched != len(labels) {
				continue
			}
			// Several samples carrying these labels would make the answer depend on
			// gathering order: the caller has to say which one it means.
			require.False(t, ok, "labels %v match more than one %s sample", labels, name)
			ok = true
			if m.GetGauge() != nil {
				value = m.GetGauge().GetValue()
			} else {
				value = m.GetCounter().GetValue()
			}
		}
	}
	return value, ok
}

func endpointUpValue(t *testing.T, target, endpoint string) float64 {
	t.Helper()
	v, ok := metricValue(t, "endpoint_up", map[string]string{"target": target, "endpoint": endpoint})
	require.True(t, ok, "no endpoint_up sample for %s", endpoint)
	return v
}

// TestDialChecksReachabilityOnly: with every endpoint answering, the health check
// Dial runs marks them all up and logs nothing. It deliberately does not compare
// chain IDs — which chain an endpoint is on is the operator's business — so two
// endpoints that disagree must not keep the node from starting.
func TestDialChecksReachabilityOnly(t *testing.T) {
	a := newChainEndpoint(t, "0x88bb0")
	b := newChainEndpoint(t, "0x1")

	var logs bytes.Buffer
	client, err := Dial(context.Background(), t.Name(), a.URL+","+b.URL, tmlog.NewTMLogger(tmlog.NewSyncWriter(&logs)))
	require.NoError(t, err)
	client.Close()
	assert.Equal(t, 1.0, endpointUpValue(t, t.Name(), a.URL))
	assert.Equal(t, 1.0, endpointUpValue(t, t.Name(), b.URL))
	assert.NotContains(t, logs.String(), "did not answer the health check")
}

// TestDialStartsWhenAnEndpointIsUnreachable: an endpoint that is down at startup
// is reported, in the metric and in the log, but must not keep the node from
// starting on the ones that work — that is what configuring more than one is for.
func TestDialStartsWhenAnEndpointIsUnreachable(t *testing.T) {
	const secret = "s3cr3t-api-key"
	up := newChainEndpoint(t, "0x88bb0")
	down := newChainEndpoint(t, "0x88bb0")
	downURL := down.URL
	down.Close()

	var logs bytes.Buffer
	client, err := Dial(context.Background(), t.Name(), up.URL+","+downURL+"/v3/"+secret,
		tmlog.NewTMLogger(tmlog.NewSyncWriter(&logs)))
	require.NoError(t, err)
	t.Cleanup(client.Close)

	assert.Equal(t, 1.0, endpointUpValue(t, t.Name(), up.URL))
	assert.Equal(t, 0.0, endpointUpValue(t, t.Name(), downURL), "the endpoint label is the redacted URL")
	assert.Contains(t, logs.String(), "did not answer the health check")
	assert.Contains(t, logs.String(), downURL, "the log must name the endpoint that is down")
	assert.NotContains(t, logs.String(), secret)

	number, err := client.BlockNumber(context.Background())
	require.NoError(t, err)
	assert.Equal(t, uint64(16), number)
}

// TestDialStartsWhenNoEndpointAnswers: with every endpoint down Dial behaves as
// the single-endpoint path always has — it returns a client and the failure
// surfaces on the first call.
func TestDialStartsWhenNoEndpointAnswers(t *testing.T) {
	a := newChainEndpoint(t, "0x1")
	b := newChainEndpoint(t, "0x1")
	urlA, urlB := a.URL, b.URL
	a.Close()
	b.Close()

	client, err := Dial(context.Background(), "L1", urlA+","+urlB, tmlog.NewNopLogger())
	require.NoError(t, err)
	t.Cleanup(client.Close)
	_, err = client.BlockNumber(context.Background())
	require.Error(t, err)
}

// TestDialReportsEndpointRejectingTheCheck: an endpoint that is reachable but
// answers the health check with a non-200 is reported like one that is down.
func TestDialReportsEndpointRejectingTheCheck(t *testing.T) {
	good := newChainEndpoint(t, "0x88bb0")
	rejecting := newEndpoint(t, http.StatusUnauthorized)

	var logs bytes.Buffer
	client, err := Dial(context.Background(), t.Name(), good.URL+","+rejecting.url(""),
		tmlog.NewTMLogger(tmlog.NewSyncWriter(&logs)))
	require.NoError(t, err)
	client.Close()
	assert.Equal(t, 0.0, endpointUpValue(t, t.Name(), rejecting.url("")))
	assert.Contains(t, logs.String(), "did not answer the health check")
	assert.Contains(t, logs.String(), "401")
}

// TestMetricsFollowFailoverAndFailback: the metrics are what an operator alerts
// on, so they must tell the same story as the transport: which endpoint failed,
// which one is in use, and how often that changed.
func TestMetricsFollowFailoverAndFailback(t *testing.T) {
	primary := newRecoverableEndpoint(t)
	secondary := newEndpoint(t, http.StatusOK)
	tr := newTestTransport(t, primary.url(""), secondary.url(""))
	tr.name = t.Name() // metrics are keyed by target; keep this test's apart
	tr.failbackAfter = time.Millisecond
	target := map[string]string{"target": t.Name()}
	onPrimary := map[string]string{"target": t.Name(), "endpoint": primary.url("")}
	// Counters live for the whole process; compare against where they started so
	// the test also holds under -count.
	failuresBefore, _ := metricValue(t, "endpoint_failures_total", onPrimary)
	switchesBefore, _ := metricValue(t, "endpoint_switches_total", target)

	primary.healthy.Store(false)
	resp, err := post(t, tr)
	require.NoError(t, err)
	_ = resp.Body.Close()

	assert.Equal(t, 0.0, endpointUpValue(t, t.Name(), primary.url("")))
	assert.Equal(t, 1.0, endpointUpValue(t, t.Name(), secondary.url("")))
	failures, _ := metricValue(t, "endpoint_failures_total", onPrimary)
	assert.Equal(t, failuresBefore+1, failures)
	active, _ := metricValue(t, "active_endpoint", target)
	assert.Equal(t, 1.0, active, "the fallback is in use")
	switches, _ := metricValue(t, "endpoint_switches_total", target)
	assert.Equal(t, switchesBefore+1, switches)

	primary.healthy.Store(true)
	time.Sleep(2 * time.Millisecond) // let the failback window elapse
	resp, err = post(t, tr)
	require.NoError(t, err)
	_ = resp.Body.Close()

	assert.Equal(t, 1.0, endpointUpValue(t, t.Name(), primary.url("")))
	active, _ = metricValue(t, "active_endpoint", target)
	assert.Equal(t, 0.0, active, "back on the primary")
	switches, _ = metricValue(t, "endpoint_switches_total", target)
	assert.Equal(t, switchesBefore+2, switches, "the failback counts as a switch too")
}

// TestMetricsKeepEndpointsOnTheSameHostApart: two endpoints that differ only by
// path or key redact to the same string. Labeled by that string alone they would
// share one series, and a working endpoint would hide a failing one. The index
// label is what tells them apart.
func TestMetricsKeepEndpointsOnTheSameHostApart(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		_, _ = io.Copy(io.Discard, req.Body)
		if strings.HasSuffix(req.URL.Path, "key-b") {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"jsonrpc":"2.0","id":1,"result":"0x10"}`))
	}))
	t.Cleanup(server.Close)
	tr := newTestTransport(t, server.URL+"/v3/key-a", server.URL+"/v3/key-b")
	tr.name = t.Name()
	require.Equal(t, tr.redacted[0], tr.redacted[1], "the premise: both redact to the same string")

	tr.checkEndpoints(context.Background())

	up := func(index string) float64 {
		v, ok := metricValue(t, "endpoint_up", map[string]string{"target": t.Name(), "index": index, "endpoint": server.URL})
		require.True(t, ok, "no endpoint_up sample for index %s", index)
		return v
	}
	assert.Equal(t, 1.0, up("0"))
	assert.Equal(t, 0.0, up("1"), "the failing endpoint must not be hidden by the working one")
}

// TestConcurrentSwitchIsCountedOnce: two calls that both started on the primary
// and both end on the fallback are one switch, not two.
func TestConcurrentSwitchIsCountedOnce(t *testing.T) {
	arrived := make(chan struct{}, 8)
	release := make(chan struct{})
	primary := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		_, _ = io.Copy(io.Discard, req.Body)
		arrived <- struct{}{}
		<-release // hold both requests until both are in flight
		w.WriteHeader(http.StatusServiceUnavailable)
	}))
	t.Cleanup(primary.Close)
	secondary := newChainEndpoint(t, "0x1")
	tr := newTestTransport(t, primary.URL, secondary.URL)
	tr.name = t.Name()
	target := map[string]string{"target": t.Name()}
	before, _ := metricValue(t, "endpoint_switches_total", target)

	// The requests are built here: a helper that fails the test must not be called
	// from another goroutine.
	errs := make(chan error, 2)
	for i := 0; i < 2; i++ {
		req, err := http.NewRequest(http.MethodPost, "http://placeholder.invalid", strings.NewReader(probeBody))
		require.NoError(t, err)
		go func() {
			resp, err := tr.RoundTrip(req)
			if err == nil {
				_ = resp.Body.Close()
			}
			errs <- err
		}()
	}
	for i := 0; i < 2; i++ {
		select {
		case <-arrived:
		case <-time.After(5 * time.Second):
			t.Fatal("the two requests did not both reach the primary")
		}
	}
	close(release)
	for i := 0; i < 2; i++ {
		require.NoError(t, <-errs)
	}

	after, _ := metricValue(t, "endpoint_switches_total", target)
	assert.Equal(t, before+1, after)
	assert.Equal(t, int32(1), tr.cur.Load())
}

// TestActiveEndpointGaugeMatchesCurUnderConcurrentSwitches: however switches in
// opposite directions interleave, the gauge must end up naming the endpoint that
// is actually in use.
func TestActiveEndpointGaugeMatchesCurUnderConcurrentSwitches(t *testing.T) {
	tr := newTestTransport(t, "http://a.invalid", "http://b.invalid")
	tr.name = t.Name()

	for round := 0; round < 500; round++ {
		var wg sync.WaitGroup
		for _, idx := range []int{1, 0, 1, 0} {
			wg.Add(1)
			go func(idx int) {
				defer wg.Done()
				tr.setCurrent(idx)
			}(idx)
		}
		wg.Wait()
		gauge, ok := metricValue(t, "active_endpoint", map[string]string{"target": t.Name()})
		require.True(t, ok)
		require.Equal(t, float64(tr.cur.Load()), gauge, "round %d", round)
	}
}

// TestCallerDeadlineIsNotCountedAgainstTheEndpoint: a request that ends because
// its caller ran out of time says nothing about the endpoint, which was simply
// slower than the caller was willing to wait.
func TestCallerDeadlineIsNotCountedAgainstTheEndpoint(t *testing.T) {
	release := make(chan struct{})
	slow := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		_, _ = io.Copy(io.Discard, req.Body)
		<-release
	}))
	t.Cleanup(slow.Close)
	t.Cleanup(func() { close(release) })
	other := newEndpoint(t, http.StatusOK)
	tr := newTestTransport(t, slow.URL, other.url(""))
	tr.name = t.Name()
	onSlow := map[string]string{"target": t.Name(), "index": "0", "endpoint": slow.URL}

	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, "http://placeholder.invalid", strings.NewReader(probeBody))
	require.NoError(t, err)
	resp, err := tr.RoundTrip(req)
	if resp != nil {
		_ = resp.Body.Close()
	}
	require.ErrorIs(t, err, context.DeadlineExceeded)

	_, recorded := metricValue(t, "endpoint_up", onSlow)
	assert.False(t, recorded, "the caller's deadline must not mark the endpoint down")
	_, recorded = metricValue(t, "endpoint_failures_total", onSlow)
	assert.False(t, recorded)
	assert.Equal(t, int32(0), other.hits.Load(), "and with no time left the next endpoint is not tried")
}

// TestCheckLoopSeesAnIdleEndpointGoDown is why the health check exists. While the
// primary is healthy the fallback gets no requests, so nothing a request does can
// show that the fallback has become unreachable; only the periodic check can.
// Here no request is sent at all.
func TestCheckLoopSeesAnIdleEndpointGoDown(t *testing.T) {
	primary := newChainEndpoint(t, "0x88bb0")
	fallback := newRecoverableEndpoint(t)
	tr := newTestTransport(t, primary.URL, fallback.url(""))
	tr.name = t.Name() // metrics are keyed by target; keep this test's apart
	fallbackUp := func() (float64, bool) {
		return metricValue(t, "endpoint_up", map[string]string{"target": t.Name(), "endpoint": fallback.url("")})
	}

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { tr.checkLoop(ctx, time.Millisecond); close(done) }()
	t.Cleanup(cancel)

	require.Eventually(t, func() bool { v, ok := fallbackUp(); return ok && v == 1 },
		2*time.Second, 5*time.Millisecond, "a healthy idle fallback must be reported up")

	fallback.healthy.Store(false)
	require.Eventually(t, func() bool { v, ok := fallbackUp(); return ok && v == 0 },
		2*time.Second, 5*time.Millisecond, "the idle fallback must be reported down")
	assert.Equal(t, int32(0), tr.cur.Load(), "a health check never changes the endpoint in use")
	assert.Equal(t, 1.0, endpointUpValue(t, t.Name(), primary.URL))

	// The loop ends with its context.
	cancel()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("checkLoop did not stop when its context was canceled")
	}
}

// TestDialSingleEndpoint pins the compatibility promise: one endpoint behaves
// exactly like the previous ethclient.Dial call.
func TestDialSingleEndpoint(t *testing.T) {
	only := newEndpoint(t, http.StatusOK)

	client, err := Dial(context.Background(), "L1", only.url(""), tmlog.NewNopLogger())
	require.NoError(t, err)
	defer client.Close()

	height, err := client.BlockNumber(context.Background())
	require.NoError(t, err)
	assert.Equal(t, uint64(0x10), height)
}

func TestDialRejectsNonHTTPWithMultipleEndpoints(t *testing.T) {
	_, err := Dial(context.Background(), "L1", "http://a.invalid,ws://b.invalid", tmlog.NewNopLogger())
	require.Error(t, err)
	assert.Contains(t, err.Error(), "requires http(s)")
	// The rejected endpoint must not be echoed with its credentials.
	assert.Contains(t, err.Error(), "ws://b.invalid")
}

func TestDialAllowsNonHTTPSingleEndpoint(t *testing.T) {
	// ws:// with a single endpoint keeps the old code path. The dial fails because
	// nothing is listening, not because the scheme was rejected.
	_, err := Dial(context.Background(), "L1", "ws://127.0.0.1:1/", tmlog.NewNopLogger())
	require.Error(t, err)
	assert.NotContains(t, err.Error(), "requires http(s)")
}

func TestDialNoEndpoint(t *testing.T) {
	_, err := Dial(context.Background(), "L1", "  ,  ", tmlog.NewNopLogger())
	require.Error(t, err)
	assert.Contains(t, err.Error(), "no rpc endpoint configured")
}

func TestSplitEndpoints(t *testing.T) {
	assert.Equal(t, []string{"http://a"}, splitEndpoints("http://a"))
	assert.Equal(t, []string{"http://a", "http://b"}, splitEndpoints(" http://a , http://b "))
	assert.Equal(t, []string{"http://a", "http://b"}, splitEndpoints("http://a,,http://b"))
	assert.Equal(t, []string{"http://a"}, splitEndpoints("http://a,"))
	assert.Nil(t, splitEndpoints(""))

	// A comma separates only when a scheme follows it: a URL may contain commas.
	assert.Equal(t, []string{"https://a/rpc?token=p1,p2"}, splitEndpoints("https://a/rpc?token=p1,p2"))
	assert.Equal(t, []string{"https://u:p1,p2@a/rpc"}, splitEndpoints("https://u:p1,p2@a/rpc"))
	assert.Equal(t, []string{"https://a/rpc?token=p1,p2", "http://b/x,y"},
		splitEndpoints("https://a/rpc?token=p1,p2, http://b/x,y"))
	// Any scheme separates, so a non-HTTP entry in a list is still seen as its own
	// endpoint and rejected by Dial with a clear message.
	assert.Equal(t, []string{"http://a", "ws://b"}, splitEndpoints("http://a,ws://b"))
}

// TestDialSingleEndpointWithLiteralComma: before --l1.rpc took a list its whole
// value was one endpoint. A URL containing a comma must keep reaching
// ethclient.Dial unchanged instead of being cut in two and refused.
func TestDialSingleEndpointWithLiteralComma(t *testing.T) {
	var gotQuery atomic.Value
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		gotQuery.Store(req.URL.RawQuery)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"jsonrpc":"2.0","id":1,"result":"0x10"}`))
	}))
	t.Cleanup(server.Close)

	client, err := Dial(context.Background(), "L1", server.URL+"/rpc?token=part1,part2", tmlog.NewNopLogger())
	require.NoError(t, err)
	t.Cleanup(client.Close)

	number, err := client.BlockNumber(context.Background())
	require.NoError(t, err)
	assert.Equal(t, uint64(16), number)
	assert.Equal(t, "token=part1,part2", gotQuery.Load(), "the endpoint must be dialed with its comma intact")
}

func TestRedactEndpoint(t *testing.T) {
	// Credentials hide in userinfo, path and query; all three must be dropped.
	assert.Equal(t, "https://rpc.example.com",
		redactEndpoint("https://alice:secret@rpc.example.com/v3/abcdef?apikey=xyz"))
	assert.Equal(t, "<invalid-endpoint>", redactEndpoint("not a url"))

	// The port must survive, otherwise two endpoints on one host — the devnet and
	// local-node shape — become indistinguishable in the failover log line.
	assert.Equal(t, "http://127.0.0.1:8545", redactEndpoint("http://127.0.0.1:8545"))
	assert.NotEqual(t,
		redactEndpoint("http://127.0.0.1:8545"),
		redactEndpoint("http://127.0.0.1:8546"))
}

// TestRedactedEndpointsAreDistinct guards the log line itself: two test servers
// differ only by port, so a redaction that dropped it would make every switch
// message read "from=http://127.0.0.1 to=http://127.0.0.1".
func TestRedactedEndpointsAreDistinct(t *testing.T) {
	primary := newEndpoint(t, http.StatusServiceUnavailable)
	secondary := newEndpoint(t, http.StatusOK)
	tr := newTestTransport(t, primary.url(""), secondary.url(""))

	require.Len(t, tr.redacted, 2)
	assert.NotEqual(t, tr.redacted[0], tr.redacted[1])
}

func TestShouldFailover(t *testing.T) {
	// Only 200 is an answer. Everything else — other 2xx, 3xx, every 4xx
	// including 400 and 404, 5xx — is the endpoint failing to give one.
	for _, status := range []int{
		201, 202, 204, 206,
		301, 302, 307, 308,
		400, 401, 402, 403, 404, 405, 408, 410, 413, 415, 429,
		500, 502, 503, 504,
	} {
		assert.True(t, shouldFailover(status), "status %d should trigger failover", status)
	}
	assert.False(t, shouldFailover(200), "200 must not trigger failover")
}
