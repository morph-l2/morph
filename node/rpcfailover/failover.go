// Package rpcfailover dials an Ethereum JSON-RPC endpoint with transparent
// failover across several endpoints.
//
// Nothing here is specific to L1, or to any particular consumer: the transport
// swaps a target URL and judges a response, and the caller supplies a name used
// only to label logs and errors. To get failover for a different set of
// endpoints, pass a different name — do not reimplement this.
//
// # Constraints
//
// These are real limits of the approach, not accidents of the current caller:
//
//   - HTTP(S) only. Over ws:// or IPC the rpc.Client holds a live connection and
//     reconnects through its own reconnectFunc, so moving to another endpoint is
//     not a matter of rewriting a URL. Dial therefore only engages failover when
//     more than one endpoint is configured, and requires http(s) in that case.
//   - JSON-RPC only. Health is partly judged by the body starting like a JSON
//     document. A REST API — the beacon node, say — needs its own scheme; see
//     derivation.FallbackBeaconClient.
//   - Read-only, or writes that are idempotent. A failed attempt is re-sent to
//     the next endpoint, and "no usable response" does not prove "not executed":
//     a proxy can return 502 after the request was processed. Re-sending a
//     pre-signed raw transaction is harmless (same hash), but anything order- or
//     nonce-dependent needs thought before being wired to this. Note that
//     tx-submitter's L2Clients deliberately routes writes to one endpoint only.
//
// # Why the transport layer
//
// Failover lives in an http.RoundTripper rather than in a wrapper around
// ethclient, and that placement is the whole point. rpc/http.go builds a fresh
// http.Request per call, so swapping the target URL underneath the rpc layer is
// invisible to everything above it. Consumers keep taking *ethclient.Client, and
// a contract binding keeps receiving a full bind.ContractBackend — including the
// SubscribeFilterLogs method that no HTTP-only client could honestly implement.
//
// # What counts as a failed endpoint
//
// A transport failure (connection refused, TLS and DNS errors, per-attempt
// timeout), any status other than 200, or a 200 whose body is not JSON at all.
// See shouldFailover for why the status rule is that blunt.
//
// The body rule is not theoretical. On a network whose resolver answers for
// names that do not exist, a vanished endpoint does not produce "connection
// refused": the name resolves to a captive-portal address that serves HTTP 200
// and an HTML block page. Judged on status alone that reads as success, so the
// caller keeps using a dead endpoint and every read fails one layer up with
// "invalid character '<' looking for beginning of value" — no failover, and no
// error the caller can act on. The same shape occurs behind load-balancer error
// pages and misrouted DNS.
//
// The check is the first non-whitespace byte of the body, not the Content-Type
// header: a JSON-RPC reply always starts with '{' or '[', whereas the header is
// sometimes mislabelled (Go's own content sniffer reports text/plain for a JSON
// body), and rejecting a working endpoint is worse than missing a broken one.
//
// Three cases are deliberately out of scope:
//
//   - A well-formed JSON-RPC error inside an HTTP 200. That is the endpoint
//     doing its job; the error belongs to the caller. Treating it as a failure
//     would multiply load across every endpoint and return the same error.
//   - An endpoint that answers promptly with a stale view of the chain. Nothing
//     at the HTTP layer can see that.
//   - A 200 whose body starts like JSON but is not a valid document, such as a
//     truncated reply or a gateway error like `{upstream unavailable`. The body
//     check only looks at the first non-whitespace byte; telling a complete
//     document from a broken one means reading all of it, and bodies are
//     deliberately not buffered. The response is handed to the caller, whose
//     decode fails, and the endpoint is not left.
//
// For the L1 caller all three are backstopped by the L1Tracker halt state
// machine, which stops block production once the node's L1 view has been blind
// for too long. A new caller needs its own answer for them.
package rpcfailover

import (
	"bytes"
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/morph-l2/go-ethereum/ethclient"
	"github.com/morph-l2/go-ethereum/rpc"
	tmlog "github.com/tendermint/tendermint/libs/log"
)

