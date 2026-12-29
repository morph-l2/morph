package utils

import (
	"fmt"
	"math"
	"time"

	"github.com/urfave/cli"

	"morph-l2/tx-submitter/flags"
)

type Config struct {
	/* Required Params */

	// BuildEnv identifies the environment this binary is intended for, i.e.
	// production, development, etc.
	BuildEnv string

	// EthNetworkName identifies the intended Ethereum network.
	EthNetworkName string

	// L1EthRpcs are the HTTP provider URLs for L1, in priority order.
	L1EthRpcs []string
	// l1 ws rpc provider url
	L1WsRpc string

	// L2EthRpc is the HTTP provider URL for L1.
	L2EthRpcs []string

	// RollupAddress is the Rollup contract address.
	RollupAddress string
	// SubmitterAddress is the Submitter contract address.
	SubmitterAddress string
	// BatchBlockInterval and BatchTimeout are explicit batch sealing triggers.
	// A zero value disables the corresponding trigger, but not both.
	BatchBlockInterval uint64
	BatchTimeout       uint64

	// PollInterval is the delay between querying L2 for more transaction
	// and creating a new batch.
	PollInterval time.Duration

	// LogLevel is the lowest log level that will be output.
	LogLevel string

	// PrivateKey the private key of the wallet used to submit
	// transactions to the rollup contract.
	PrivateKey string
	// FinalizePrivateKey is the local private key of the finalize account.
	FinalizePrivateKey string
	// FinalizeJournalFilePath is the journal file of the finalize account.
	FinalizeJournalFilePath string
	TxTimeout               time.Duration

	// finalize
	// if start finalize
	Finalize bool
	// metrics
	MetricsServerEnable bool
	MetricsHostname     string
	MetricsPort         uint64

	// tx fee limit
	TxFeeLimit uint64

	LogFilename    string
	LogFileMaxSize int
	LogFileMaxAge  int
	LogCompress    bool

	// rollup interval
	RollupInterval time.Duration
	// finalize interval
	FinalizeInterval time.Duration
	// tx process interval
	TxProcessInterval time.Duration

	// rollup gas base
	RollupTxGasBase uint64
	// rollup gas per l1 msg
	RollupTxGasPerL1Msg uint64
	// gas limit buffer
	GasLimitBuffer uint64

	// journal file path
	JournalFilePath string
	// tip bump
	TipFeeBump uint64
	MaxTip     uint64
	MinTip     uint64
	MaxBaseFee uint64
	//max txs in pendingpool
	MaxTxsInPendingPool uint64

	// external sign
	ExternalSign        bool
	ExternalSignAddress string
	// ExternalSignFinalizeAddress is the external sign address of the finalize account.
	ExternalSignFinalizeAddress string
	ExternalSignAppid           string
	ExternalSignChain           string
	ExternalSignUrl             string
	ExternalSignRsaPriv         string
	// rough estimate gas switch
	RoughEstimateGas bool
	// leveldb path name
	LeveldbPathName            string
	BlockNotIncreasedThreshold int64
	// enable seal batch
	SealBatch bool
	// max blob count per batch
	MaxBlobCount int
	// Maximum L1 messages per locally sealed batch (0 disables the configured limit).
	MaxL1MessagesPerBatch uint64
	// unix timestamp at which V2 multi-blob batch format is activated (0 = disabled)
	BatchV2UpgradeTime uint64
}

