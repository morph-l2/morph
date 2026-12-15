package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"strconv"
	"syscall"
	"time"

	"github.com/morph-l2/go-ethereum/common/hexutil"
	"github.com/morph-l2/go-ethereum/ethclient"
	"github.com/prometheus/client_golang/prometheus/promhttp"
	"github.com/spf13/viper"
	tmconfig "github.com/tendermint/tendermint/config"
	tmlog "github.com/tendermint/tendermint/libs/log"
	"github.com/tendermint/tendermint/p2p"
	"github.com/urfave/cli"

	"morph-l2/bindings/bindings"
	node "morph-l2/node/core"
	"morph-l2/node/db"
	"morph-l2/node/derivation"
	"morph-l2/node/flags"
	"morph-l2/node/hotstuff"
	"morph-l2/node/sync"
	"morph-l2/node/types"
	"morph-l2/node/version"
)

func main() {
	app := cli.NewApp()
	app.Flags = flags.Flags
	app.Name = "morphnode"
	app.Action = L2NodeMain
	app.Commands = []cli.Command{
		versionCmd,
		keygenCmd,
	}
	err := app.Run(os.Args)
	if err != nil {
		fmt.Println("Application failed, message: ", err)
		os.Exit(1)
	}
}

// L2NodeMain initializes and runs the Morph node.
//
// A node takes one of three roles:
//   - validator: it has a key in the validator set, votes and produces blocks;
//   - observer: it follows the consensus over p2p without voting, applies
//     blocks once they are finalized, and checks them against the batches on L1;
//   - layer1 verifier (--derivation.verify-mode=layer1): it takes no part in
//     the consensus network and derives every block from L1.
func L2NodeMain(ctx *cli.Context) error {
	var (
		engine  *hotstuff.Engine
		p2pNode *hotstuff.P2P

		nodeConfig = node.DefaultConfig()
	)

	if ctx.GlobalBool(flags.MainnetFlag.Name) && ctx.GlobalBool(flags.HoodiFlag.Name) {
		return fmt.Errorf("--%s and --%s are mutually exclusive", flags.MainnetFlag.Name, flags.HoodiFlag.Name)
	}

	if err := nodeConfig.SetCliContext(ctx); err != nil {
		return err
	}
	logger := nodeConfig.Logger

	// Publish build/version metadata as morphnode_info{...} 1 (mirrors morph-reth's
	// reth_info{} gauge) on the default Prometheus registry.
	version.PrometheusMetrics("morphnode", Version, GitCommit, BuildTime).Register()

	home, err := homeDir(ctx)
	if err != nil {
		return err
	}

	// ========== Shared L1 client ==========
	// One ethclient.Dial per process — all L1-touching components (syncer,
	// derivation, rollup binding) share the same connection pool, retry
	// policy, and metrics surface.
	l1RPC := ctx.GlobalString(flags.L1NodeAddr.Name)
	if l1RPC == "" {
		return fmt.Errorf("%s is required", flags.L1NodeAddr.Name)
	}
	l1Client, err := ethclient.Dial(l1RPC)
	if err != nil {
		return fmt.Errorf("dial l1 node error: %v", err)
	}

	defer l1Client.Close()

	// ========== Shared store + syncer (used by both executor and derivation) ==========
	dbConfig := db.DefaultConfig()
	dbConfig.SetCliContext(ctx)
	store, err := db.NewStore(dbConfig, home)
	if err != nil {
		return err
	}
	syncConfig := sync.DefaultConfig()
	if err = syncConfig.SetCliContext(ctx); err != nil {
		return err
	}
	syncer, err := sync.NewSyncer(context.Background(), store, syncConfig, logger, l1Client)
	if err != nil {
		return fmt.Errorf("failed to create syncer, error: %v", err)
	}

	tmCfg, err := loadTmConfig(ctx, home)
	if err != nil {
		return err
	}
	if err := startMetricsServer(ctx, tmCfg, logger); err != nil {
		return err
	}

	// ========== Consensus ==========
	isValidator := false
	switch mode := ctx.GlobalString(flags.DerivationVerifyMode.Name); mode {
	case derivation.VerifyModeLayer1:
		logger.Info("layer1 verify mode: consensus not started")
	case derivation.VerifyModeLocal, "":
		key, err := loadValidatorKey(ctx, home)
		if err != nil {
			return fmt.Errorf("load validator key: %w", err)
		}
		executor, err := node.NewExecutor(nodeConfig, syncer)
		if err != nil {
			return err
		}
		engine, p2pNode, err = setupConsensus(ctx, home, tmCfg, key, executor, logger)
		if err != nil {
			return fmt.Errorf("failed to setup consensus: %w", err)
		}
		if isValidator = engine.IsValidator(); isValidator {
			// A validator fills its blocks with L1 messages and checks those
			// of other leaders against its own view of L1.
			syncer.Start()
			defer syncer.Stop()
			logger.Info("L1 syncer started", "reason", "validator")
		}
		if err = engine.Start(); err != nil {
			return fmt.Errorf("failed to start consensus: %w", err)
		}
		defer engine.Stop()
		if err = p2pNode.Start(); err != nil {
			return fmt.Errorf("failed to start p2p: %w", err)
		}
		defer func() {
			if err := p2pNode.Stop(); err != nil {
				logger.Error("failed to stop p2p", "err", err)
			}
		}()
	default:
		return fmt.Errorf("invalid --%s %q (must be local or layer1)", flags.DerivationVerifyMode.Name, mode)
	}

	// ========== Derivation ==========
	// Only nodes that do not vote check the chain against L1. A validator
	// executes every block before voting for it; letting derivation rewrite
	// its chain underneath the consensus would be redundant and unsafe.
	if !isValidator {
		derivationCfg := derivation.DefaultConfig()
		if err := derivationCfg.SetCliContext(ctx); err != nil {
			return fmt.Errorf("derivation set cli context error: %w", err)
		}
		rollup, err := bindings.NewRollup(derivationCfg.RollupContractAddress, l1Client)
		if err != nil {
			return fmt.Errorf("NewRollup error: %v", err)
		}
		// A nil *Engine in the interface would not compare equal to nil.
		var applier derivation.BlockApplier
		if engine != nil {
			applier = engine
		}
		dvNode, err := derivation.NewDerivationClient(context.Background(), derivationCfg, syncer, store, rollup, l1Client, applier, logger)
		if err != nil {
			return fmt.Errorf("new derivation client error: %v", err)
		}
		dvNode.Start()
		defer dvNode.Stop()
		defer syncer.Stop()
		logger.Info("derivation started")
	} else {
		logger.Info("derivation skipped: validator")
	}

	interruptChannel := make(chan os.Signal, 1)
	signal.Notify(interruptChannel, os.Interrupt, syscall.SIGTERM, syscall.SIGQUIT)
	defer signal.Stop(interruptChannel)
	<-interruptChannel

	return nil
}