// defaultFailbackAfter is how long to keep using a fallback endpoint before
// spending one call to see whether the primary is back. "Primary first" is a
// priority, so a recovered primary should be re-adopted rather than waiting for
// the fallback to fail in turn.
//
// Deliberately not a background health check: no goroutine to manage, no probe
// traffic, and the cost of a still-dead primary is one failed attempt per window
// rather than per call.
//
// Separate from attemptTimeouts because it is failover policy, not a bound on a
// single attempt.
const defaultFailbackAfter = 5 * time.Minute

// attemptTimeouts bounds one attempt against one endpoint, phase by phase. They
// travel together because they are only meaningful as a set — what is not
// covered by one has to be covered by the next — and because a test that needs
// to shrink one should not have to restate the others.
type attemptTimeouts struct {
	// dial bounds DNS resolution and TCP setup, so an endpoint whose host is
	// blackholed cannot consume the caller's entire deadline. TLS setup is bounded
	// separately by the inherited TLSHandshakeTimeout of 10s.
	dial time.Duration

	// responseHeader bounds the wait for response headers. This is what makes
	// failover work against an endpoint that accepts the connection and then never
	// answers — the common shape of a hung RPC provider. The base transport
	// enforces it per RoundTrip, so each attempt gets its own budget without
	// wrapping the caller's context.
	//
	// It does not cover a server that sends headers and then stalls the body —
	// net/http documents that it "does not include the time to read the response
	// body". idleRead is what bounds that.
	responseHeader time.Duration

	// idleRead bounds how long a read may make no progress at all, and is the only
	// bound on the response body: responseHeader stops at the headers, the rpc
	// layer sets no deadline, and the node's callers pass contexts derived from
	// context.Background(). Without it a server that sends headers and then goes
	// quiet blocks its caller forever, which matters more than it looks: L1Tracker
	// calls the RPC inline from its tick loop and evaluates the halt gate inside
	// that same loop, so a call that never returns leaves the gate stuck open —
	// the node keeps producing against an arbitrarily stale L1 view with nothing
	// to report it.
	//
	// An inactivity bound, not a total one: a legitimately large reply (a wide
	// eth_getLogs can be megabytes) is never cut off while bytes keep arriving.
	//
	// It also applies to a pooled connection waiting for its next response, so it
	// doubles as the idle-connection lifetime. Kept below the inherited
	// IdleConnTimeout of 90s so that relationship stays one-way. Reusing such a
	// connection restarts the window: see idleReadConn.Write.
	//
	// The bound is per connection, so it only holds while one request occupies a
	// connection at a time. That is why newBaseTransport disables HTTP/2.
	idleRead time.Duration
}

func defaultAttemptTimeouts() attemptTimeouts {
	return attemptTimeouts{
		dial:           5 * time.Second,
		responseHeader: 10 * time.Second,
		idleRead:       60 * time.Second,
	}
}

