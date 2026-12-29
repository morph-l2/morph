package derivation

import (
	"crypto/rand"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/morph-l2/go-ethereum/common"
	"github.com/morph-l2/go-ethereum/common/hexutil"
	"github.com/morph-l2/go-ethereum/log"
	"github.com/morph-l2/go-ethereum/rpc"
	"github.com/urfave/cli"

	"morph-l2/node/flags"
	"morph-l2/node/types"
)

const (
	// DefaultFetchBlockRange is the number of blocks that we collect in a
	// single eth_getLogs query. 500 (vs sync.DefaultFetchBlockRange=100)
	// trades RPC latency budget for fewer round-trips on the derivation
	// path, where each query is only a CommitBatch event filter and the
	// response stays small even at 500 blocks.
	DefaultFetchBlockRange = uint64(500)

	// DefaultPollInterval is the frequency at which we query for new L1 messages.
	DefaultPollInterval = time.Second * 15

	// DefaultLogProgressInterval is the frequency at which we log progress.
	DefaultLogProgressInterval = time.Second * 10

	VerifyModeLayer1 = "layer1"
	VerifyModeLocal  = "local"

	// DefaultVerifyMode is "local": rebuild + compare locally on the happy
	// path, no beacon blob fetch. Operators who need the legacy "always
	// pull blob" behavior can set --derivation.verify-mode=layer1.
	DefaultVerifyMode = VerifyModeLocal

	// DefaultReorgCheckDepth is the number of recent L1 blocks to check for
	// reorgs in SPEC-005 §4.7.6 detection. 64 covers the post-Merge "finality
	// distance" rule of thumb and provides safety margin if Confirmations is
	// configured below finalized.
	DefaultReorgCheckDepth = uint64(64)

	// DefaultBatchRetentionBlocks is how many of the most recently derived L2
	// blocks stay covered by retained batch records (see l2_block_loss.go).
	// It has to exceed what the execution client can lose on an unclean stop.
	// morph-reth acknowledges a block before persisting it and, with its
	// default engine settings (memory-block-buffer-target 5,
	// persistence-backpressure-threshold 16), holds at most ~21 blocks in
	// memory only; 128 leaves ample margin. Deployments that raise those reth
	// settings must raise --derivation.batch-retention-blocks with them.
	DefaultBatchRetentionBlocks = uint64(128)

	// DefaultConfirmations: rationale lives on the L1.Confirmations field
	// in DefaultConfig() — fixed-depth (latest-N) paired with the SPEC-005
	// §4.7.6 reorg detector, not a chain tag.
	DefaultConfirmations = rpc.BlockNumber(10)
)

// validateAndDefaultVerifyMode normalises an empty VerifyMode to the default
// and rejects unknown values. Extracted from SetCliContext so the validation
// can be unit-tested without building a cli.Context.
func validateAndDefaultVerifyMode(s string) (string, error) {
	switch s {
	case VerifyModeLayer1, VerifyModeLocal:
		return s, nil
	case "":
		return DefaultVerifyMode, nil
	default:
		return "", fmt.Errorf("invalid derivation.verify-mode %q (must be %q or %q)",
			s, VerifyModeLayer1, VerifyModeLocal)
	}
}

type Config struct {
	L1                    *types.L1Config `json:"l1"`
	L2                    *types.L2Config `json:"l2"`
	BeaconRpc             string          `json:"beacon_rpc"`
	RollupContractAddress common.Address  `json:"rollup_contract_address"`
	StartHeight           uint64          `json:"start_height"`
	BaseHeight            uint64          `json:"base_height"`
	PollInterval          time.Duration   `json:"poll_interval"`
	LogProgressInterval   time.Duration   `json:"log_progress_interval"`
	FetchBlockRange       uint64          `json:"fetch_block_range"`
	VerifyMode            string          `json:"verify_mode"`
	ReorgCheckDepth       uint64          `json:"reorg_check_depth"`
	BatchRetentionBlocks  uint64          `json:"batch_retention_blocks"`
	// ResetL1Height, when non-zero, overwrites the persisted derivation L1
	// cursor at startup (--derivation.reset-l1-height). Zero leaves it alone.
	ResetL1Height uint64 `json:"reset_l1_height,omitempty"`
	// FaultDetection is batch fault detection (--derivation.fault-detection),
	// on unless the flag is set to false; see fault_detection.go.
	FaultDetection bool   `json:"fault_detection"`
	MetricsPort    uint64 `json:"metrics_port"`
}

