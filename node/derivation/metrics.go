package derivation

import (
	"github.com/go-kit/kit/metrics"
	"github.com/go-kit/kit/metrics/prometheus"
	stdprometheus "github.com/prometheus/client_golang/prometheus"
)

const (
	metricsSubsystem = "derivation"
	stateNormal      = 0
	stateException   = 1
)

type Metrics struct {
	L1SyncHeight     metrics.Gauge
	RollupL2Height   metrics.Gauge
	DeriveL2Height   metrics.Gauge
	BatchStatus      metrics.Gauge
	LatestBatchIndex metrics.Gauge
	SyncedBatchIndex metrics.Gauge

	// LocalVerifyTriggered increments once per batch processed under
	// VerifyModeLocal -- presence/absence on dashboards confirms the local
	// verifier is running. Failure tracking is intentionally not split into
	// separate counters; failures surface as Error logs only --
	// BatchStatus=stateException is set from verifyBatchRoots, not from
	// this path.
	LocalVerifyTriggered metrics.Counter

	// Tag management metrics. SafeL2BlockNumber / FinalizedL2BlockNumber are
	// the canonical "where is the chain now" gauges; the counters track
	// transitions for rate-based alerts.
	SafeAdvanceTotal           metrics.Counter
	FinalizedAdvanceTotal      metrics.Counter
	SafeL2BlockNumber          metrics.Gauge
	FinalizedL2BlockNumber     metrics.Gauge
	L1ReorgResetTotal          metrics.Counter
	TagInvariantViolationTotal metrics.Counter

	// FirstDivergentBatchIndex is the first batch whose commit on L1 has
	// roots that differ from the local chain, is still the committed batch
	// and is not finalized -- the batch to challenge. 0 means none. Unlike
	// BatchStatus it does not clear when a later batch verifies.
	FirstDivergentBatchIndex metrics.Gauge
	// NextUnverifiedBatchIndex is where the divergent batch watch stands:
	// the next batch whose commit it has to verify. Every open commit below
	// it has roots that match the local chain. It equals
	// FirstDivergentBatchIndex while that one is set. When
	// FirstDivergentBatchIndex is 0 and this gauge stops moving while L1
	// has commits at or above it (LatestBatchIndex), the watch cannot judge
	// that commit; when L1 has none, it is waiting for the next commit.
	NextUnverifiedBatchIndex metrics.Gauge

	// BeaconRequestFailure counts beacons that failed to serve blob sidecars
	// (unreachable, non-200, or an incomplete/empty result), labeled by
	// endpoint, before the FallbackBeaconClient moved on to the next configured
	// beacon. A rising count for one endpoint pinpoints the flaky beacon node.
	BeaconRequestFailure metrics.Counter
}