// Dial builds a client from a comma-separated list of endpoints, in priority
// order with the primary first. A comma separates two endpoints only when a URL
// scheme follows it (see splitEndpoints), so a single URL that contains commas
// is still one endpoint.
//
// name identifies which set of endpoints these are ("L1", say). It appears in
// log fields and error messages so that a process dialing more than one set can
// be read, and has no effect on behavior.
//
// A single endpoint is dialed exactly as a plain ethclient.DialContext would,
// including non-HTTP schemes such as ws:// and IPC paths — failover is opt-in by
// configuring more than one endpoint. Two or more must all be http(s), since the
// failover transport is HTTP-only.
//
// With two or more, every endpoint is health-checked before Dial returns and
// periodically afterwards (see checkEndpoints). One that does not answer is
// reported, but does not stop the node from starting.
func Dial(ctx context.Context, name, raw string, log tmlog.Logger) (*ethclient.Client, error) {
	parts := splitEndpoints(raw)
	switch len(parts) {
	case 0:
		return nil, fmt.Errorf("%s: no rpc endpoint configured", name)
	case 1:
		return ethclient.DialContext(ctx, parts[0])
	}

	endpoints := make([]*url.URL, 0, len(parts))
	redacted := make([]string, 0, len(parts))
	manageAuth := false
	for _, part := range parts {
		u, err := url.Parse(part)
		if err != nil {
			// url.Error.Error() formats as `parse "<raw url>": ...`, so wrapping it
			// would put the very credentials redactEndpoint exists to hide into the
			// log. Report that parsing failed and nothing more.
			return nil, fmt.Errorf("%s: rpc endpoint %s is not a valid URL", name, redactEndpoint(part))
		}
		if u.Scheme != "http" && u.Scheme != "https" {
			return nil, fmt.Errorf("%s: rpc endpoint %s: failover across multiple endpoints requires http(s), got scheme %q",
				name, redactEndpoint(part), u.Scheme)
		}
		// Hostname(), not Host: "http://:8545" parses with a non-empty Host of
		// ":8545" and no host at all.
		if u.Hostname() == "" {
			return nil, fmt.Errorf("%s: rpc endpoint %s has no host", name, redactEndpoint(part))
		}
		if u.User != nil {
			manageAuth = true
		}
		endpoints = append(endpoints, u)
		redacted = append(redacted, redactEndpoint(part))
	}

	transport := &failoverTransport{
		name:          name,
		base:          newBaseTransport(defaultAttemptTimeouts()),
		endpoints:     endpoints,
		redacted:      redacted,
		manageAuth:    manageAuth,
		failbackAfter: defaultFailbackAfter,
		log:           log,
	}
	transport.lastProbe.Store(time.Now().UnixNano())
	activeEndpoint.With("target", name).Set(0)
	transport.checkEndpoints(ctx)
	// The loop is given its own context on purpose: ctx bounds this call, while the
	// client is built once and lives as long as the process does.
	go transport.checkLoop(context.Background(), defaultCheckEvery)
	// The URL handed to DialOptions is only a bootstrap: it selects the transport
	// by scheme and becomes the default target, which attempt() always replaces.
	// Give it a redacted one, because it is also the URL http.Client reports when
	// wrapping a transport error — and stripPassword only masks userinfo, leaving
	// an API key in the path or query (Infura /v3/, Alchemy /v2/) to travel into
	// every "failed to get L1 header" log line.
	//
	// This also means http.Client.send no longer stamps basic auth from the
	// bootstrap userinfo, which is fine: applyBasicAuth derives it per endpoint.
	rpcClient, err := rpc.DialOptions(ctx, redacted[0], rpc.WithHTTPClient(&http.Client{Transport: transport}))
	if err != nil {
		return nil, err
	}
	log.Info("dialed rpc endpoints with failover", "target", name, "endpoints", strings.Join(redacted, ","))
	return ethclient.NewClient(rpcClient), nil
}

// defaultCheckEvery is how often every endpoint is health-checked. The same
// length as the failback window, for the same reason: often enough to matter,
// rare enough to cost nothing.
const defaultCheckEvery = defaultFailbackAfter

// checkTimeout bounds one health check of one endpoint.
const checkTimeout = 5 * time.Second

