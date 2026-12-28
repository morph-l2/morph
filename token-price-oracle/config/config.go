package config

import (
	"fmt"
	"morph-l2/bindings/predeploys"
	"strconv"
	"strings"
	"time"

	"github.com/morph-l2/go-ethereum/common"
	"github.com/urfave/cli"
	"morph-l2/token-price-oracle/flags"
)

const (
	// MaxPriceThresholdBPS is the maximum allowed price threshold in basis points (100% = 10000 bps)
	MaxPriceThresholdBPS = 10000
)

// PriceFeedType represents the type of price feed source
type PriceFeedType string

const (
	PriceFeedTypeBitget    PriceFeedType = "bitget"
	PriceFeedTypeBinance   PriceFeedType = "binance"
	PriceFeedTypeChainlink PriceFeedType = "chainlink"
	PriceFeedTypeOKX       PriceFeedType = "okx"
	PriceFeedTypePyth      PriceFeedType = "pyth"
	PriceFeedTypeResolved  PriceFeedType = "resolved"
)

// ValidPriceFeedTypes returns all valid price feed types
func ValidPriceFeedTypes() []PriceFeedType {
	return []PriceFeedType{
		PriceFeedTypeChainlink,
		PriceFeedTypePyth,
		PriceFeedTypeResolved,
		PriceFeedTypeBitget,
		PriceFeedTypeBinance,
		PriceFeedTypeOKX,
	}
}

// IsValidPriceFeedType checks if a string is a valid price feed type
func IsValidPriceFeedType(s string) bool {
	feedType := PriceFeedType(s)
	for _, valid := range ValidPriceFeedTypes() {
		if feedType == valid {
			return true
		}
	}
	return false
}

// String returns the string representation of PriceFeedType
func (p PriceFeedType) String() string {
	return string(p)
}

// Config contains all service configurations
type Config struct {
	// RPC endpoints
	L2RPC string
	// Contract addresses
	L2TokenRegistryAddr common.Address
	// Private key
	PrivateKey string
	// Price update parameters
	PriceUpdateInterval   time.Duration                       // Price update interval
	PriceThreshold        uint64                              // Price change threshold percentage to trigger update
	PriceFeedPriority     []PriceFeedType                     // Price feed types in priority order (fallback mechanism)
	TokenMappings         map[PriceFeedType]map[uint16]string // Token ID to trading pair mappings for each price feed type
	BitgetAPIBaseURL      string                              // Bitget API base URL
	BinanceAPIBaseURL     string                              // Binance API base URL
	OKXAPIBaseURL         string                              // OKX API base URL
	ChainlinkRPC          string                              // RPC URL used for Chainlink feeds
	ChainlinkETHUSDFeed   common.Address                      // ETH/USD AggregatorV3 feed address
	ChainlinkMaxStaleness time.Duration                       // Maximum accepted age for Chainlink feed rounds
	PythHermesBaseURL     string                              // Pyth Hermes API base URL
	PythAPIKey            string                              // Pyth Hermes API key, required when the Pyth feed is enabled
	PythETHUSDPriceID     string                              // Pyth ETH/USD price ID
	PythMaxStaleness      time.Duration                       // Maximum accepted age for Pyth prices
	PythMaxConfidenceBPS  uint64                              // Maximum accepted Pyth confidence interval in BPS (0 disables)

	ResolvedPriceAPIBaseURL string // Resolved price API base URL
	ResolvedPriceETHAsset   string // chain/contract the resolved feed prices as ETH/USD
	// Gateway credentials for the resolved price API; all empty sends unsigned requests
	ResolvedPriceGatewayAppID     string
	ResolvedPriceGatewayAccessKey string
	ResolvedPriceGatewaySecretKey string

	// External sign
	ExternalSign        bool
	ExternalSignAddress string
	ExternalSignAppid   string
	ExternalSignChain   string
	ExternalSignUrl     string
	ExternalSignRsaPriv string

	// Metrics
	MetricsServerEnable bool
	MetricsHostname     string
	MetricsPort         uint64

	// Logging
	LogLevel       string
	LogTerminal    bool
	LogFilename    string
	LogFileMaxSize int
	LogFileMaxAge  int
	LogCompress    bool

	// Gas fee caps (optional - if set, use as max cap)
	GasFeeCap *uint64 // Max gas fee cap in wei (nil means no cap)
	GasTipCap *uint64 // Max gas tip cap in wei (nil means no cap)
}