func PrometheusMetrics(namespace string, labelsAndValues ...string) *Metrics {
	var labels []string
	for i := 0; i < len(labelsAndValues); i += 2 {
		labels = append(labels, labelsAndValues[i])
	}
	return &Metrics{
		L1SyncHeight: prometheus.NewGaugeFrom(stdprometheus.GaugeOpts{
			Namespace: namespace,
			Subsystem: metricsSubsystem,
			Name:      "l1_sync_height",
			Help:      "",
		}, labels).With(labelsAndValues...),
		RollupL2Height: prometheus.NewGaugeFrom(stdprometheus.GaugeOpts{
			Namespace: namespace,
			Subsystem: metricsSubsystem,
			Name:      "rollup_l2_height",
			Help:      "",
		}, labels).With(labelsAndValues...),
		DeriveL2Height: prometheus.NewGaugeFrom(stdprometheus.GaugeOpts{
			Namespace: namespace,
			Subsystem: metricsSubsystem,
			Name:      "derive_l2_height",
			Help:      "",
		}, labels).With(labelsAndValues...),
		BatchStatus: prometheus.NewGaugeFrom(stdprometheus.GaugeOpts{
			Namespace: namespace,
			Subsystem: metricsSubsystem,
			Name:      "batch_root_exception",
			Help:      "",
		}, labels).With(labelsAndValues...),
		LatestBatchIndex: prometheus.NewGaugeFrom(stdprometheus.GaugeOpts{
			Namespace: namespace,
			Subsystem: metricsSubsystem,
			Name:      "latest_batch_index",
			Help:      "",
		}, labels).With(labelsAndValues...),
		SyncedBatchIndex: prometheus.NewGaugeFrom(stdprometheus.GaugeOpts{
			Namespace: namespace,
			Subsystem: metricsSubsystem,
			Name:      "synced_batch_index",
			Help:      "",
		}, labels).With(labelsAndValues...),
		LocalVerifyTriggered: prometheus.NewCounterFrom(stdprometheus.CounterOpts{
			Namespace: namespace,
			Subsystem: metricsSubsystem,
			Name:      "local_verify_triggered_total",
			Help:      "Number of batches processed by the local-rebuild verifier.",
		}, labels).With(labelsAndValues...),
		SafeAdvanceTotal: prometheus.NewCounterFrom(stdprometheus.CounterOpts{
			Namespace: namespace,
			Subsystem: metricsSubsystem,
			Name:      "safe_advance_total",
			Help:      "Times derivation advanced the safe L2 head after a verified batch.",
		}, labels).With(labelsAndValues...),
		FinalizedAdvanceTotal: prometheus.NewCounterFrom(stdprometheus.CounterOpts{
			Namespace: namespace,
			Subsystem: metricsSubsystem,
			Name:      "finalized_advance_total",
			Help:      "Times the finalizer advanced the finalized L2 head from L1 finalized state.",
		}, labels).With(labelsAndValues...),
		SafeL2BlockNumber: prometheus.NewGaugeFrom(stdprometheus.GaugeOpts{
			Namespace: namespace,
			Subsystem: metricsSubsystem,
			Name:      "safe_l2_block_number",
			Help:      "Current in-memory safe L2 block number (mirror of derivation tag advancer).",
		}, labels).With(labelsAndValues...),
		FinalizedL2BlockNumber: prometheus.NewGaugeFrom(stdprometheus.GaugeOpts{
			Namespace: namespace,
			Subsystem: metricsSubsystem,
			Name:      "finalized_l2_block_number",
			Help:      "Current in-memory finalized L2 block number (mirror of derivation tag advancer).",
		}, labels).With(labelsAndValues...),
		L1ReorgResetTotal: prometheus.NewCounterFrom(stdprometheus.CounterOpts{
			Namespace: namespace,
			Subsystem: metricsSubsystem,
			Name:      "l1_reorg_reset_total",
			Help:      "Times an L1 reorg triggered a tag advancer reset (safe cleared, refilled by re-derivation).",
		}, labels).With(labelsAndValues...),
		TagInvariantViolationTotal: prometheus.NewCounterFrom(stdprometheus.CounterOpts{
			Namespace: namespace,
			Subsystem: metricsSubsystem,
			Name:      "tag_invariant_violation_total",
			Help:      "Times the finalized <= safe <= unsafe invariant failed; SetBlockTags is skipped on each occurrence.",
		}, labels).With(labelsAndValues...),
		FirstDivergentBatchIndex: prometheus.NewGaugeFrom(stdprometheus.GaugeOpts{
			Namespace: namespace,
			Subsystem: metricsSubsystem,
			Name:      "first_divergent_batch_index",
			Help:      "First batch whose committed roots on L1 differ from the local chain and that is still committed and not finalized (the batch to challenge); 0 when there is none.",
		}, labels).With(labelsAndValues...),
		NextUnverifiedBatchIndex: prometheus.NewGaugeFrom(stdprometheus.GaugeOpts{
			Namespace: namespace,
			Subsystem: metricsSubsystem,
			Name:      "next_unverified_batch_index",
			Help:      "Next batch whose committed roots on L1 still have to be verified against the local chain; every open commit below it matches. Equals first_divergent_batch_index while that is set.",
		}, labels).With(labelsAndValues...),
		// The endpoint label is bound per-increment in IncBeaconRequestFailure,
		// so it is declared here rather than pre-bound via With.
		BeaconRequestFailure: prometheus.NewCounterFrom(stdprometheus.CounterOpts{
			Namespace: namespace,
			Subsystem: metricsSubsystem,
			Name:      "beacon_request_failure_total",
			Help:      "Beacon requests that failed (transport error, non-200, or an empty/incomplete sidecar set) per endpoint, before falling back to the next configured beacon.",
		}, append(append([]string{}, labels...), "endpoint")),
	}
}

func (m *Metrics) SetL1SyncHeight(height uint64) {
	m.L1SyncHeight.Set(float64(height))
}

func (m *Metrics) SetL2DeriveHeight(height uint64) {
	m.DeriveL2Height.Set(float64(height))
}

func (m *Metrics) SetRollupL2Height(height uint64) {
	m.RollupL2Height.Set(float64(height))
}

func (m *Metrics) SetBatchStatus(status uint64) {
	m.BatchStatus.Set(float64(status))
}

func (m *Metrics) SetLatestBatchIndex(batchIndex uint64) {
	m.LatestBatchIndex.Set(float64(batchIndex))
}

func (m *Metrics) SetSyncedBatchIndex(batchIndex uint64) {
	m.SyncedBatchIndex.Set(float64(batchIndex))
}

func (m *Metrics) IncLocalVerifyTriggered() {
	m.LocalVerifyTriggered.Add(1)
}

func (m *Metrics) IncSafeAdvance() {
	m.SafeAdvanceTotal.Add(1)
}

func (m *Metrics) IncFinalizedAdvance() {
	m.FinalizedAdvanceTotal.Add(1)
}

func (m *Metrics) SetSafeL2BlockNumber(n uint64) {
	m.SafeL2BlockNumber.Set(float64(n))
}

func (m *Metrics) SetFinalizedL2BlockNumber(n uint64) {
	m.FinalizedL2BlockNumber.Set(float64(n))
}

func (m *Metrics) IncL1ReorgReset() {
	m.L1ReorgResetTotal.Add(1)
}

func (m *Metrics) SetNextUnverifiedBatchIndex(batchIndex uint64) {
	m.NextUnverifiedBatchIndex.Set(float64(batchIndex))
}

func (m *Metrics) SetFirstDivergentBatchIndex(batchIndex uint64) {
	m.FirstDivergentBatchIndex.Set(float64(batchIndex))
}

func (m *Metrics) IncTagInvariantViolation() {
	m.TagInvariantViolationTotal.Add(1)
}

func (m *Metrics) IncBeaconRequestFailure(endpoint string) {
	m.BeaconRequestFailure.With("endpoint", endpoint).Add(1)
}