// checkEndpoints sends one request to every endpoint and records which of them
// answer, in the endpoint_up metric and, for the ones that do not, in the log.
//
// Requests alone cannot show this. While the primary is healthy a fallback
// receives no traffic, so one that cannot be reached — typically because a
// firewall or egress policy lets the node through to one provider and not the
// other — would stay unnoticed until the primary fails and it is needed.
//
// Dial runs it once, so the metric is set from the start, and checkLoop runs it
// again every defaultCheckEvery. It only reports: an endpoint that is down never stops
// the node from starting, since that would defeat the purpose of configuring more
// than one, and it never changes which endpoint is in use.
//
// The request goes through attempt, so "answers" means what it means for any
// other request: a 200 with a JSON body. eth_chainId is the cheapest call there
// is; its result is not looked at. The requests go out in parallel.
func (t *failoverTransport) checkEndpoints(parent context.Context) {
	ctx, cancel := context.WithTimeout(parent, checkTimeout)
	defer cancel()

	var wg sync.WaitGroup
	for i := range t.endpoints {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			// The URL is a placeholder that attempt replaces with endpoints[i].
			req, err := http.NewRequestWithContext(ctx, http.MethodPost, t.redacted[i], nil)
			if err == nil {
				req.Header.Set("Content-Type", "application/json")
				var resp *http.Response
				if resp, err = t.attempt(req, []byte(`{"jsonrpc":"2.0","id":1,"method":"eth_chainId","params":[]}`), i); err == nil {
					_ = resp.Body.Close()
				}
			}
			// Running out of checkTimeout is the endpoint not answering. The parent
			// context ending is not: the check itself was called off.
			if parent.Err() != nil {
				return
			}
			t.observe(i, err)
			if err != nil {
				t.log.Error("rpc endpoint did not answer the health check; failover to it will not work until it does",
					"target", t.name, "index", i, "endpoint", t.redacted[i], "err", err)
			}
		}(i)
	}
	wg.Wait()
}

// observe records the outcome of one request to endpoints[idx].
func (t *failoverTransport) observe(idx int, err error) {
	labels := []string{"target", t.name, "index", strconv.Itoa(idx), "endpoint", t.redacted[idx]}
	up := 1.0
	if err != nil {
		up = 0
		endpointFailures.With(labels...).Add(1)
	}
	endpointUp.With(labels...).Set(up)
}

// setCurrent makes idx the endpoint in use and reports whether that changed
// anything. The index, the active_endpoint gauge and the switch counter move
// together under one lock, and only when the index really changes.
//
// Without that, two calls that both started on the primary and both ended on the
// fallback would count one switch twice, and two calls switching in opposite
// directions could store the index in one order and publish the gauge in the
// other — leaving a gauge that says "fallback" for a node back on its primary,
// with nothing to correct it, since a call served by the endpoint already in use
// does not come through here. Switches are rare, so the lock costs nothing; cur
// stays atomic so that reading it never waits.
func (t *failoverTransport) setCurrent(idx int) bool {
	t.switchMu.Lock()
	defer t.switchMu.Unlock()
	if int(t.cur.Load()) == idx {
		return false
	}
	t.cur.Store(int32(idx))
	activeEndpoint.With("target", t.name).Set(float64(idx))
	endpointSwitches.With("target", t.name).Add(1)
	return true
}

// checkLoop runs checkEndpoints once per interval until ctx is done. It is the
// only goroutine this package starts, and it is independent of requests: an
// endpoint going down is noticed even while nothing is being sent to it.
func (t *failoverTransport) checkLoop(ctx context.Context, every time.Duration) {
	ticker := time.NewTicker(every)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			t.checkEndpoints(ctx)
		}
	}
}

// endpointSeparator matches a comma that starts a new endpoint: one followed,
// after optional whitespace, by a URL scheme.
var endpointSeparator = regexp.MustCompile(`,\s*[a-zA-Z][a-zA-Z0-9+.-]*://`)

// splitEndpoints splits a comma-separated endpoint list, preserving order. The
// separator is the same as derivation.Config.BeaconRpcList uses.
//
// A comma only separates when a scheme follows it. A comma is a legal character
// inside a URL, and before this flag took a list the whole value was one
// endpoint, so splitting on every comma would break a config such as
// https://host/rpc?token=a,b that used to work: the tail would become a second
// "endpoint" with no scheme and the node would refuse to start. Each entry is
// trimmed of surrounding whitespace and stray commas, so "a, b" and "a,,b" keep
// working.
func splitEndpoints(raw string) []string {
	var parts []string
	add := func(part string) {
		if part = strings.Trim(part, ", \t\r\n"); part != "" {
			parts = append(parts, part)
		}
	}
	start := 0
	for _, loc := range endpointSeparator.FindAllStringIndex(raw, -1) {
		add(raw[start:loc[0]])
		start = loc[0] + 1 // skip the comma, keep the scheme
	}
	add(raw[start:])
	return parts
}

