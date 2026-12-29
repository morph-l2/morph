package tx_summitter

import (
	"context"
	"fmt"
	"io"
	"math/big"
	"net/http"
	"os"
	"os/signal"
	"strings"
	"time"

	"morph-l2/bindings/bindings"
	"morph-l2/tx-submitter/db"
	"morph-l2/tx-submitter/iface"
	"morph-l2/tx-submitter/l1checker"
	"morph-l2/tx-submitter/localpool"
	"morph-l2/tx-submitter/metrics"
	"morph-l2/tx-submitter/services"
	"morph-l2/tx-submitter/types"
	"morph-l2/tx-submitter/utils"

	"github.com/morph-l2/externalsign"
	"github.com/morph-l2/go-ethereum/common"
	ethtypes "github.com/morph-l2/go-ethereum/core/types"
	"github.com/morph-l2/go-ethereum/crypto"
	"github.com/morph-l2/go-ethereum/ethclient"
	"github.com/morph-l2/go-ethereum/log"
	"github.com/morph-l2/go-ethereum/rpc"
	"github.com/urfave/cli"
	"gopkg.in/natefinch/lumberjack.v2"
)

// rpcHTTPTimeout bounds every L1/L2 HTTP RPC request, so a node that accepts
// the connection but never answers fails the call (letting L1Clients fail
// over) instead of blocking the caller forever.
const rpcHTTPTimeout = 60 * time.Second

// dialRPC dials an RPC endpoint; HTTP endpoints get a bounded http.Client.
func dialRPC(ctx context.Context, url string) (*ethclient.Client, error) {
	c, err := rpc.DialOptions(ctx, url, rpc.WithHTTPClient(&http.Client{Timeout: rpcHTTPTimeout}))
	if err != nil {
		return nil, err
	}
	return ethclient.NewClient(c), nil
}

