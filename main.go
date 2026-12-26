package main

import (
	"flag"
	"log"
	"os"
	"os/signal"
	"strconv"
	"strings"
	"syscall"

	"github.com/M1chlCZ/bingo-bot/audit"
	"github.com/M1chlCZ/bingo-bot/bot"
	"github.com/M1chlCZ/bingo-bot/client"
	"github.com/M1chlCZ/bingo-bot/cmd"
	"github.com/M1chlCZ/bingo-bot/config"
	sqlite "github.com/M1chlCZ/bingo-bot/db"
	"github.com/M1chlCZ/bingo-bot/errors"
	"github.com/M1chlCZ/bingo-bot/interfaces"
	"github.com/M1chlCZ/bingo-bot/logger"
	"github.com/M1chlCZ/bingo-bot/metrics"
	"github.com/M1chlCZ/bingo-bot/sentiment/assetfeed"
	"github.com/M1chlCZ/bingo-bot/strategies/dualmom"
	"github.com/M1chlCZ/bingo-bot/validation"
	"github.com/joho/godotenv"
)

func envFloatOrDefault(key string, fallback float64) float64 {
	raw := strings.TrimSpace(os.Getenv(key))
	if raw == "" {
		return fallback
	}
	v, err := strconv.ParseFloat(raw, 64)
	if err != nil {
		return fallback
	}
	return v
}

// assetFeedEnabled gives the value of -assetfeed. A typed flag wins; otherwise ASSETFEED_ENABLED is read again,
// because .env is loaded after the flags are parsed.
func assetFeedEnabled(flags *flag.FlagSet, value bool) bool {
	typed := false
	flags.Visit(func(f *flag.Flag) { typed = typed || f.Name == "assetfeed" })
	if typed {
		return value
	}
	return logger.EnvOrDefaultBool(assetfeed.EnvAssetFeedEnabled, value)
}

// assetFeedGate returns the optional AssetFeed mood gate for dualmom, or nil when it is switched off. Any problem with
// the setup is a warning and the bot runs without the gate.
func assetFeedGate(enabled bool) interfaces.SentimentGate {
	settings := assetfeed.AssetFeedSettingsFromEnv(os.Getenv)
	settings.Enabled = enabled
	provider, err := settings.NewProvider()
	if err != nil {
		logger.Warnf("[ASSETFEED] %v; running without the sentiment gate", err)
		return nil
	}
	if provider == nil {
		return nil
	}
	logger.Infof("[ASSETFEED] sentiment gate on: new entries can be vetoed on a mentions spike with a sour mood")
	return assetfeed.NewAssetFeedGate(provider)
}

func main() {

	if cmd.HandleBacktestCommands(os.Args) {
		return
	}

	modeFlag := flag.String("mode", logger.EnvOrDefault("BOT_MODE", "dualmom"), "Trading engine mode: dualmom (all-regime 4h vol-targeted rotation) or legacy (compound)")
	dryRunFlag := flag.Bool("dry-run", logger.EnvOrDefaultBool("DRY_RUN", false), "Dry-run paper trading mode for dualmom (simulates orders & PnL without touching Binance)")
	dryRunBalFlag := flag.Float64("dry-run-balance", envFloatOrDefault("DRY_RUN_BALANCE", 500.0), "Virtual starting USDC balance for dry-run paper trading")
	targetVolFlag := flag.Float64("target-vol", envFloatOrDefault("DUALMOM_TARGET_VOL", 0.35), "Annualized portfolio volatility target for dualmom (0.25-0.40)")
	assetFeedFlag := flag.Bool("assetfeed", logger.EnvOrDefaultBool(assetfeed.EnvAssetFeedEnabled, false), "Use AssetFeed daily mentions and mood to veto new dualmom entries (env ASSETFEED_ENABLED; key in ASSETFEED_API_KEY)")
	statePathFlag := flag.String("state-path", logger.EnvOrDefault("DUALMOM_STATE_PATH", ""), "Optional path to dualmom state JSON")
	logFlag := flag.String("log", logger.EnvOrDefault("LOG_LEVEL", "info"), "Log level")
	colorFlag := flag.Bool("color", logger.EnvOrDefaultBool("COLOR_ENABLED", true), "Enable color?")
	flag.Parse()

	if err := validation.ValidateLogLevel(*logFlag); err != nil {
		errors.LogFatal(err, "Invalid log level")
	}

	logger.InitLogger(logFlag, colorFlag)

	if err := audit.InitAuditLogger(); err != nil {
		errors.LogFatal(err, "Failed to initialize audit logger")
	}

	err := godotenv.Load()
	if err != nil {
		logger.Warnf("No .env file loaded (using environment variables): %v", err)
	}

	apiKey := os.Getenv("BINANCE_API_KEY")
	apiSecret := os.Getenv("BINANCE_API_SECRET")

	if err := validation.ValidateAPIKey(apiKey); err != nil {
		errors.LogFatal(err, "Invalid BINANCE_API_KEY")
	}
	if err := validation.ValidateAPISecret(apiSecret); err != nil {
		errors.LogFatal(err, "Invalid BINANCE_API_SECRET")
	}

	err = sqlite.InitDB()
	if err != nil {
		errors.LogFatal(err, "Failed to initialize database")
	}
	err = sqlite.SQLiteDB.RenameAllSymbolsUSDTtoUSDC()
	if err != nil {
		errors.LogFatal(err, "Failed to rename symbols in database")
	}

	err = client.InitSecureCredentials(
		os.Getenv("BINANCE_API_KEY"),
		os.Getenv("BINANCE_API_SECRET"),
	)
	if err != nil {
		errors.LogFatal(err, "Failed to initialize secure credentials")
	}

	cl, err := client.NewSecureBinanceClient()

	if err != nil {
		errors.LogFatal(err, "Failed to create Binance client")
	}

	if strings.EqualFold(strings.TrimSpace(*modeFlag), "dualmom") {
		dmCfg := dualmom.DefaultConfig()
		dmCfg.DryRun = *dryRunFlag
		dmCfg.SentimentGate = assetFeedGate(assetFeedEnabled(flag.CommandLine, *assetFeedFlag))
		if *dryRunBalFlag > 0 {
			dmCfg.DryRunBalance = *dryRunBalFlag
		}
		if *targetVolFlag > 0.05 && *targetVolFlag <= 1.0 {
			dmCfg.TargetAnnVol = *targetVolFlag
		}
		pmBot := bot.NewPortfolioMomentumBot(cl, dmCfg, *statePathFlag)
		go metrics.MonitorPerformance(cl)
		go pmBot.Start()
		logger.Infof("/// Starting All-Regime Dual Momentum spot bot (dryRun=%t paperStart=%.2f targetVol=%.0f%%) ///", dmCfg.DryRun, dmCfg.DryRunBalance, dmCfg.TargetAnnVol*100)

		stop := make(chan os.Signal, 1)
		signal.Notify(stop, os.Interrupt, syscall.SIGTERM)
		<-stop

		pmBot.Stop()
		log.Println("Dual Momentum trading bot stopped")
		return
	}

	conf := config.DefaultMultiTradingConfig()

	bt := bot.NewMultiPairTradingBot(cl, &conf)

	go metrics.MonitorPerformance(cl)

	go bt.StartTrading()
	logger.Infof("/// Starting trading bot ///")

	stop := make(chan os.Signal, 1)
	signal.Notify(stop, os.Interrupt, syscall.SIGTERM)
	<-stop

	bt.Stop()
	log.Println("Trading bot stopped")
}
