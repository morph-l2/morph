package updater

import (
	"fmt"
	"net/url"

	"github.com/morph-l2/go-ethereum/common"
	"github.com/morph-l2/go-ethereum/log"

	"morph-l2/bindings/bindings"
	"morph-l2/token-price-oracle/client"
	"morph-l2/token-price-oracle/config"
)

// CreatePriceUpdater creates price updater if conditions are met
func CreatePriceUpdater(
	cfg *config.Config,
	l2Client *client.L2Client,
	txManager *TxManager,
) (*PriceUpdater, error) {
	if cfg.L2TokenRegistryAddr == (common.Address{}) {
		return nil, fmt.Errorf("price update enabled but token registry address not set")
	}

	// Create registry contract
	registryContract, err := bindings.NewL2TokenRegistry(cfg.L2TokenRegistryAddr, l2Client.GetClient())
	if err != nil {
		return nil, fmt.Errorf("failed to create TokenRegistry contract: %w", err)
	}
	log.Info("TokenRegistry contract bound", "address", cfg.L2TokenRegistryAddr.Hex())

	// Create price feeds with fallback support
	priceFeed, err := createFallbackPriceFeed(cfg)
	if err != nil {
		return nil, fmt.Errorf("failed to create price feed: %w", err)
	}

	// Collect all token mappings from configured feeds
	allTokenMappings := make(map[uint16]string)
	for _, feedType := range cfg.PriceFeedPriority {
		if mapping, exists := cfg.TokenMappings[feedType]; exists {
			for tokenID, symbol := range mapping {
				// Use first mapping found (highest priority)
				if _, alreadyMapped := allTokenMappings[tokenID]; !alreadyMapped {
					allTokenMappings[tokenID] = symbol
				}
			}
		}
	}

	// Create price updater
	priceUpdater := NewPriceUpdater(
		l2Client,
		registryContract,
		priceFeed,
		txManager,
		allTokenMappings,
		cfg.PriceUpdateInterval,
		cfg.PriceThreshold,
	)

	log.Info("Price updater configured",
		"price_feed_priority", cfg.PriceFeedPriority,
		"token_mappings", allTokenMappings,
		"interval", cfg.PriceUpdateInterval,
		"threshold", cfg.PriceThreshold)

	return priceUpdater, nil
}

// createFallbackPriceFeed creates price feed with fallback support
func createFallbackPriceFeed(cfg *config.Config) (client.PriceFeed, error) {
	if len(cfg.PriceFeedPriority) == 0 {
		return nil, fmt.Errorf("no price feeds configured in priority list")
	}

	var feeds []client.PriceFeed
	var feedNames []string

	for _, feedType := range cfg.PriceFeedPriority {
		feed, name, err := createSinglePriceFeed(feedType, cfg)
		if err != nil {
			log.Warn("Failed to create price feed, skipping",
				"feed_type", feedType,
				"error", err.Error())
			continue
		}
		feeds = append(feeds, feed)
		feedNames = append(feedNames, name)
	}

	if len(feeds) == 0 {
		return nil, fmt.Errorf("no valid price feeds could be created")
	}

	// Wrap even a single feed: FallbackPriceFeed is what enforces that a batch came
	// back complete and non-nil. Returning feeds[0] directly let a CEX feed's partial
	// or empty map through as a success, which the updater then recorded as a
	// successful cycle.
	if len(feeds) == 1 {
		log.Info("Single price feed configured (no fallback)", "feed", feedNames[0])
	} else {
		log.Info("Fallback price feed configured with multiple sources",
			"feeds", feedNames,
			"priority", "first to last")
	}

	return client.NewFallbackPriceFeed(feeds, feedNames), nil
}