// redactEndpoint reduces an endpoint to scheme://host for logs and for the
// errors returned to callers. Hosted providers embed credentials everywhere
// except the host — basic-auth userinfo (https://user:pass@host), an API key in
// the path (Infura /v3/ID, Alchemy /v2/KEY), or one in the query (?apikey=) —
// so echoing the raw string would ship those secrets to whatever aggregates the
// node's logs. Host and port are kept: they are not secret, and dropping the
// port would render two endpoints on the same host indistinguishable, which is
// exactly the devnet and local-node case. Mirrors
// derivation.redactBeaconEndpoint.
func redactEndpoint(raw string) string {
	parsed, err := url.Parse(raw)
	if err != nil || parsed.Scheme == "" || parsed.Host == "" {
		return "<invalid-endpoint>"
	}
	return parsed.Scheme + "://" + parsed.Host
}

// newBaseTransport builds the transport each attempt runs on.
//
// HTTP/2 is switched off deliberately, and idleRead depends on it. The idle bound
// lives on the TCP connection, and under HTTP/2 one connection carries many
// concurrent streams: traffic on any of them would push the deadline forward, so
// a single stalled response stream would go unbounded again. The node polls L1
// from several goroutines at once, so that is not hypothetical. Multiplexing buys
// nothing here — these are small, infrequent requests — whereas HTTP/1.1 runs one
// request per connection at a time, which is what makes a per-connection deadline
// mean what it says. A non-nil TLSNextProto is the documented way to disable it.
func newBaseTransport(to attemptTimeouts) *http.Transport {
	tr := http.DefaultTransport.(*http.Transport).Clone()
	tr.ForceAttemptHTTP2 = false
	tr.TLSNextProto = map[string]func(string, *tls.Conn) http.RoundTripper{}
	// TLSNextProto only stops net/http from handing the connection to its HTTP/2
	// implementation; it does not stop ALPN from negotiating h2 in the first place.
	// If the TLS config still advertises h2 the server may select it, and then the
	// HTTP/1.x code reads frames as a response and reports the connection broken.
	// Pinning NextProtos means h2 can never be selected, whatever else is set here.
	tr.TLSClientConfig = &tls.Config{NextProtos: []string{"http/1.1"}, MinVersion: tls.VersionTLS12}
	dialer := &net.Dialer{Timeout: to.dial, KeepAlive: 30 * time.Second}
	tr.DialContext = func(ctx context.Context, network, addr string) (net.Conn, error) {
		conn, err := dialer.DialContext(ctx, network, addr)
		if err != nil {
			return nil, err
		}
		return &idleReadConn{Conn: conn, idle: to.idleRead}, nil
	}
	tr.ResponseHeaderTimeout = to.responseHeader
	return tr
}

// idleReadConn fails a read that makes no progress for idle. The deadline is
// pushed forward before every read, so it measures inactivity rather than total
// time, and again whenever a request is written (see Write).
type idleReadConn struct {
	net.Conn
	idle time.Duration
}

func (c *idleReadConn) Read(b []byte) (int, error) {
	if err := c.Conn.SetReadDeadline(time.Now().Add(c.idle)); err != nil {
		return 0, err
	}
	return c.Conn.Read(b)
}

// Write pushes the read deadline forward as a request goes out, so the response
// gets a full idle window.
//
// Read alone is not enough for a pooled connection. While a connection sits idle
// net/http's read loop is already blocked in a Read waiting for the next
// response, and that Read set its deadline when the connection went idle. A
// request written 55s later would leave its response only the remaining 5s: a
// healthy endpoint that takes longer than that to answer fails with an i/o
// timeout, and since the request was fully written net/http does not retry it —
// the transport would count it against the endpoint and move off a working
// primary. Setting the deadline here applies to that pending Read as well.
func (c *idleReadConn) Write(b []byte) (int, error) {
	if err := c.Conn.SetReadDeadline(time.Now().Add(c.idle)); err != nil {
		return 0, err
	}
	return c.Conn.Write(b)
}