// Main is the entrypoint into the batch submitter service. This method returns
// a closure that executes the service and blocks until the service exits. The
// use of a closure allows the parameters bound to the top-level main package,
// e.g. GitVersion, to be captured and used once the function is executed.
func Main() func(ctx *cli.Context) error {
	return func(cliCtx *cli.Context) error {

		cfg, err := utils.NewConfig(cliCtx)
		if err != nil {
			return err
		}

		// log start info
		log.Info("starting tx submitter",
			"l1_rpcs", cfg.L1EthRpcs,
			"l2_rpcs", cfg.L2EthRpcs,
			"rollup_addr", cfg.RollupAddress,
			"submitter_addr", cfg.SubmitterAddress,
			"batch_block_interval", cfg.BatchBlockInterval,
			"batch_timeout", cfg.BatchTimeout,
			"max_l1_messages_per_batch", cfg.MaxL1MessagesPerBatch,
			"fee_limit", cfg.TxFeeLimit,
			"finalize_enable", cfg.Finalize,
			"rollup_interval", cfg.RollupInterval.String(),
			"finalize_interval", cfg.FinalizeInterval.String(),
			"tx_process_interval", cfg.TxProcessInterval.String(),
			"rollup_tx_gas_base", cfg.RollupTxGasBase,
			"rollup_tx_gas_per_msg", cfg.RollupTxGasPerL1Msg,
			"journal_path", cfg.JournalFilePath,
			"finalize_journal_path", cfg.FinalizeJournalFilePath,
			"gas_rough_estimate", cfg.RoughEstimateGas,
			"gas_limit_buffer", cfg.GasLimitBuffer,
			"rough_estimate_gas", cfg.RoughEstimateGas,
			"rough_estimate_base_gas", cfg.RollupTxGasBase,
			"rough_estimate_per_l1_msg", cfg.RollupTxGasPerL1Msg,
			"log_level", cfg.LogLevel,
			"leveldb_pathname", cfg.LeveldbPathName,
			"l1_stop_in_blocks", cfg.BlockNotIncreasedThreshold,
			"min_tip", cfg.MinTip,
			"max_tip", cfg.MaxTip,
			"max_base", cfg.MaxBaseFee,
			"tip_bump", cfg.TipFeeBump,
			"seal_batch", cfg.SealBatch,
		)

		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()

		// Set up our logging. If Sentry is enabled, we will use our custom log
		// handler that logs to stdout and forwards any error messages to Sentry
		// for collection. Otherwise, logs will only be posted to stdout.
		output := io.Writer(os.Stdout)
		if cfg.LogFilename != "" {
			f, err := os.OpenFile(cfg.LogFilename, os.O_CREATE|os.O_RDWR, os.FileMode(0600))
			if err != nil {
				return fmt.Errorf("wrong log.filename set: %d", err)
			}
			_ = f.Close()

			if cfg.LogFileMaxSize < 1 {
				return fmt.Errorf("wrong log.maxsize set: %d", cfg.LogFileMaxSize)
			}

			if cfg.LogFileMaxAge < 1 {
				return fmt.Errorf("wrong log.maxage set: %d", cfg.LogFileMaxAge)
			}
			logFile := &lumberjack.Logger{
				Filename: cfg.LogFilename,
				MaxSize:  cfg.LogFileMaxSize, // megabytes
				MaxAge:   cfg.LogFileMaxAge,  // days
				Compress: cfg.LogCompress,
			}
			output = io.MultiWriter(output, logFile)
		}
		logHandler := log.StreamHandler(output, log.TerminalFormat(false))
		logLevel, err := log.LvlFromString(cfg.LogLevel)
		if err != nil {
			return err
		}
		log.Root().SetHandler(log.LvlFilterHandler(logLevel, logHandler))
		if !cfg.SealBatch && cfg.MaxL1MessagesPerBatch > 0 {
			log.Warn("max_l1_messages_per_batch is ignored when seal_batch is disabled",
				"max_l1_messages_per_batch", cfg.MaxL1MessagesPerBatch)
		}

		// Connect to L1 and L2 providers. Perform these last since they are the
		// most expensive.
		var l1List []iface.L1Client
		var l1Names []string
		var chainID *big.Int
		for _, url := range cfg.L1EthRpcs {
			c, err := dialRPC(ctx, url)
			if err != nil {
				log.Warn("failed to connect to L1 provider", "url", url, "err", err)
				continue
			}
			id, err := c.ChainID(ctx)
			if err != nil {
				log.Warn("failed to get chain id from L1 provider", "url", url, "err", err)
				continue
			}
			if chainID == nil {
				chainID = id
			} else if chainID.Cmp(id) != 0 {
				return fmt.Errorf("l1 rpc %s chain id %s mismatches %s", url, id, chainID)
			}
			l1List = append(l1List, c)
			l1Names = append(l1Names, url)
		}
		if len(l1List) == 0 {
			return fmt.Errorf("cannot connect to any l1 rpc")
		}
		l1Client, err := iface.NewL1Clients(l1List)
		if err != nil {
			return err
		}
		l1Client.Names = l1Names

		// l2 rpcs
		var l2Clients []iface.L2Client
		for _, url := range cfg.L2EthRpcs {

			l2Client, err := dialRPC(ctx, url)
			if err != nil {
				log.Warn("failed to connect to L2 provider", "url", url)
				continue
			}
			l2Clients = append(l2Clients, l2Client)
		}
		if len(l2Clients) == 0 {
			return fmt.Errorf("cannot connect to any l2 rpc")
		}

		rollupAddr := common.HexToAddress(cfg.RollupAddress)
		l1Rollup, err := bindings.NewRollup(rollupAddr, l1Client)
		if err != nil {
			return fmt.Errorf("failed to connect to rollup contract: %w", err)
		}
		m := metrics.NewMetrics()
		rollupAbi, err := bindings.RollupMetaData.GetAbi()
		if err != nil {
			return fmt.Errorf("failed to get rollup abi: %w", err)
		}

		// Submitter membership is the only submission eligibility source.
		submitter, err := bindings.NewSubmitter(common.HexToAddress(cfg.SubmitterAddress), l1Client)
		if err != nil {
			return fmt.Errorf("failed to connect to Submitter contract: %w", err)
		}

		rollupAcc, finalizeAcc, err := buildAccounts(cfg, chainID)
		if err != nil {
			return err
		}

		ldb, err := db.New(cfg.LeveldbPathName)
		if err != nil {
			return fmt.Errorf("failed to connect leveldb: %w", err)
		}

		// block monitor
		bm := l1checker.NewBlockMonitor(cfg.BlockNotIncreasedThreshold, l1Client)

		l2Caller, err := types.NewL2Caller(l2Clients)
		if err != nil {
			return err
		}
		// new rollup service
		sr := services.NewRollup(
			ctx,
			m,
			nil,
			l1Client,
			l2Clients,
			l1Rollup,
			submitter,
			chainID,
			rollupAcc,
			finalizeAcc,
			rollupAddr,
			rollupAbi,
			cfg,
			ldb,
			bm,
			l2Caller,
		)

		// metrics
		{
			if cfg.MetricsServerEnable {
				go func() {
					_, err := m.Serve(cfg.MetricsHostname, cfg.MetricsPort)
					if err != nil {
						log.Error("metrics server failed to start", "err", err)
					}
				}()
			}
			log.Info("metrics server enabled", "host", cfg.MetricsHostname, "port", cfg.MetricsPort)
		}

		log.Info("external sign info",
			"external_sign", cfg.ExternalSign,
			"appid", cfg.ExternalSignAppid,
			"addr", cfg.ExternalSignAddress,
			"finalize_addr", cfg.ExternalSignFinalizeAddress,
			"chain", cfg.ExternalSignChain,
			"url", cfg.ExternalSignUrl,
		)

		err = sr.Start()
		for err != nil {
			log.Error("rollup service start failed", "error", err)
			time.Sleep(time.Second * 5)
			err = sr.Start()
		}

		// Catch CTRL-C to ensure a graceful shutdown.
		interrupt := make(chan os.Signal, 1)
		signal.Notify(interrupt, os.Interrupt)

		// Wait until the interrupt signal is received from an OS signal.
		<-interrupt

		return nil
	}
}

