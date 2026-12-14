package main

import (
	"encoding/json"
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/M1chlCZ/bingo-bot/models"
	"github.com/M1chlCZ/bingo-bot/strategies/dualmom"
)

func loadSeriesFile(path string) ([]models.CandleStick, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	// Support both Binance compact array format [[ms,o,h,l,c,v,qv], ...] and repo CandleStick JSON objects.
	var arr [][]float64
	if err := json.Unmarshal(raw, &arr); err == nil && len(arr) > 0 && len(arr[0]) >= 6 {
		out := make([]models.CandleStick, 0, len(arr))
		for _, r := range arr {
			out = append(out, models.CandleStick{
				Timestamp: time.UnixMilli(int64(r[0])).UTC(),
				Open:      r[1],
				High:      r[2],
				Low:       r[3],
				Close:     r[4],
				Volume:    r[5],
			})
		}
		return out, nil
	}
	var objs []models.CandleStick
	if err := json.Unmarshal(raw, &objs); err != nil {
		return nil, fmt.Errorf("parse %s: %w", path, err)
	}
	return objs, nil
}

func main() {
	dataDir := flag.String("data-dir", "data", "Directory containing <SYMBOL>_<INTERVAL>.json files")
	quote := flag.String("quote", "USDC", "Quote asset suffix in data files (USDC or USDT)")
	interval := flag.String("interval", "4h", "Candle interval (4h)")
	startStr := flag.String("start", "2022-01-01", "Evaluation start date YYYY-MM-DD")
	endStr := flag.String("end", "", "Optional evaluation end date YYYY-MM-DD")
	initialCash := flag.Float64("balance", 500.0, "Initial balance in quote currency")
	feeRate := flag.Float64("fee", 0.001, "Per-side fee rate (0.001 = 0.10%)")
	slipBps := flag.Float64("slip-bps", 5.0, "Per-side slippage in bps")
	targetVol := flag.Float64("target-vol", 0.35, "Annualized volatility target (0.25-0.40)")
	rebalBars := flag.Int("rebal-bars", 30, "Rebalance cadence in bars (30 = 5 days on 4h)")
	flag.Parse()

	cfg := dualmom.DefaultConfig()
	cfg.Interval = *interval
	cfg.QuoteAsset = strings.ToUpper(*quote)
	cfg.BenchmarkSymbol = "BTC" + cfg.QuoteAsset
	cfg.TargetAnnVol = *targetVol
	cfg.RebalanceEveryBars = *rebalBars

	universe := make([]string, 0, len(cfg.Universe))
	for _, s := range cfg.Universe {
		base := strings.TrimSuffix(s, "USDC")
		universe = append(universe, base+cfg.QuoteAsset)
	}
	cfg.Universe = universe

	candles := make(map[string][]models.CandleStick, len(universe))
	for _, sym := range universe {
		p := filepath.Join(*dataDir, fmt.Sprintf("%s_%s.json", sym, cfg.Interval))
		bars, err := loadSeriesFile(p)
		if err != nil {
			continue
		}
		candles[sym] = bars
	}

	startT, err := time.Parse("2006-01-02", *startStr)
	if err != nil {
		fmt.Fprintf(os.Stderr, "invalid -start: %v\n", err)
		os.Exit(1)
	}
	var endT time.Time
	if strings.TrimSpace(*endStr) != "" {
		endT, err = time.Parse("2006-01-02", *endStr)
		if err != nil {
			fmt.Fprintf(os.Stderr, "invalid -end: %v\n", err)
			os.Exit(1)
		}
	}

	opts := dualmom.BacktestOptions{
		InitialCash: *initialCash,
		FeeRate:     *feeRate,
		SlippageBps: *slipBps,
		StartTime:   startT.UTC(),
		EndTime:     endT.UTC(),
	}

	rep, err := dualmom.RunZeroLookaheadBacktest(cfg, candles, opts)
	if err != nil {
		fmt.Fprintf(os.Stderr, "backtest failed: %v\n", err)
		os.Exit(1)
	}

	fmt.Printf("DualMom Zero-Lookahead Go Backtest (%d loaded symbols | %s | TargetVol=%.0f%% | Fee=%.3f%% + %.1fbps slip)\n",
		len(candles), cfg.Interval, cfg.TargetAnnVol*100, opts.FeeRate*100, opts.SlippageBps)
	fmt.Printf("  Start: $%.2f -> End: $%.2f | Total: %+.1f%% | CAGR: %+.1f%% | MaxDD: %.1f%% | Sharpe: %.2f | Calmar: %.2f\n",
		rep.StartBalance, rep.EndBalance, rep.TotalRetPct, rep.CAGRPct, rep.MaxDDPct, rep.Sharpe, rep.Calmar)
	fmt.Printf("  Trades: %d | WinRate: %.1f%% | PF: %.2f | AvgWin: %+.2f%% | AvgLoss: %+.2f%% | Fees: $%.2f | Invested: %.1f%%\n",
		rep.Trades, rep.WinRatePct, rep.ProfitFactor, rep.AvgWinPct, rep.AvgLossPct, rep.TotalFees, rep.InvestedPct)

	years := make([]int, 0, len(rep.YearlyRetPct))
	for y := range rep.YearlyRetPct {
		years = append(years, y)
	}
	sort.Ints(years)
	parts := make([]string, 0, len(years))
	for _, y := range years {
		parts = append(parts, fmt.Sprintf("%d: %+.1f%%", y, rep.YearlyRetPct[y]))
	}
	fmt.Printf("  Yearly: %s\n", strings.Join(parts, " | "))
}