// BeaconRpcList splits the configured beacon RPC endpoint(s) on commas and
// returns them trimmed, in order (primary first). Operators can supply several
// beacon nodes via a single comma-separated --l1.beaconrpc value; derivation
// then falls back to the next endpoint when one temporarily fails to serve
// blob sidecars. A plain single URL yields a one-element slice, so existing
// configs keep working unchanged.
func (c *Config) BeaconRpcList() []string {
	var endpoints []string
	for _, endpoint := range strings.Split(c.BeaconRpc, ",") {
		if endpoint = strings.TrimSpace(endpoint); endpoint != "" {
			endpoints = append(endpoints, endpoint)
		}
	}
	return endpoints
}

// DefaultConfig returns the default derivation configuration.
func DefaultConfig() *Config {
	return &Config{
		L1: &types.L1Config{
			// Fixed-depth (latest-N) confirmations rather than the SafeBlockNumber
			// tag: 10 blocks (~2 min on mainnet) keeps lag low, and the always-on
			// L1 reorg detector (SPEC-005 §4.7.6 in reorg.go) rewinds the
			// derivation cursor on hash mismatch so a deeper reorg is recoverable.
			// Applies to every verify mode. Layer1 validators derive their whole
			// chain from L1, so a deeper default translates directly into head
			// lag and into delayed batch-divergence alerts; deployments that
			// want a consensus-backed read instead set
			// --derivation.confirmations=-4 (safe) or -3 (finalized) explicitly.
			Confirmations: DefaultConfirmations,
		},
		PollInterval:         DefaultPollInterval,
		LogProgressInterval:  DefaultLogProgressInterval,
		FetchBlockRange:      DefaultFetchBlockRange,
		VerifyMode:           DefaultVerifyMode,
		ReorgCheckDepth:      DefaultReorgCheckDepth,
		BatchRetentionBlocks: DefaultBatchRetentionBlocks,
		FaultDetection:       true,
		L2:                   new(types.L2Config),
	}
}