// buildAccounts builds the rollup and finalize accounts. The rollup account
// keeps using L1_PRIVATE_KEY / EXTERNAL_SIGN_ADDRESS. If no finalize credential
// is configured, finalize falls back to the very same Account instance as
// rollup (single-account compatibility mode: shared nonce, pool and journal).
func buildAccounts(cfg utils.Config, chainID *big.Int) (rollupAcc, finalizeAcc *services.Account, err error) {
	signer := ethtypes.LatestSignerForChainID(chainID)
	rollupJournal := localpool.New(cfg.JournalFilePath)

	if cfg.ExternalSign {
		rsaPriv, err := externalsign.ParseRsaPrivateKey(cfg.ExternalSignRsaPriv)
		if err != nil {
			return nil, nil, fmt.Errorf("failed to parse rsa private key: %w", err)
		}
		esCfg := services.ExternalSignConfig{
			Appid:   cfg.ExternalSignAppid,
			RsaPriv: rsaPriv,
			Chain:   cfg.ExternalSignChain,
			Url:     cfg.ExternalSignUrl,
		}
		rollupAddr := common.HexToAddress(cfg.ExternalSignAddress)
		rollupAcc = services.NewExternalAccount("rollup", rollupAddr, esCfg, signer, rollupJournal)
		if cfg.ExternalSignFinalizeAddress == "" {
			log.Warn("finalize account not configured, running in single-account compatibility mode")
			return rollupAcc, rollupAcc, nil
		}
		finalizeAddr := common.HexToAddress(cfg.ExternalSignFinalizeAddress)
		if err := checkSplit(finalizeAddr == rollupAddr, cfg); err != nil {
			return nil, nil, err
		}
		finalizeAcc = services.NewExternalAccount("finalize", finalizeAddr, esCfg, signer, localpool.New(cfg.FinalizeJournalFilePath))
		return rollupAcc, finalizeAcc, nil
	}

	privKey, err := crypto.HexToECDSA(strings.TrimPrefix(cfg.PrivateKey, "0x"))
	if err != nil {
		return nil, nil, fmt.Errorf("parse privkey err:%w", err)
	}
	rollupAcc = services.NewLocalAccount("rollup", privKey, signer, rollupJournal)
	if cfg.FinalizePrivateKey == "" {
		log.Warn("finalize account not configured, running in single-account compatibility mode")
		return rollupAcc, rollupAcc, nil
	}
	finalizeKey, err := crypto.HexToECDSA(strings.TrimPrefix(cfg.FinalizePrivateKey, "0x"))
	if err != nil {
		return nil, nil, fmt.Errorf("parse finalize privkey err:%w", err)
	}
	same := crypto.PubkeyToAddress(finalizeKey.PublicKey) == crypto.PubkeyToAddress(privKey.PublicKey)
	if err := checkSplit(same, cfg); err != nil {
		return nil, nil, err
	}
	finalizeAcc = services.NewLocalAccount("finalize", finalizeKey, signer, localpool.New(cfg.FinalizeJournalFilePath))
	return rollupAcc, finalizeAcc, nil
}

// checkSplit validates a split-account configuration: the two accounts must
// differ, and must not share a journal file (nonce recovery would cross over).
func checkSplit(sameAddress bool, cfg utils.Config) error {
	if sameAddress {
		return fmt.Errorf("finalize account must differ from rollup account; unset the finalize credential to use single-account mode")
	}
	if cfg.FinalizeJournalFilePath == "" || cfg.FinalizeJournalFilePath == cfg.JournalFilePath {
		return fmt.Errorf("finalize journal file path must be set and differ from journal file path (%q)", cfg.JournalFilePath)
	}
	return nil
}
