package bot

import (
	"math"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/M1chlCZ/bingo-bot/models"
	"github.com/M1chlCZ/bingo-bot/strategies/dualmom"
	"github.com/adshao/go-binance/v2"
)

type fakeDualMomExchange struct {
	candles  map[string][]models.CandleStick
	balances map[string]float64
	prices   map[string]float64
	orders   []string
	nextID   int64
}

func (f *fakeDualMomExchange) AddTradingPair(models.TradingPair) error { return nil }
func (f *fakeDualMomExchange) GetCurrentPrice(symbol string) (float64, error) {
	return f.prices[symbol], nil
}
func (f *fakeDualMomExchange) FetchCandles(symbol, _ string, _ int, _ bool) ([]models.CandleStick, error) {
	return f.candles[symbol], nil
}
func (f *fakeDualMomExchange) GetBalance(asset string) (float64, error) {
	return f.balances[asset], nil
}
func (f *fakeDualMomExchange) CreateOrder(_, _, _, _ string) (float64, error) { return 0, nil }
func (f *fakeDualMomExchange) CreateMarketOrder(symbol, side, quantity string) (int64, float64, error) {
	qty, _ := strconv.ParseFloat(quantity, 64)
	px := f.prices[symbol]
	base := strings.TrimSuffix(symbol, "USDC")
	if side == "BUY" {
		f.balances["USDC"] -= qty * px
		f.balances[base] += qty
	} else {
		f.balances[base] -= qty
		f.balances["USDC"] += qty * px
	}
	f.nextID++
	f.orders = append(f.orders, side+":"+symbol)
	return f.nextID, px, nil
}
func (f *fakeDualMomExchange) CreateLimitOrder(_, _, _, _ string) (int64, float64, float64, error) {
	return 0, 0, 0, nil
}
func (f *fakeDualMomExchange) IsTickerTooNew(string) (bool, error) { return false, nil }
func (f *fakeDualMomExchange) GetTradingPairs() map[string]*models.TradingPair {
	return nil
}
func (f *fakeDualMomExchange) FetchMarkets([]string, []string, []models.TradingPair) ([]models.TradingPair, error) {
	return nil, nil
}
func (f *fakeDualMomExchange) FetchActiveTrades(string) ([]*binance.TradeV3, error) { return nil, nil }
func (f *fakeDualMomExchange) FetchHistoricalCandles(string, string, time.Time, time.Time, int) ([]models.CandleStick, error) {
	return nil, nil
}

func makeTrendSeries(start time.Time, count int, step time.Duration, startPrice, growth float64) []models.CandleStick {
	out := make([]models.CandleStick, count)
	p := startPrice
	for i := 0; i < count; i++ {
		osc := 1.0 + 0.004*math.Sin(float64(i)*0.7)
		cl := p * (1.0 + growth) * osc
		out[i] = models.CandleStick{
			Timestamp: start.Add(time.Duration(i) * step),
			Open:      p,
			High:      math.Max(p, cl) * 1.002,
			Low:       math.Min(p, cl) * 0.998,
			Close:     cl,
			Volume:    5000,
		}
		p = cl
	}
	return out
}

func TestPortfolioMomentumBot_BuyRebalanceAndEmergencyExit(t *testing.T) {
	t0 := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	step := 4 * time.Hour

	btcBull := makeTrendSeries(t0, 260, step, 50000, 0.0012)
	solBull := makeTrendSeries(t0, 260, step, 100, 0.0025)
	ethBull := makeTrendSeries(t0, 260, step, 2500, 0.0018)
	bnbBull := makeTrendSeries(t0, 260, step, 500, 0.0020)

	ex := &fakeDualMomExchange{
		candles: map[string][]models.CandleStick{
			"BTCUSDC": btcBull,
			"SOLUSDC": solBull,
			"ETHUSDC": ethBull,
			"BNBUSDC": bnbBull,
		},
		balances: map[string]float64{
			"USDC": 500.0,
			"BNB":  0.02, // Fee reserve that must NEVER be sold!
		},
		prices: map[string]float64{
			"BTCUSDC": btcBull[len(btcBull)-1].Close,
			"SOLUSDC": solBull[len(solBull)-1].Close,
			"ETHUSDC": ethBull[len(ethBull)-1].Close,
			"BNBUSDC": bnbBull[len(bnbBull)-1].Close,
		},
	}

	cfg := dualmom.DefaultConfig()
	cfg.Universe = []string{"BTCUSDC", "SOLUSDC", "ETHUSDC", "BNBUSDC"}
	cfg.BTCEmaFast = 40
	cfg.BTCEmaSlow = 120
	cfg.CoinEmaLen = 60
	cfg.VolLookbackBars = 30
	cfg.LookbackBars = []int{10, 20, 40}
	cfg.TopK = 2
	cfg.KeepBuffer = 1
	cfg.RebalanceEveryBars = 10
	cfg.TargetAnnVol = 0.35

	statePath := filepath.Join(t.TempDir(), "state.json")
	pmBot := NewPortfolioMomentumBot(ex, cfg, statePath)

	evalTime := t0.Add(time.Duration(261) * step)
	if err := pmBot.EvaluateOnce(evalTime); err != nil {
		t.Fatalf("EvaluateOnce bull failed: %v", err)
	}

	st := pmBot.SnapshotState()
	if len(st.Positions) != 2 {
		t.Fatalf("expected 2 managed positions in bull market, got %d (%+v)", len(st.Positions), st.Positions)
	}
	if _, hasSol := st.Positions["SOLUSDC"]; !hasSol {
		t.Fatalf("expected SOLUSDC (top leader) to be bought, got %+v", st.Positions)
	}

	// Re-running on same bar must be a no-op (zero extra orders).
	ordersAfterBull := len(ex.orders)
	if err := pmBot.EvaluateOnce(evalTime.Add(5 * time.Minute)); err != nil {
		t.Fatalf("EvaluateOnce duplicate bar failed: %v", err)
	}
	if len(ex.orders) != ordersAfterBull {
		t.Fatalf("expected zero duplicate orders on same bar, got %d -> %d", ordersAfterBull, len(ex.orders))
	}

	// Now BTC crashes chaotically into bear regime -> immediate risk-off liquidation to 100% USDC, preserving 0.02 BNB reserve!
	btcBear := makeTrendSeries(t0, 265, step, 90000, -0.0020)
	for i := len(btcBear) - 6; i < len(btcBear); i++ {
		prev := btcBear[i-1].Close
		cl := prev * 0.98
		btcBear[i].Open = prev
		btcBear[i].Close = cl
		btcBear[i].High = prev * 1.02
		btcBear[i].Low = cl * 0.97
	}
	ex.candles["BTCUSDC"] = btcBear
	ex.prices["BTCUSDC"] = btcBear[len(btcBear)-1].Close

	if err := pmBot.EvaluateOnce(t0.Add(time.Duration(266) * step)); err != nil {
		t.Fatalf("EvaluateOnce bear failed: %v", err)
	}
	stBear := pmBot.SnapshotState()
	if len(stBear.Positions) != 0 {
		t.Fatalf("expected 0 positions after BTC risk-off, got %+v", stBear.Positions)
	}
	if ex.balances["BNB"] < 0.0199 {
		t.Fatalf("expected 0.02 BNB fee reserve to stay untouched, got %.6f", ex.balances["BNB"])
	}
	if ex.balances["USDC"] < 490.0 {
		t.Fatalf("expected ~500 USDC back after risk-off exit, got %.2f", ex.balances["USDC"])
	}
}