// SetCliContext applies command-line and environment overrides to the
// derivation configuration.
func (c *Config) SetCliContext(ctx *cli.Context) error {
	c.L1.Addr = ctx.GlobalString(flags.L1NodeAddr.Name)
	// The current setting priority is greater than Env L1Confirmations
	if ctx.GlobalIsSet(flags.DerivationConfirmations.Name) {
		c.L1.Confirmations = rpc.BlockNumber(ctx.GlobalInt64(flags.DerivationConfirmations.Name))
		log.Warn("derivation confirmations reset to ", c.L1.Confirmations)
	}
	if ctx.GlobalIsSet(flags.RollupContractAddress.Name) {
		addr := common.HexToAddress(ctx.GlobalString(flags.RollupContractAddress.Name))
		c.RollupContractAddress = addr
		if len(c.RollupContractAddress.Bytes()) == 0 {
			return errors.New("invalid DerivationDepositContractAddr")
		}
	} else if ctx.GlobalBool(flags.MainnetFlag.Name) {
		c.RollupContractAddress = types.MainnetRollupContractAddress
	} else if ctx.GlobalBool(flags.HoodiFlag.Name) {
		c.RollupContractAddress = types.HoodiRollupContractAddress
	}
	c.BeaconRpc = ctx.GlobalString(flags.L1BeaconAddr.Name)
	if len(c.BeaconRpcList()) == 0 {
		return errors.New("invalid L1BeaconAddr")
	}

	if ctx.GlobalIsSet(flags.DerivationStartHeight.Name) {
		c.StartHeight = ctx.GlobalUint64(flags.DerivationStartHeight.Name)
		if c.StartHeight == 0 {
			return errors.New("invalid DerivationStartHeight")
		}
	}

	if ctx.GlobalIsSet(flags.DerivationBaseHeight.Name) {
		c.BaseHeight = ctx.GlobalUint64(flags.DerivationBaseHeight.Name)
	}

	if ctx.GlobalIsSet(flags.DerivationPollInterval.Name) {
		c.PollInterval = ctx.GlobalDuration(flags.DerivationPollInterval.Name)
		if c.PollInterval == 0 {
			return errors.New("invalid pollInterval")
		}
	}
	if ctx.GlobalIsSet(flags.DerivationLogProgressInterval.Name) {
		c.LogProgressInterval = ctx.GlobalDuration(flags.DerivationLogProgressInterval.Name)
		if c.LogProgressInterval == 0 {
			return errors.New("invalid logProgressInterval")
		}
	}
	if ctx.GlobalIsSet(flags.DerivationFetchBlockRange.Name) {
		c.FetchBlockRange = ctx.GlobalUint64(flags.DerivationFetchBlockRange.Name)
		if c.FetchBlockRange == 0 {
			return errors.New("invalid fetchBlockRange")
		}
	}

	legacyValidatorMode := ctx.GlobalBool(flags.LegacyValidatorMode.Name)
	if legacyValidatorMode {
		log.Warn("--validator is deprecated; use --derivation.verify-mode=layer1")
		c.VerifyMode = VerifyModeLayer1
	}
	if ctx.GlobalIsSet(flags.DerivationVerifyMode.Name) {
		c.VerifyMode = ctx.GlobalString(flags.DerivationVerifyMode.Name)
	}
	normalized, err := validateAndDefaultVerifyMode(c.VerifyMode)
	if err != nil {
		return err
	}
	c.VerifyMode = normalized

	if c.VerifyMode == VerifyModeLayer1 {
		c.MetricsPort = ctx.GlobalUint64(flags.MetricsPort.Name)
		// Reject an out-of-range port up front: MetricsPort is a uint64, so a
		// misconfigured value would only surface later as an invalid listen
		// address whose ListenAndServe fails silently in the background. The
		// default (26660) is always in range, so a valid config never trips this.
		if c.MetricsPort == 0 || c.MetricsPort > 65535 {
			return fmt.Errorf("--%s must be in 1..65535, got %d", flags.MetricsPort.Name, c.MetricsPort)
		}
	}

	if ctx.GlobalIsSet(flags.DerivationReorgCheckDepth.Name) {
		c.ReorgCheckDepth = ctx.GlobalUint64(flags.DerivationReorgCheckDepth.Name)
	}
	if c.ReorgCheckDepth == 0 {
		c.ReorgCheckDepth = DefaultReorgCheckDepth
	}

	if ctx.GlobalIsSet(flags.DerivationBatchRetentionBlocks.Name) {
		c.BatchRetentionBlocks = ctx.GlobalUint64(flags.DerivationBatchRetentionBlocks.Name)
	}
	if c.BatchRetentionBlocks == 0 {
		c.BatchRetentionBlocks = DefaultBatchRetentionBlocks
	}

	if ctx.GlobalIsSet(flags.DerivationResetL1Height.Name) {
		c.ResetL1Height = ctx.GlobalUint64(flags.DerivationResetL1Height.Name)
	}

	if ctx.GlobalIsSet(flags.DerivationFaultDetection.Name) {
		c.FaultDetection = ctx.GlobalBoolT(flags.DerivationFaultDetection.Name)
	}

	l2EthAddr := ctx.GlobalString(flags.L2EthAddr.Name)
	l2EngineAddr := ctx.GlobalString(flags.L2EngineAddr.Name)
	fileName := ctx.GlobalString(flags.L2EngineJWTSecret.Name)
	var secret [32]byte
	fileName = strings.TrimSpace(fileName)
	if fileName == "" {
		return fmt.Errorf("file-name of jwt secret is empty")
	}
	if data, err := os.ReadFile(filepath.Clean(fileName)); err == nil {
		jwtSecret := common.FromHex(strings.TrimSpace(string(data)))
		if len(jwtSecret) != 32 {
			return fmt.Errorf("invalid jwt secret in path %s, not 32 hex-formatted bytes", fileName)
		}
		copy(secret[:], jwtSecret)
	} else {
		if _, err := io.ReadFull(rand.Reader, secret[:]); err != nil {
			return fmt.Errorf("failed to generate jwt secret: %w", err)
		}
		if err := os.WriteFile(fileName, []byte(hexutil.Encode(secret[:])), 0600); err != nil {
			return err
		}
	}
	c.L2.EthAddr = l2EthAddr
	c.L2.EngineAddr = l2EngineAddr
	c.L2.JwtSecret = secret

	return nil
}