// NewConfig parses the DriverConfig from the provided flags or environment variables.
// This method fails if ValidateConfig deems the configuration to be malformed.
func NewConfig(ctx *cli.Context) (Config, error) {
	cfg := Config{
		/* Required Flags */
		BuildEnv:                ctx.GlobalString(flags.BuildEnvFlag.Name),
		L1EthRpcs:               ctx.GlobalStringSlice(flags.L1EthRpcFlag.Name),
		L2EthRpcs:               ctx.GlobalStringSlice(flags.L2EthRpcsFlag.Name),
		LogLevel:                ctx.GlobalString(flags.LogLevelFlag.Name),
		PrivateKey:              ctx.GlobalString(flags.PrivateKeyFlag.Name),
		FinalizePrivateKey:      ctx.GlobalString(flags.FinalizePrivateKeyFlag.Name),
		FinalizeJournalFilePath: ctx.GlobalString(flags.FinalizeJournalFlag.Name),
		TxTimeout:               ctx.GlobalDuration(flags.TxTimeoutFlag.Name),
		// finalize
		Finalize: ctx.GlobalBool(flags.FinalizeFlag.Name),
		// L1 contracts and batch sealing configuration
		RollupAddress:      ctx.GlobalString(flags.RollupAddressFlag.Name),
		SubmitterAddress:   ctx.GlobalString(flags.SubmitterAddressFlag.Name),
		BatchBlockInterval: ctx.GlobalUint64(flags.BatchBlockIntervalFlag.Name),
		BatchTimeout:       ctx.GlobalUint64(flags.BatchTimeoutFlag.Name),
		// metrics
		MetricsServerEnable: ctx.GlobalBool(flags.MetricsServerEnable.Name),
		MetricsHostname:     ctx.GlobalString(flags.MetricsHostname.Name),
		MetricsPort:         ctx.GlobalUint64(flags.MetricsPort.Name),
		// tx config
		TxFeeLimit: ctx.GlobalUint64(flags.TxFeeLimitFlag.Name),

		LogFilename:    ctx.GlobalString(flags.LogFilename.Name),
		LogFileMaxSize: ctx.GlobalInt(flags.LogFileMaxSize.Name),
		LogFileMaxAge:  ctx.GlobalInt(flags.LogFileMaxAge.Name),
		LogCompress:    ctx.GlobalBool(flags.LogCompress.Name),

		RollupInterval:    ctx.GlobalDuration(flags.RollupInterval.Name),
		FinalizeInterval:  ctx.GlobalDuration(flags.FinalizeInterval.Name),
		TxProcessInterval: ctx.GlobalDuration(flags.TxProcessInterval.Name),

		RollupTxGasBase:     ctx.GlobalUint64(flags.RollupTxGasBase.Name),
		RollupTxGasPerL1Msg: ctx.GlobalUint64(flags.RollupTxGasPerL1Msg.Name),

		GasLimitBuffer: ctx.GlobalUint64(flags.GasLimitBuffer.Name),

		JournalFilePath:     ctx.GlobalString(flags.JournalFlag.Name),
		TipFeeBump:          ctx.GlobalUint64(flags.TipFeeBumpFlag.Name),
		MaxTip:              ctx.GlobalUint64(flags.MaxTipFlag.Name),
		MinTip:              ctx.GlobalUint64(flags.MinTipFlag.Name),
		MaxBaseFee:          ctx.GlobalUint64(flags.MaxBaseFeeFlag.Name),
		MaxTxsInPendingPool: ctx.GlobalUint64(flags.MaxTxsInPendingPoolFlag.Name),

		// external sign
		ExternalSign:                ctx.GlobalBool(flags.ExternalSign.Name),
		ExternalSignAppid:           ctx.GlobalString(flags.ExternalSignAppid.Name),
		ExternalSignAddress:         ctx.GlobalString(flags.ExternalSignAddress.Name),
		ExternalSignFinalizeAddress: ctx.GlobalString(flags.ExternalSignFinalizeAddress.Name),
		ExternalSignChain:           ctx.GlobalString(flags.ExternalSignChain.Name),
		ExternalSignUrl:             ctx.GlobalString(flags.ExternalSignUrl.Name),
		ExternalSignRsaPriv:         ctx.GlobalString(flags.ExternalSignRsaPriv.Name),
		// rough estimate gas switch
		RoughEstimateGas: ctx.GlobalBool(flags.RoughEstimateGasFlag.Name),

		// leveldb path name
		LeveldbPathName: ctx.GlobalString(flags.LeveldbPathNameFlag.Name),
		// BlockNotIncreasedThreshold
		BlockNotIncreasedThreshold: ctx.GlobalInt64(flags.BlockNotIncreasedThreshold.Name),
		// SealBatch
		SealBatch:             ctx.GlobalBool(flags.SealBatch.Name),
		MaxBlobCount:          ctx.GlobalInt(flags.MaxBlobCountFlag.Name),
		MaxL1MessagesPerBatch: ctx.GlobalUint64(flags.MaxL1MessagesPerBatchFlag.Name),
		// BatchV2UpgradeTime
		BatchV2UpgradeTime: ctx.GlobalUint64(flags.BatchV2UpgradeTimeFlag.Name),
	}

	if err := validateBatchSealingConfig(cfg.BatchBlockInterval, cfg.BatchTimeout); err != nil {
		return Config{}, err
	}
	if cfg.MaxL1MessagesPerBatch > math.MaxUint16 {
		return Config{}, fmt.Errorf("max_l1_messages_per_batch must not exceed %d, got %d", math.MaxUint16, cfg.MaxL1MessagesPerBatch)
	}

	return cfg, nil
}

func validateBatchSealingConfig(blockInterval, timeout uint64) error {
	if blockInterval == 0 && timeout == 0 {
		return fmt.Errorf("batch_block_interval and batch_timeout cannot both be zero")
	}
	return nil
}
