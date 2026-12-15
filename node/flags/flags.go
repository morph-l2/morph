package flags

import (
	"time"

	"github.com/urfave/cli"
)

const envVarPrefix = "MORPH_NODE_"

func prefixEnvVar(name string) string {
	return envVarPrefix + name
}

var (
	Home = cli.StringFlag{
		Name:     "home",
		Usage:    "home directory for morph-node",
		EnvVar:   prefixEnvVar("HOME"),
		Required: false,
	}

	L2EthAddr = cli.StringFlag{
		Name:   "l2.eth",
		Usage:  "Address of L2 Engine JSON-RPC endpoints to use (eth namespace required)",
		EnvVar: prefixEnvVar("L2_ETH_RPC"),
	}

	L2EngineAddr = cli.StringFlag{
		Name:   "l2.engine",
		Usage:  "Address of L2 Engine JSON-RPC endpoints to use (engine namespace required)",
		EnvVar: prefixEnvVar("L2_ENGINE_RPC"),
	}

	L2EngineJWTSecret = cli.StringFlag{
		Name:        "l2.jwt-secret",
		Usage:       "Path to JWT secret key. Keys are 32 bytes, hex encoded in a file. A new key will be generated if left empty.",
		EnvVar:      prefixEnvVar("L2_ENGINE_AUTH"),
		Value:       "",
		Destination: new(string),
	}

	MaxL1MessageNumPerBlock = cli.Uint64Flag{
		Name:   "maxL1MessageNumPerBlock",
		Usage:  "The max number allowed for L1 message type transactions to involve in one block",
		EnvVar: prefixEnvVar("MAX_L1_MESSAGE_NUM_PER_BLOCK"),
	}

	L2CrossDomainMessengerContractAddr = cli.StringFlag{
		Name:   "l2CDMContractAddr",
		Usage:  "L2CrossDomainMessenger contract address",
		EnvVar: prefixEnvVar("L2_CDM_CONTRACT_ADDRESS"),
	}

	L1NodeAddr = cli.StringFlag{
		Name:   "l1.rpc",
		Usage:  "Address of L1 User JSON-RPC endpoint to use (eth namespace required)",
		EnvVar: prefixEnvVar("L1_ETH_RPC"),
	}

	L1BeaconAddr = cli.StringFlag{
		Name:   "l1.beaconrpc",
		Usage:  "Address of L1 Beacon JSON-RPC endpoint(s) to use (eth namespace required). Supports a comma-separated list; endpoints are tried in order and derivation falls back to the next one when a beacon temporarily fails to serve blob sidecars",
		EnvVar: prefixEnvVar("L1_ETH_BEACON_RPC"),
	}

	L1Confirmations = cli.Int64Flag{
		Name:   "l1.confirmations",
		Usage:  "Number of confirmations on L1 needed for finalization",
		EnvVar: prefixEnvVar("L1_CONFIRMATIONS"),
	}

	// Flags for syncer
	SyncDepositContractAddr = cli.StringFlag{
		Name:   "sync.depositContractAddr",
		Usage:  "Contract address deployed on layer one",
		EnvVar: prefixEnvVar("SYNC_DEPOSIT_CONTRACT_ADDRESS"),
	}

	SyncStartHeight = cli.Uint64Flag{
		Name:   "sync.startHeight",
		Usage:  "Block height where syncer start to fetch",
		EnvVar: prefixEnvVar("SYNC_START_HEIGHT"),
	}

	SyncPollInterval = cli.DurationFlag{
		Name:   "sync.pollInterval",
		Usage:  "Frequency at which we query for new L1 messages",
		EnvVar: prefixEnvVar("SYNC_POLL_INTERVAL"),
	}

	SyncLogProgressInterval = cli.DurationFlag{
		Name:   "sync.logProgressInterval",
		Usage:  "frequency at which we log progress",
		EnvVar: prefixEnvVar("SYNC_LOG_PROGRESS_INTERVAL"),
	}

	SyncFetchBlockRange = cli.Uint64Flag{
		Name:   "sync.fetchBlockRange",
		Usage:  "Number of blocks that we collect in a single eth_getLogs query",
		EnvVar: prefixEnvVar("SYNC_FETCH_BLOCK_RANGE"),
	}

	// db options
	DBDataDir = cli.StringFlag{
		Name:   "db.dir",
		Usage:  "Directory of the data",
		EnvVar: prefixEnvVar("DB_DIR"),
	}

	DBNamespace = cli.StringFlag{
		Name:   "db.namespace",
		Usage:  "Database namespace",
		EnvVar: prefixEnvVar("DB_NAMESPACE"),
	}

	DBHandles = cli.IntFlag{
		Name:   "db.handles",
		Usage:  "Database handles",
		EnvVar: prefixEnvVar("DB_HANDLES"),
	}

	DBCache = cli.IntFlag{
		Name:   "db.cache",
		Usage:  "Database cache",
		EnvVar: prefixEnvVar("DB_CACHE"),
	}

	DBFreezer = cli.StringFlag{
		Name:   "db.freezer",
		Usage:  "Database freezer",
		EnvVar: prefixEnvVar("DB_FREEZER"),
	}

	TendermintConfigPath = &cli.StringFlag{
		Name:   "tdm.config",
		Usage:  "Directory of tendermint config file",
		EnvVar: prefixEnvVar("TDM_CONFIG"),
	}

	// Referenced by derivation.Config and its tests; not registered by morphnode.
	LegacyValidatorMode = cli.BoolFlag{
		Name:   "validator",
		Usage:  "Deprecated compatibility alias for --derivation.verify-mode=layer1",
		EnvVar: prefixEnvVar("VALIDATOR"),
	}

	// derivation
	RollupContractAddress = cli.StringFlag{
		Name:   "derivation.rollupAddress",
		Usage:  "Address of rollup contract",
		EnvVar: prefixEnvVar("ROLLUP_ADDRESS"),
	}

	DerivationStartHeight = cli.Uint64Flag{
		Name:   "derivation.startHeight",
		Usage:  "L1 block height where derivation start to fetch",
		EnvVar: prefixEnvVar("DERIVATION_START_HEIGHT"),
	}

	DerivationBaseHeight = cli.Uint64Flag{
		Name:   "derivation.baseHeight",
		Usage:  "The starting height of l2 derive, usually the node snapshot or other trusted starting height, before which stateRoot will not be checked",
		EnvVar: prefixEnvVar("DERIVATION_BASE_HEIGHT"),
	}

	DerivationPollInterval = cli.DurationFlag{
		Name:   "derivation.pollInterval",
		Usage:  "Frequency at which we query for rollup data",
		EnvVar: prefixEnvVar("DERIVATION_POLL_INTERVAL"),
	}

	DerivationLogProgressInterval = cli.DurationFlag{
		Name:   "derivation.logProgressInterval",
		Usage:  "frequency at which we log progress",
		EnvVar: prefixEnvVar("DERIVATION_LOG_PROGRESS_INTERVAL"),
	}

	DerivationFetchBlockRange = cli.Uint64Flag{
		Name:   "derivation.fetchBlockRange",
		Usage:  "Number of blocks that we collect in a single eth_getLogs query",
		EnvVar: prefixEnvVar("DERIVATION_FETCH_BLOCK_RANGE"),
	}

	// HotStuff consensus
	HotStuffValidators = cli.StringFlag{
		Name:   "hotstuff.validators",
		Usage:  "Path to the validator set file, identical on every node of the network (default: <home>/config/validators.json)",
		EnvVar: prefixEnvVar("HOTSTUFF_VALIDATORS"),
	}
	HotStuffKey = cli.StringFlag{
		Name:   "hotstuff.key",
		Usage:  "Path to this node's validator key file (default: <home>/config/validator_key.json). A node without a key file follows the chain without voting",
		EnvVar: prefixEnvVar("HOTSTUFF_KEY"),
	}
	HotStuffBlockTime = cli.DurationFlag{
		Name:   "hotstuff.blockTime",
		Usage:  "Minimum interval between HotStuff proposals (0 disables pacing)",
		EnvVar: prefixEnvVar("HOTSTUFF_BLOCK_TIME"),
		Value:  10 * time.Millisecond,
	}
	HotStuffTimeout = cli.DurationFlag{
		Name:   "hotstuff.timeout",
		Usage:  "HotStuff view timeout (must be positive)",
		EnvVar: prefixEnvVar("HOTSTUFF_TIMEOUT"),
		Value:  1500 * time.Millisecond,
	}

	MainnetFlag = cli.BoolFlag{
		Name:  "mainnet",
		Usage: "Morph mainnet",
	}

	HoodiFlag = cli.BoolFlag{
		Name:  "hoodi",
		Usage: "Morph Hoodi testnet",
	}

	DerivationConfirmations = cli.Int64Flag{
		Name:   "derivation.confirmations",
		Usage:  "How deep derivation reads L1: a positive number is a fixed depth below latest, -1 latest, -3 finalized, -4 safe. Applies to every verify mode; defaults to 10 blocks paired with the L1 reorg detector",
		EnvVar: prefixEnvVar("DERIVATION_CONFIRMATIONS"),
	}

	DerivationVerifyMode = cli.StringFlag{
		Name:   "derivation.verify-mode",
		Usage:  `"local" (default) runs HotStuff; nonvoting observers also verify batches against L1. "layer1" derives blocks from L1 without running consensus or P2P.`,
		EnvVar: prefixEnvVar("DERIVATION_VERIFY_MODE"),
		Value:  "local",
	}

	DerivationReorgCheckDepth = cli.Uint64Flag{
		Name:   "derivation.reorg-check-depth",
		Usage:  "Number of recent L1 blocks to check for reorgs (SPEC-005 §4.7.6). The scan is a no-op when --derivation.confirmations=finalized (L1 finalized doesn't reorg) and load-bearing when set lower; the gate is intentionally absent so behavior is uniform across configs. Default 64.",
		EnvVar: prefixEnvVar("DERIVATION_REORG_CHECK_DEPTH"),
		Value:  64,
	}
	DerivationBatchRetentionBlocks = cli.Uint64Flag{
		Name:   "derivation.batch-retention-blocks",
		Usage:  "Keep records of the most recently derived batches covering at least this many L2 blocks (layer1 verify mode). When the L2 execution client restarts with a head below what was already derived, derivation rewinds its L1 cursor to the recorded batch holding the first missing block and derives it again. Should exceed the number of blocks the execution client can lose on an unclean stop; a larger loss is not recovered automatically and needs --derivation.reset-l1-height. Default 128.",
		EnvVar: prefixEnvVar("DERIVATION_BATCH_RETENTION_BLOCKS"),
		Value:  128,
	}

	DerivationResetL1Height = cli.Uint64Flag{
		Name:   "derivation.reset-l1-height",
		Usage:  "One-off manual recovery: at startup, overwrite the persisted derivation L1 cursor with this height, so derivation scans L1 again from the next block. Blocks the execution client already has are skipped. Remove the flag after the node has started with it; while it stays set, every restart resets the cursor again. 0 (the default) does nothing.",
		EnvVar: prefixEnvVar("DERIVATION_RESET_L1_HEIGHT"),
	}
	// Logger
	LogLevel = &cli.StringFlag{
		Name:   "log.level",
		Usage:  "log level: debug, info(default), error, none",
		EnvVar: prefixEnvVar("LOG_LEVEL"),
	}

	LogFormat = &cli.StringFlag{
		Name:   "log.format",
		Usage:  "log format: plain(default), json",
		EnvVar: prefixEnvVar("LOG_FORMAT"),
	}

	LogFilename = cli.StringFlag{
		Name:   "log.filename",
		Usage:  "The target file for writing logs, backup log files will be retained in the same directory.",
		EnvVar: prefixEnvVar("LOG_FILENAME"),
	}
	LogFileMaxSize = cli.IntFlag{
		Name:   "log.maxsize",
		Usage:  "The maximum size in megabytes of the log file before it gets rotated. It defaults to 100 megabytes. It is used only when log.filename is provided.",
		Value:  100,
		EnvVar: prefixEnvVar("LOG_FILE_MAX_SIZE"),
	}
	LogFileMaxAge = cli.IntFlag{
		Name:   "log.maxage",
		Usage:  "The maximum number of days to retain old log files based on the timestamp encoded in their filename. It defaults to 30 days. It is used only when log.filename is provided.",
		Value:  30,
		EnvVar: prefixEnvVar("LOG_FILE_MAX_AGE"),
	}
	LogCompress = cli.BoolFlag{
		Name:   "log.compress",
		Usage:  "Compress determines if the rotated log files should be compressed using gzip. The default is not to perform compression. It is used only when log.filename is provided.",
		EnvVar: prefixEnvVar("LOG_COMPRESS"),
	}

	// metrics
	MetricsServerEnable = cli.BoolFlag{
		Name:   "metrics-server-enable",
		Usage:  "Whether the node serves Prometheus metrics. Overrides [instrumentation] prometheus from config.toml when explicitly set.",
		EnvVar: prefixEnvVar("METRICS_SERVER_ENABLE"),
	}
	// MetricsPort optionally overrides the metrics port. When unset, the
	// complete [instrumentation] address from config.toml is preserved.
	MetricsPort = cli.Uint64Flag{
		Name:   "metrics-port",
		Usage:  "Port the metrics server binds to. Overrides the port of [instrumentation] prometheus_listen_addr from config.toml when set.",
		Value:  26660,
		EnvVar: prefixEnvVar("METRICS_PORT"),
	}
)