// createSinglePriceFeed creates a single price feed instance
func createSinglePriceFeed(feedType config.PriceFeedType, cfg *config.Config) (client.PriceFeed, string, error) {
	switch feedType {
	case config.PriceFeedTypeChainlink:
		mapping, exists := cfg.TokenMappings[config.PriceFeedTypeChainlink]
		if !exists || len(mapping) == 0 {
			return nil, "", fmt.Errorf("chainlink price feed requires token mapping, please configure --token-mapping-chainlink")
		}
		feed, err := client.NewChainlinkPriceFeed(mapping, cfg.ChainlinkRPC, cfg.ChainlinkETHUSDFeed, cfg.ChainlinkMaxStaleness)
		if err != nil {
			return nil, "", err
		}
		log.Info("Chainlink price feed created",
			"type", "chainlink",
			"rpc", redactRPCForLog(cfg.ChainlinkRPC),
			"eth_usd_feed", cfg.ChainlinkETHUSDFeed.Hex(),
			"max_staleness", cfg.ChainlinkMaxStaleness,
			"mapping", mapping)
		return feed, "chainlink", nil

	case config.PriceFeedTypePyth:
		mapping, exists := cfg.TokenMappings[config.PriceFeedTypePyth]
		if !exists || len(mapping) == 0 {
			return nil, "", fmt.Errorf("pyth price feed requires token mapping, please configure --token-mapping-pyth")
		}
		feed, err := client.NewPythHermesPriceFeed(mapping, cfg.PythHermesBaseURL, cfg.PythAPIKey, cfg.PythETHUSDPriceID, cfg.PythMaxStaleness, cfg.PythMaxConfidenceBPS)
		if err != nil {
			return nil, "", err
		}
		log.Info("Pyth price feed created",
			"type", "pyth",
			"base_url", cfg.PythHermesBaseURL,
			"eth_usd_price_id", cfg.PythETHUSDPriceID,
			"max_staleness", cfg.PythMaxStaleness,
			"max_confidence_bps", cfg.PythMaxConfidenceBPS,
			"mapping", mapping)
		return feed, "pyth", nil

	case config.PriceFeedTypeResolved:
		mapping, exists := cfg.TokenMappings[config.PriceFeedTypeResolved]
		if !exists || len(mapping) == 0 {
			return nil, "", fmt.Errorf("resolved price feed requires token mapping, please configure --token-mapping-resolved")
		}
		auth := client.ResolvedGatewayAuth{
			AppID:     cfg.ResolvedPriceGatewayAppID,
			AccessKey: cfg.ResolvedPriceGatewayAccessKey,
			SecretKey: cfg.ResolvedPriceGatewaySecretKey,
		}
		feed, err := client.NewResolvedPriceFeed(mapping, cfg.ResolvedPriceAPIBaseURL, cfg.ResolvedPriceETHAsset, auth)
		if err != nil {
			return nil, "", err
		}
		log.Info("Resolved price feed created",
			"type", "resolved",
			"base_url", cfg.ResolvedPriceAPIBaseURL,
			"eth_asset", cfg.ResolvedPriceETHAsset,
			"gateway_auth", auth.Enabled(),
			"mapping", mapping)
		return feed, "resolved", nil

	case config.PriceFeedTypeBitget:
		mapping, exists := cfg.TokenMappings[config.PriceFeedTypeBitget]
		if !exists || len(mapping) == 0 {
			return nil, "", fmt.Errorf("bitget price feed requires token mapping, please configure --token-mapping-bitget")
		}
		feed := client.NewBitgetSDKPriceFeed(mapping, cfg.BitgetAPIBaseURL)
		log.Info("Bitget price feed created",
			"type", "bitget",
			"base_url", cfg.BitgetAPIBaseURL,
			"mapping", mapping)
		return feed, "bitget", nil

	case config.PriceFeedTypeBinance:
		mapping, exists := cfg.TokenMappings[config.PriceFeedTypeBinance]
		if !exists || len(mapping) == 0 {
			return nil, "", fmt.Errorf("binance price feed requires token mapping, please configure --token-mapping-binance")
		}
		feed := client.NewBinancePriceFeed(mapping, cfg.BinanceAPIBaseURL)
		log.Info("Binance price feed created",
			"type", "binance",
			"base_url", cfg.BinanceAPIBaseURL,
			"mapping", mapping)
		return feed, "binance", nil

	case config.PriceFeedTypeOKX:
		mapping, exists := cfg.TokenMappings[config.PriceFeedTypeOKX]
		if !exists || len(mapping) == 0 {
			return nil, "", fmt.Errorf("okx price feed requires token mapping, please configure --token-mapping-okx")
		}
		feed := client.NewOKXPriceFeed(mapping, cfg.OKXAPIBaseURL)
		log.Info("OKX price feed created",
			"type", "okx",
			"base_url", cfg.OKXAPIBaseURL,
			"mapping", mapping)
		return feed, "okx", nil

	default:
		return nil, "", fmt.Errorf("unsupported price feed type: %s", feedType)
	}
}

func redactRPCForLog(raw string) string {
	parsed, err := url.Parse(raw)
	if err != nil || parsed.Scheme == "" || parsed.Host == "" {
		return "<invalid_rpc_url>"
	}
	return fmt.Sprintf("%s://%s", parsed.Scheme, parsed.Host)
}

// CreateTxManager creates transaction manager
func CreateTxManager(l2Client *client.L2Client) *TxManager {
	return NewTxManager(l2Client)
}
