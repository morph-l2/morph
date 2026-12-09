package rpcfailover

import (
	"github.com/go-kit/kit/metrics/prometheus"
	stdprometheus "github.com/prometheus/client_golang/prometheus"
)

// The metrics are registered once, on the default Prometheus registry, as
// morphnode_rpc_*. The target label is the name given to Dial ("L1"), so that
// several endpoint sets in one process stay apart. An endpoint is identified by
// its index, its position in the configured list; the endpoint label is the
// redacted scheme://host, for reading, and never the configured URL. The index is
// what keeps two endpoints apart when they differ only by path or key, such as
// two keys of one provider or two routes of one proxy: redacted, they are the
// same string.
//
// What to alert on:
//   - endpoint_up == 0: an endpoint is not answering. For one that is not in use
//     this comes from the periodic health check, so an unreachable fallback is
//     seen while the primary is still fine, not when it is finally needed.
//   - active_endpoint != 0 for longer than the failback window: the node is
//     running on a fallback.
var (
	endpointUp = prometheus.NewGaugeFrom(stdprometheus.GaugeOpts{
		Namespace: "morphnode", Subsystem: "rpc", Name: "endpoint_up",
		Help: "1 if the endpoint answered its last request or health check, 0 if it did not.",
	}, []string{"target", "index", "endpoint"})

	activeEndpoint = prometheus.NewGaugeFrom(stdprometheus.GaugeOpts{
		Namespace: "morphnode", Subsystem: "rpc", Name: "active_endpoint",
		Help: "Index of the endpoint in use, in configured order: 0 is the primary.",
	}, []string{"target"})

	endpointSwitches = prometheus.NewCounterFrom(stdprometheus.CounterOpts{
		Namespace: "morphnode", Subsystem: "rpc", Name: "endpoint_switches_total",
		Help: "Times the endpoint in use changed, failovers and failbacks alike.",
	}, []string{"target"})

	endpointFailures = prometheus.NewCounterFrom(stdprometheus.CounterOpts{
		Namespace: "morphnode", Subsystem: "rpc", Name: "endpoint_failures_total",
		Help: "Requests and health checks the endpoint failed to answer.",
	}, []string{"target", "index", "endpoint"})
)