var Flags = []cli.Flag{
	Home,
	L1NodeAddr,
	L1Confirmations,
	L2EthAddr,
	L2EngineAddr,
	L2EngineJWTSecret,
	MaxL1MessageNumPerBlock,
	L2CrossDomainMessengerContractAddr,

	// sync optioins
	SyncDepositContractAddr,
	SyncStartHeight,
	SyncPollInterval,
	SyncLogProgressInterval,
	SyncFetchBlockRange,

	// db options
	DBDataDir,
	DBNamespace,
	DBHandles,
	DBCache,
	DBFreezer,

	TendermintConfigPath,

	// derivation
	RollupContractAddress,
	DerivationStartHeight,
	DerivationBaseHeight,
	DerivationPollInterval,
	DerivationLogProgressInterval,
	DerivationFetchBlockRange,
	DerivationConfirmations,
	DerivationVerifyMode,
	DerivationReorgCheckDepth,
	DerivationBatchRetentionBlocks,
	DerivationResetL1Height,
	L1BeaconAddr,

	// hotstuff consensus
	HotStuffValidators,
	HotStuffKey,
	HotStuffBlockTime,
	HotStuffTimeout,

	MainnetFlag,
	HoodiFlag,

	// logger
	LogLevel,
	LogFormat,
	LogFilename,
	LogFileMaxSize,
	LogFileMaxAge,
	LogCompress,

	// metrics
	MetricsServerEnable,
	MetricsPort,
}