// failoverTransport sends each JSON-RPC request to the endpoint currently in
// use, walks the remaining endpoints in ring order when that one fails, and
// every failbackAfter lets one call re-try the primary so that a recovered
// primary is re-adopted rather than waiting for the fallback to fail too.
type failoverTransport struct {
	// name labels logs and errors with which set of endpoints these are.
	name string

	base      http.RoundTripper
	endpoints []*url.URL
	redacted  []string // endpoints[i] reduced to scheme://host, for logs

	// manageAuth is true when at least one endpoint carries userinfo, which is
	// the only case where this transport takes ownership of the Authorization
	// header. When no endpoint does, a header supplied via rpc.WithHeader is
	// left untouched.
	manageAuth bool

	// cur is the index of the endpoint that last answered. Sticking to it
	// matters: without it every call would pay the dead primary's timeout again.
	cur atomic.Int32

	// switchMu serializes changes of cur with the metrics that mirror it; see
	// setCurrent. Reads of cur do not take it.
	switchMu sync.Mutex

	// failbackAfter is how long to stay on a fallback before letting one call try
	// the primary again. A field rather than a constant so tests can shrink it.
	failbackAfter time.Duration

	// lastProbe is the unix-nano time the primary was last tried, seeded at
	// construction because the process starts out using it. Compared against
	// failbackAfter to decide when one more probe is due, and advanced only by
	// dueForPrimaryProbe, with CompareAndSwap so exactly one concurrent call pays
	// for it.
	//
	// Switching endpoints deliberately does not touch it. Stamping it on a switch
	// would mean fallbacks flapping faster than failbackAfter keep pushing the
	// next probe out and the primary is never retried; the cost of not stamping is
	// that a switch occurring after the window has already elapsed is followed by
	// one immediate re-probe, which also means a primary that only blipped is
	// picked back up at once instead of after a full window.
	lastProbe atomic.Int64

	log tmlog.Logger
}

// dueForPrimaryProbe reports whether enough time has passed to spend one call
// re-trying the primary. Only the caller that wins the CompareAndSwap probes, so
// a fleet of concurrent requests still costs a single extra attempt per window.
func (t *failoverTransport) dueForPrimaryProbe(now int64) bool {
	last := t.lastProbe.Load()
	if now-last < int64(t.failbackAfter) {
		return false
	}
	return t.lastProbe.CompareAndSwap(last, now)
}

func (t *failoverTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	// rpc/http.go sets req.Body but leaves req.GetBody nil, so the body must be
	// buffered here to be replayable against the next endpoint. Request bodies
	// are small (a method name and a few arguments). Response bodies, which can
	// be megabytes, are never buffered — they are handed back untouched.
	var body []byte
	if req.Body != nil {
		var err error
		body, err = io.ReadAll(req.Body)
		_ = req.Body.Close()
		if err != nil {
			return nil, fmt.Errorf("%s: read rpc request body: %w", t.name, err)
		}
	}

	// prev is the endpoint in use when this call started; start is where this call
	// begins walking the ring. They differ only when a failback probe is due, in
	// which case this one call starts from the primary instead. If the primary is
	// still down the probe costs one failed attempt and the ring carries on.
	prev := int(t.cur.Load())
	start := prev
	if prev != 0 && t.dueForPrimaryProbe(time.Now().UnixNano()) {
		start = 0
	}

	var lastErr error
	for i := range t.endpoints {
		idx := (start + i) % len(t.endpoints)

		resp, err := t.attempt(req, body, idx)
		// An attempt cut short by the caller's own context — canceled, or out of
		// time — says nothing about the endpoint, so it is not recorded.
		if err == nil || req.Context().Err() == nil {
			t.observe(idx, err)
		}
		if err == nil {
			// Compared against prev, not start, so a successful failback probe moves
			// back to the primary.
			//
			// cur is an approximation on purpose — calls do not coordinate on which
			// endpoint to use, and no scheme for agreeing on one is worth its cost
			// here, because a wrong cur only makes the next call spend one failed
			// attempt before moving on. Two consequences worth knowing rather than
			// fixing: a call that began before someone else switched can write its
			// older index over the newer one, and a call whose endpoint equals the one
			// it started from records nothing, so a working primary is not re-adopted
			// here — the failback probe is what does that.
			//
			// setCurrent does not change any of that. Its lock only keeps the metrics
			// in step with whatever cur ends up being; it does not stop a call with a
			// stale prev from moving cur.
			//
			// cause is nil when this was a failback probe, since nothing failed on the
			// way here. Recovery is therefore logged at Error with a nil cause; the
			// from/to pair is what distinguishes it from a degradation.
			if idx != prev {
				t.setCurrent(idx)
				t.log.Error("switched rpc endpoint", "target", t.name,
					"from", t.redacted[prev], "to", t.redacted[idx], "fromIndex", prev, "toIndex", idx, "cause", lastErr)
			}
			return resp, nil
		}
		lastErr = err
		t.log.Debug("rpc endpoint attempt failed", "target", t.name, "index", idx, "endpoint", t.redacted[idx], "err", err)

		// No budget left for another endpoint: the caller either canceled or ran
		// out of time. Report that rather than an "all endpoints failed" error
		// assembled from attempts that never left the process.
		if ctxErr := req.Context().Err(); ctxErr != nil {
			return nil, err
		}
	}
	return nil, fmt.Errorf("%s: all %d rpc endpoints failed, last error: %w", t.name, len(t.endpoints), lastErr)
}