// setupConsensus builds the HotStuff engine and the p2p service that
// connects it to the other nodes.
func setupConsensus(
	ctx *cli.Context,
	home string,
	tmCfg *tmconfig.Config,
	key *hotstuff.SecretKey,
	executor *node.Executor,
	logger tmlog.Logger,
) (*hotstuff.Engine, *hotstuff.P2P, error) {
	validatorsPath := ctx.GlobalString(flags.HotStuffValidators.Name)
	if validatorsPath == "" {
		validatorsPath = filepath.Join(home, "config", "validators.json")
	}
	validators, err := hotstuff.LoadValidators(validatorsPath)
	if err != nil {
		return nil, nil, fmt.Errorf("load validator set: %w", err)
	}

	cfg := hotstuff.DefaultConfig()
	cfg.BlockTime = ctx.GlobalDuration(flags.HotStuffBlockTime.Name)
	cfg.Timeout = ctx.GlobalDuration(flags.HotStuffTimeout.Name)
	if cfg.BlockTime < 0 || cfg.Timeout <= cfg.BlockTime {
		return nil, nil, fmt.Errorf("--%s must be nonnegative and --%s must exceed the block interval", flags.HotStuffBlockTime.Name, flags.HotStuffTimeout.Name)
	}

	engine, err := hotstuff.NewEngine(cfg, validators, key, executor, home, logger)
	if err != nil {
		return nil, nil, err
	}
	genesis, err := executor.GenesisHash()
	if err != nil {
		return nil, nil, err
	}
	nodeKey, err := p2p.LoadOrGenNodeKey(tmCfg.NodeKeyFile())
	if err != nil {
		return nil, nil, err
	}
	reactor := hotstuff.NewReactor(engine)
	// Nodes only peer within one chain: the network name carries its genesis hash.
	p2pNode, err := hotstuff.NewP2P(tmCfg, nodeKey, fmt.Sprintf("morph-hotstuff-%x", genesis[:8]), reactor, logger)
	if err != nil {
		return nil, nil, err
	}
	engine.SetNetwork(reactor)
	return engine, p2pNode, nil
}