// LoadConfig loads configuration from cli.Context
func LoadConfig(ctx *cli.Context) (*Config, error) {
	cfg := &Config{
		L2RPC:      ctx.String(flags.L2EthRPCFlag.Name),
		PrivateKey: ctx.String(flags.PrivateKeyFlag.Name),

		// External sign
		ExternalSign:        ctx.Bool(flags.ExternalSignFlag.Name),
		ExternalSignAddress: ctx.String(flags.ExternalSignAddressFlag.Name),
		ExternalSignAppid:   ctx.String(flags.ExternalSignAppidFlag.Name),
		ExternalSignChain:   ctx.String(flags.ExternalSignChainFlag.Name),
		ExternalSignUrl:     ctx.String(flags.ExternalSignUrlFlag.Name),
		ExternalSignRsaPriv: ctx.String(flags.ExternalSignRsaPrivFlag.Name),

		MetricsServerEnable: ctx.Bool(flags.MetricsServerEnableFlag.Name),
		MetricsHostname:     ctx.String(flags.MetricsHostnameFlag.Name),
		MetricsPort:         ctx.Uint64(flags.MetricsPortFlag.Name),

		LogLevel:       ctx.String(flags.LogLevelFlag.Name),
		LogFilename:    ctx.String(flags.LogFilenameFlag.Name),
		LogFileMaxSize: ctx.Int(flags.LogFileMaxSizeFlag.Name),
		LogFileMaxAge:  ctx.Int(flags.LogFileMaxAgeFlag.Name),
		LogCompress:    ctx.Bool(flags.LogCompressFlag.Name),
	}

	// Gas fee caps (only set if flag is explicitly provided)
	if ctx.IsSet(flags.GasFeeCapFlag.Name) {
		v := ctx.Uint64(flags.GasFeeCapFlag.Name)
		cfg.GasFeeCap = &v
	}
	if ctx.IsSet(flags.GasTipCapFlag.Name) {
		v := ctx.Uint64(flags.GasTipCapFlag.Name)
		cfg.GasTipCap = &v
	}

	// Validate GasFeeCap >= GasTipCap when both are set (EIP-1559 invariant)
	if cfg.GasFeeCap != nil && cfg.GasTipCap != nil && *cfg.GasFeeCap < *cfg.GasTipCap {
		return nil, fmt.Errorf("--gas-fee-cap (%d) must be >= --gas-tip-cap (%d)", *cfg.GasFeeCap, *cfg.GasTipCap)
	}

	// Parse token registry address (optional)
	cfg.L2TokenRegistryAddr = predeploys.L2TokenRegistryAddr

	// Parse price update interval
	cfg.PriceUpdateInterval = ctx.Duration(flags.PriceUpdateIntervalFlag.Name)

	cfg.PriceThreshold = ctx.Uint64(flags.PriceThresholdFlag.Name)

	// Validate price threshold is reasonable (basis points should be 0-MaxPriceThresholdBPS)
	if cfg.PriceThreshold > MaxPriceThresholdBPS {
		return nil, fmt.Errorf("price threshold %d is too large (should be 0-%d basis points, where %d bps = 100%%)",
			cfg.PriceThreshold, MaxPriceThresholdBPS, MaxPriceThresholdBPS)
	}

	// Parse and validate price feed priority list
	priorityStr := ctx.String(flags.PriceFeedPriorityFlag.Name)
	if priorityStr == "" {
		return nil, fmt.Errorf("price feed priority list cannot be empty")
	}

	priorityParts := strings.Split(priorityStr, ",")
	cfg.PriceFeedPriority = make([]PriceFeedType, 0, len(priorityParts))
	seenTypes := make(map[PriceFeedType]bool)

	for _, part := range priorityParts {
		part = strings.TrimSpace(part)
		if part == "" {
			continue
		}
		if !IsValidPriceFeedType(part) {
			validTypes := make([]string, len(ValidPriceFeedTypes()))
			for i, t := range ValidPriceFeedTypes() {
				validTypes[i] = t.String()
			}
			return nil, fmt.Errorf("invalid price feed type '%s' in priority list (must be one of: %s)", part, strings.Join(validTypes, ", "))
		}
		feedType := PriceFeedType(part)
		if seenTypes[feedType] {
			return nil, fmt.Errorf("duplicate price feed type '%s' in priority list", part)
		}
		seenTypes[feedType] = true
		cfg.PriceFeedPriority = append(cfg.PriceFeedPriority, feedType)
	}

	if len(cfg.PriceFeedPriority) == 0 {
		return nil, fmt.Errorf("price feed priority list cannot be empty after parsing")
	}

	// Helper function to parse token mapping
	parseTokenMapping := func(mappingStr string) (map[uint16]string, error) {
		mapping := make(map[uint16]string)
		if mappingStr == "" {
			return mapping, nil
		}
		pairs := strings.Split(mappingStr, ",")
		for _, pair := range pairs {
			pair = strings.TrimSpace(pair)
			if pair == "" {
				continue
			}
			parts := strings.Split(pair, ":")
			if len(parts) != 2 {
				return nil, fmt.Errorf("invalid token mapping pair '%s' (expected format: tokenID:symbol)", pair)
			}
			tokenID, err := strconv.ParseUint(strings.TrimSpace(parts[0]), 10, 16)
			if err != nil {
				return nil, fmt.Errorf("invalid token ID in mapping '%s': %w", parts[0], err)
			}
			symbol := strings.TrimSpace(parts[1])
			mapping[uint16(tokenID)] = symbol
		}
		return mapping, nil
	}

	// Parse all token mappings for different price feed types
	cfg.TokenMappings = make(map[PriceFeedType]map[uint16]string)

	bitgetMapping, err := parseTokenMapping(ctx.String(flags.TokenMappingBitgetFlag.Name))
	if err != nil {
		return nil, fmt.Errorf("failed to parse bitget token mapping: %w", err)
	}
	if len(bitgetMapping) > 0 {
		cfg.TokenMappings[PriceFeedTypeBitget] = bitgetMapping
	}

	binanceMapping, err := parseTokenMapping(ctx.String(flags.TokenMappingBinanceFlag.Name))
	if err != nil {
		return nil, fmt.Errorf("failed to parse binance token mapping: %w", err)
	}
	if len(binanceMapping) > 0 {
		cfg.TokenMappings[PriceFeedTypeBinance] = binanceMapping
	}

	okxMapping, err := parseTokenMapping(ctx.String(flags.TokenMappingOKXFlag.Name))
	if err != nil {
		return nil, fmt.Errorf("failed to parse okx token mapping: %w", err)
	}
	if len(okxMapping) > 0 {
		cfg.TokenMappings[PriceFeedTypeOKX] = okxMapping
	}

	chainlinkMapping, err := parseTokenMapping(ctx.String(flags.TokenMappingChainlinkFlag.Name))
	if err != nil {
		return nil, fmt.Errorf("failed to parse chainlink token mapping: %w", err)
	}
	if len(chainlinkMapping) > 0 {
		cfg.TokenMappings[PriceFeedTypeChainlink] = chainlinkMapping
	}

	pythMapping, err := parseTokenMapping(ctx.String(flags.TokenMappingPythFlag.Name))
	if err != nil {
		return nil, fmt.Errorf("failed to parse pyth token mapping: %w", err)
	}
	if len(pythMapping) > 0 {
		cfg.TokenMappings[PriceFeedTypePyth] = pythMapping
	}

	resolvedMapping, err := parseTokenMapping(ctx.String(flags.TokenMappingResolvedFlag.Name))
	if err != nil {
		return nil, fmt.Errorf("failed to parse resolved token mapping: %w", err)
	}
	if len(resolvedMapping) > 0 {
		cfg.TokenMappings[PriceFeedTypeResolved] = resolvedMapping
	}

	// Parse API base URLs
	cfg.BitgetAPIBaseURL = ctx.String(flags.BitgetAPIBaseURLFlag.Name)
	cfg.BinanceAPIBaseURL = ctx.String(flags.BinanceAPIBaseURLFlag.Name)
	cfg.OKXAPIBaseURL = ctx.String(flags.OKXAPIBaseURLFlag.Name)
	cfg.ResolvedPriceAPIBaseURL = strings.TrimSpace(ctx.String(flags.ResolvedPriceAPIBaseURLFlag.Name))
	cfg.ResolvedPriceETHAsset = strings.TrimSpace(ctx.String(flags.ResolvedPriceETHAssetFlag.Name))
	cfg.ResolvedPriceGatewayAppID = strings.TrimSpace(ctx.String(flags.ResolvedPriceGatewayAppIDFlag.Name))
	cfg.ResolvedPriceGatewayAccessKey = strings.TrimSpace(ctx.String(flags.ResolvedPriceGatewayAccessKeyFlag.Name))
	cfg.ResolvedPriceGatewaySecretKey = strings.TrimSpace(ctx.String(flags.ResolvedPriceGatewaySecretKeyFlag.Name))
	cfg.ChainlinkRPC = ctx.String(flags.ChainlinkRPCFlag.Name)
	cfg.ChainlinkMaxStaleness = ctx.Duration(flags.ChainlinkMaxStalenessFlag.Name)
	cfg.PythHermesBaseURL = ctx.String(flags.PythHermesBaseURLFlag.Name)
	cfg.PythAPIKey = strings.TrimSpace(ctx.String(flags.PythAPIKeyFlag.Name))
	cfg.PythETHUSDPriceID = strings.TrimSpace(ctx.String(flags.PythETHUSDPriceIDFlag.Name))
	cfg.PythMaxStaleness = ctx.Duration(flags.PythMaxStalenessFlag.Name)
	cfg.PythMaxConfidenceBPS = ctx.Uint64(flags.PythMaxConfidenceBPSFlag.Name)
	chainlinkETHUSDFeed := strings.TrimSpace(ctx.String(flags.ChainlinkETHUSDFeedFlag.Name))
	if chainlinkETHUSDFeed != "" {
		if !common.IsHexAddress(chainlinkETHUSDFeed) {
			return nil, fmt.Errorf("invalid chainlink ETH/USD feed address: %s", chainlinkETHUSDFeed)
		}
		cfg.ChainlinkETHUSDFeed = common.HexToAddress(chainlinkETHUSDFeed)
	}

	// Validate API URLs for configured feeds (non-empty check only)
	for _, feedType := range cfg.PriceFeedPriority {
		switch feedType {
		case PriceFeedTypeChainlink:
			if cfg.ChainlinkRPC == "" {
				return nil, fmt.Errorf("chainlink feed is configured but --chainlink-rpc is not set")
			}
			if cfg.ChainlinkETHUSDFeed == (common.Address{}) {
				return nil, fmt.Errorf("chainlink feed is configured but --chainlink-eth-usd-feed is not set")
			}
			if cfg.ChainlinkMaxStaleness <= 0 {
				return nil, fmt.Errorf("chainlink max staleness must be positive")
			}
			if len(cfg.TokenMappings[PriceFeedTypeChainlink]) == 0 {
				return nil, fmt.Errorf("chainlink feed is configured but --token-mapping-chainlink is not set")
			}

		case PriceFeedTypePyth:
			if cfg.PythHermesBaseURL == "" {
				return nil, fmt.Errorf("pyth feed is configured but --pyth-hermes-base-url is not set")
			}
			if cfg.PythETHUSDPriceID == "" {
				return nil, fmt.Errorf("pyth feed is configured but --pyth-eth-usd-price-id is not set")
			}
			if cfg.PythAPIKey == "" {
				return nil, fmt.Errorf("pyth feed is configured but --pyth-api-key is not set")
			}
			if cfg.PythMaxStaleness <= 0 {
				return nil, fmt.Errorf("pyth max staleness must be positive")
			}
			if len(cfg.TokenMappings[PriceFeedTypePyth]) == 0 {
				return nil, fmt.Errorf("pyth feed is configured but --token-mapping-pyth is not set")
			}

		case PriceFeedTypeResolved:
			if cfg.ResolvedPriceAPIBaseURL == "" {
				return nil, fmt.Errorf("resolved feed is configured but --resolved-price-api-base-url is not set")
			}
			if cfg.ResolvedPriceETHAsset == "" {
				return nil, fmt.Errorf("resolved feed is configured but --resolved-price-eth-asset is empty")
			}
			if len(cfg.TokenMappings[PriceFeedTypeResolved]) == 0 {
				return nil, fmt.Errorf("resolved feed is configured but --token-mapping-resolved is not set")
			}
			anySet := cfg.ResolvedPriceGatewayAppID != "" || cfg.ResolvedPriceGatewayAccessKey != "" || cfg.ResolvedPriceGatewaySecretKey != ""
			allSet := cfg.ResolvedPriceGatewayAppID != "" && cfg.ResolvedPriceGatewayAccessKey != "" && cfg.ResolvedPriceGatewaySecretKey != ""
			if anySet && !allSet {
				return nil, fmt.Errorf("--resolved-price-gateway-app-id, --resolved-price-gateway-access-key and --resolved-price-gateway-secret-key must be set together")
			}

		case PriceFeedTypeBitget:
			if cfg.BitgetAPIBaseURL == "" {
				return nil, fmt.Errorf("bitget feed is configured but --bitget-api-base-url is not set")
			}

		case PriceFeedTypeBinance:
			if cfg.BinanceAPIBaseURL == "" {
				return nil, fmt.Errorf("binance feed is configured but --binance-api-base-url is not set")
			}
			if len(cfg.TokenMappings[PriceFeedTypeBinance]) == 0 {
				return nil, fmt.Errorf("binance feed is configured but --token-mapping-binance is not set")
			}

		case PriceFeedTypeOKX:
			if cfg.OKXAPIBaseURL == "" {
				return nil, fmt.Errorf("okx feed is configured but --okx-api-base-url is not set")
			}
			if len(cfg.TokenMappings[PriceFeedTypeOKX]) == 0 {
				return nil, fmt.Errorf("okx feed is configured but --token-mapping-okx is not set")
			}
		}
	}

	// Validate external sign config
	if cfg.ExternalSign {
		if cfg.ExternalSignAddress == "" || cfg.ExternalSignUrl == "" ||
			cfg.ExternalSignAppid == "" || cfg.ExternalSignChain == "" ||
			cfg.ExternalSignRsaPriv == "" {
			return nil, fmt.Errorf("external sign is enabled but missing required config: address=%s, url=%s, appid=%s, chain=%s, rsa_priv_set=%t",
				cfg.ExternalSignAddress, cfg.ExternalSignUrl, cfg.ExternalSignAppid, cfg.ExternalSignChain, cfg.ExternalSignRsaPriv != "")
		}

		// Validate address format
		if !common.IsHexAddress(cfg.ExternalSignAddress) {
			return nil, fmt.Errorf("invalid external sign address format: %s", cfg.ExternalSignAddress)
		}
	} else {
		// If not using external sign, private key is required
		if cfg.PrivateKey == "" {
			return nil, fmt.Errorf("private key is required when external sign is not enabled")
		}
	}

	return cfg, nil
}

// MetricAddress returns the metrics server address
func (c *Config) MetricAddress() string {
	return fmt.Sprintf("%s:%d", c.MetricsHostname, c.MetricsPort)
}