// attempt issues the request against endpoints[idx]. A response that is usable
// by the rpc layer is returned as-is; anything else becomes an error so the
// caller can move on.
func (t *failoverTransport) attempt(req *http.Request, body []byte, idx int) (*http.Response, error) {
	target := *t.endpoints[idx] // copy: a RoundTripper must not mutate shared state
	attempt := req.Clone(req.Context())
	attempt.URL = &target
	attempt.Host = "" // let the Host header follow the new URL
	attempt.Body = io.NopCloser(bytes.NewReader(body))
	attempt.ContentLength = int64(len(body))
	// GetBody lets net/http re-send this request itself when the connection it
	// took from the idle pool turns out to be dead. Its shouldRetryRequest only
	// does that for a body it can rewind — the nothingWrittenError branch returns
	// `outgoingLength() == 0 || GetBody != nil`, and a POST with a body fails both
	// unless this is set. Leaving it nil surfaces a routine keep-alive race as an
	// endpoint failure, and the sticky switch then demotes a healthy primary for
	// the rest of the process's life.
	attempt.GetBody = func() (io.ReadCloser, error) {
		return io.NopCloser(bytes.NewReader(body)), nil
	}
	if t.manageAuth {
		applyBasicAuth(attempt, &target)
	}

	resp, err := t.base.RoundTrip(attempt)
	if err != nil {
		return nil, err
	}
	if shouldFailover(resp.StatusCode) {
		_ = resp.Body.Close()
		return nil, fmt.Errorf("http %s", resp.Status)
	}
	if err := requireJSONBody(resp); err != nil {
		_ = resp.Body.Close()
		return nil, err
	}
	return resp, nil
}

// peekLimit is how far requireJSONBody looks for the first non-whitespace byte.
// A JSON-RPC reply has none, so anything beyond a few bytes means the response
// is not one and the window only needs to be generous, not large.
const peekLimit = 8