func TestPortfolioMomentumBot_DryRunZeroOrdersAndRestartPersistence(t *testing.T) {
	t0 := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	step := 4 * time.Hour

	btcBull := makeTrendSeries(t0, 260, step, 50000, 0.0012)
	solBull := makeTrendSeries(t0, 260, step, 100, 0.0025)
	ethBull := makeTrendSeries(t0, 260, step, 2500, 0.0018)

	ex := &fakeDualMomExchange{
		candles: map[string][]models.CandleStick{
			"BTCUSDC": btcBull,
			"SOLUSDC": solBull,
			"ETHUSDC": ethBull,
		},
		balances: map[string]float64{"USDC": 0.92}, // Even with tiny real wallet, DryRun uses virtual DryRunBalance=500!
		prices: map[string]float64{
			"BTCUSDC": btcBull[len(btcBull)-1].Close,
			"SOLUSDC": solBull[len(solBull)-1].Close,
			"ETHUSDC": ethBull[len(ethBull)-1].Close,
		},
	}

	cfg := dualmom.DefaultConfig()
	cfg.Universe = []string{"BTCUSDC", "SOLUSDC", "ETHUSDC"}
	cfg.BTCEmaFast = 40
	cfg.BTCEmaSlow = 120
	cfg.CoinEmaLen = 60
	cfg.VolLookbackBars = 30
	cfg.LookbackBars = []int{10, 20, 40}
	cfg.TopK = 2
	cfg.KeepBuffer = 1
	cfg.RebalanceEveryBars = 10
	cfg.TargetAnnVol = 0.30
	cfg.DryRun = true
	cfg.DryRunBalance = 500.0

	statePath := filepath.Join(t.TempDir(), "dryrun_state.json")
	pmBot := NewPortfolioMomentumBot(ex, cfg, statePath)

	evalTime := t0.Add(time.Duration(261) * step)
	if err := pmBot.EvaluateOnce(evalTime); err != nil {
		t.Fatalf("dry-run EvaluateOnce failed: %v", err)
	}
	if len(ex.orders) != 0 {
		t.Fatalf("dry-run must NEVER send exchange orders, got %v", ex.orders)
	}
	if len(pmBot.SnapshotState().Positions) != 2 {
		t.Fatalf("expected 2 simulated dry-run positions, got %+v", pmBot.SnapshotState().Positions)
	}

	// Simulate RPi restart: instantiate fresh bot pointing at same statePath.
	restarted := NewPortfolioMomentumBot(ex, cfg, statePath)
	st := restarted.SnapshotState()
	if len(st.Positions) != 2 {
		t.Fatalf("expected 2 persisted positions after restart, got %+v", st.Positions)
	}
	if st.LastRebalanceBar.IsZero() || st.LastEvaluatedBar.IsZero() {
		t.Fatalf("expected persisted timestamps after restart, got %+v", st)
	}

	// Advance 1 bar (not due for rebalance yet) -> dry-run must preserve simulated positions even though exchange balance is 0!
	ex.candles["BTCUSDC"] = makeTrendSeries(t0, 261, step, 50000, 0.0012)
	ex.candles["SOLUSDC"] = makeTrendSeries(t0, 261, step, 100, 0.0025)
	ex.candles["ETHUSDC"] = makeTrendSeries(t0, 261, step, 2500, 0.0018)
	if err := restarted.EvaluateOnce(t0.Add(time.Duration(262) * step)); err != nil {
		t.Fatalf("post-restart EvaluateOnce failed: %v", err)
	}
	if len(restarted.SnapshotState().Positions) != 2 {
		t.Fatalf("expected dry-run positions to persist across bars, got %+v", restarted.SnapshotState().Positions)
	}
	if len(ex.orders) != 0 {
		t.Fatalf("dry-run must NEVER send exchange orders, got %v", ex.orders)
	}
}