// loadValidatorKey reads the node's validator key. Without --hotstuff.key
// the key is looked up in the home directory, and a missing file means the
// node is an observer; a key file named explicitly must exist.
func loadValidatorKey(ctx *cli.Context, home string) (*hotstuff.SecretKey, error) {
	path := ctx.GlobalString(flags.HotStuffKey.Name)
	explicit := path != ""
	if !explicit {
		path = filepath.Join(home, "config", "validator_key.json")
	}
	key, err := hotstuff.LoadKeyFile(path)
	if errors.Is(err, os.ErrNotExist) && !explicit {
		return nil, nil
	}
	return key, err
}

var keygenCmd = cli.Command{
	Name:  "hotstuff-keygen",
	Usage: "generate a validator key file and print its entry for the validator set file",
	Flags: []cli.Flag{
		cli.StringFlag{
			Name:  "output",
			Usage: "where to write the key file; an existing file is never overwritten",
			Value: "validator_key.json",
		},
	},
	Action: func(ctx *cli.Context) error {
		key, err := hotstuff.GenerateKey()
		if err != nil {
			return err
		}
		if err := hotstuff.WriteKeyFile(ctx.String("output"), key); err != nil {
			return err
		}
		entry, err := json.MarshalIndent(map[string]string{
			"pubkey": hexutil.Encode(key.PublicKey()),
		}, "", "  ")
		if err != nil {
			return err
		}
		fmt.Println(string(entry))
		return nil
	},
}

// loadTmConfig reads config.toml. The node uses its [p2p] section, its
// moniker and its [instrumentation] section; the rest is ignored.
func loadTmConfig(ctx *cli.Context, home string) (*tmconfig.Config, error) {
	configPath := ctx.GlobalString(flags.TendermintConfigPath.Name)
	if configPath == "" {
		configPath = filepath.Join(home, "config")
	}
	viper.AddConfigPath(configPath)
	viper.SetConfigName("config")
	if err := viper.ReadInConfig(); err != nil {
		return nil, err
	}
	tmCfg := tmconfig.DefaultConfig()
	if err := viper.Unmarshal(tmCfg); err != nil {
		return nil, err
	}
	tmCfg.SetRoot(home)
	if err := tmCfg.ValidateBasic(); err != nil {
		return nil, fmt.Errorf("error in config file: %w", err)
	}
	return tmCfg, nil
}

// startMetricsServer serves /metrics on the [instrumentation] address of
// config.toml. --metrics-server-enable overrides whether it runs and
// --metrics-port replaces the port while keeping the configured host.
func startMetricsServer(ctx *cli.Context, tmCfg *tmconfig.Config, logger tmlog.Logger) error {
	enabled := tmCfg.Instrumentation.Prometheus
	if ctx.GlobalIsSet(flags.MetricsServerEnable.Name) {
		enabled = ctx.GlobalBool(flags.MetricsServerEnable.Name)
	}
	if !enabled {
		return nil
	}
	addr := tmCfg.Instrumentation.PrometheusListenAddr
	if ctx.GlobalIsSet(flags.MetricsPort.Name) {
		port := ctx.GlobalUint64(flags.MetricsPort.Name)
		if port == 0 || port > 65535 {
			return fmt.Errorf("--%s must be in 1..65535, got %d", flags.MetricsPort.Name, port)
		}
		host, _, err := net.SplitHostPort(addr)
		if err != nil && addr != "" {
			return fmt.Errorf("invalid instrumentation.prometheus_listen_addr: %w", err)
		}
		addr = net.JoinHostPort(host, strconv.FormatUint(port, 10))
	}
	if addr == "" {
		logger.Info("metrics server disabled (instrumentation.prometheus_listen_addr is empty)")
		return nil
	}
	mux := http.NewServeMux()
	mux.Handle("/metrics", promhttp.Handler())
	srv := &http.Server{Addr: addr, Handler: mux, ReadHeaderTimeout: 10 * time.Second}
	go func() {
		if err := srv.ListenAndServe(); err != nil && err != http.ErrServerClosed {
			logger.Error("metrics server", "addr", addr, "err", err)
		}
	}()
	logger.Info("metrics server started", "addr", addr)
	return nil
}

func homeDir(ctx *cli.Context) (string, error) {
	home := ctx.GlobalString(flags.Home.Name)
	if home == "" {
		userHome, err := os.UserHomeDir()
		if err != nil {
			return "", err
		}
		home = filepath.Join(userHome, types.DefaultHomeDir)
	}
	return home, nil
}