// requireJSONBody reports an endpoint as failed when its body is not JSON. It
// peeks at the first few bytes and hands them back, so the rpc layer still
// decodes the whole response — full bodies are never buffered, since a single
// eth_getLogs reply can be megabytes.
//
// This is a prefix check, not validation: a body that opens with '{' or '['
// passes even if what follows is not valid JSON (see the package comment).
//
// attempt only calls this for a 200: every other status has already been turned
// into an endpoint failure by shouldFailover.
func requireJSONBody(resp *http.Response) error {
	// A compressed body cannot be inspected without decompressing it, which is
	// not worth paying for on every call. Go's transport strips Content-Encoding
	// when it decompresses itself, so this only applies when a caller set
	// Accept-Encoding explicitly via rpc.WithHeader.
	if resp.Header.Get("Content-Encoding") != "" {
		return nil
	}

	peeked := make([]byte, peekLimit)
	n, readErr := io.ReadFull(resp.Body, peeked)
	peeked = peeked[:n]
	atEOF := errors.Is(readErr, io.EOF) || errors.Is(readErr, io.ErrUnexpectedEOF)

	// Restore the body before returning, on every path: the caller closes it even
	// when we reject the response.
	resp.Body = replayBody(peeked, resp.Body)

	if readErr != nil && !atEOF {
		return fmt.Errorf("read response body: %w", readErr)
	}

	switch trimmed := bytes.TrimLeft(peeked, " \t\r\n"); {
	case len(trimmed) > 0:
		if trimmed[0] != '{' && trimmed[0] != '[' {
			return fmt.Errorf("endpoint did not return JSON (body starts with %q, content-type %q)",
				trimmed[0], resp.Header.Get("Content-Type"))
		}
	case atEOF:
		// Nothing but optional whitespace in the whole body.
		return errors.New("endpoint returned an empty body")
	default:
		// The peek window held only whitespace and there is more to come. Too
		// unusual to judge, and rejecting a working endpoint is the worse error.
	}
	return nil
}

// replayBody yields the peeked bytes followed by the rest of the original body,
// and closes the original on Close.
func replayBody(peeked []byte, rest io.ReadCloser) io.ReadCloser {
	return struct {
		io.Reader
		io.Closer
	}{io.MultiReader(bytes.NewReader(peeked), rest), rest}
}

// shouldFailover reports whether an HTTP status means the endpoint failed to
// answer the request. Only 200 counts as an answer; every other status moves on
// to the next endpoint.
//
// JSON-RPC over HTTP has exactly one success status. A request-level problem —
// unknown method, bad params, even unparseable JSON — comes back from an
// execution client as 200 with a JSON-RPC error object, which is not examined
// here and is handed to the caller. So a non-200 is, in practice, the gateway in
// front of the node talking rather than the node:
//
//   - 5xx, 429 and 408 are the endpoint's own trouble.
//   - 401, 403 and 402 are per-endpoint credentials and quota: an expired key on
//     one provider says nothing about the next.
//   - 3xx cannot be followed. attempt() rewrites every request's URL to its
//     endpoint, so the redirect target would be discarded and the same endpoint
//     asked again until http.Client gives up after ten hops.
//   - 400, 404 and 410 look like "the request is wrong", and an earlier version
//     passed 400 and 404 through on that reasoning. Measured against real
//     providers they mean something else: a plan limit that differs per provider
//     (an eth_getLogs range one accepts and another rejects with 400), plain HTTP
//     sent to a TLS port (400 from nginx), a wrong path or a revoked key (404), a
//     discontinued endpoint (410).
//   - 2xx other than 200 (202, 204, ...) carry no JSON-RPC reply.
//
// Passing a status through is not neutral, either. RoundTrip treats a nil error
// from attempt as "this endpoint answered" and adopts it, so a primary that
// answered 410 to everything would win the failback probe, displace a working
// fallback, and never be left again — it is the primary, so nothing probes away
// from it. Counting it as a failure is what keeps the fallback in use.
//
// The cost of being blunt is bounded. cur only moves when an endpoint succeeds,
// so a request every endpoint rejects ends in one "all endpoints failed" error
// after one attempt each, with no flapping.
func shouldFailover(status int) bool {
	return status != http.StatusOK
}

// applyBasicAuth re-derives the Authorization header for the endpoint actually
// being dialed. http.Client.send fills it in from the *original* URL's userinfo
// before RoundTrip runs, so after swapping the URL the header would otherwise
// carry the primary endpoint's credentials to a different provider.
func applyBasicAuth(req *http.Request, target *url.URL) {
	if target.User == nil {
		req.Header.Del("Authorization")
		return
	}
	password, _ := target.User.Password()
	req.SetBasicAuth(target.User.Username(), password)
}
