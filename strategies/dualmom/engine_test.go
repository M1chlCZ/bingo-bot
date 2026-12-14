package dualmom

import (
	"math"
	"testing"
	"time"

	"github.com/M1chlCZ/bingo-bot/models"
)

func makeSyntheticCandles(start time.Time, count int, step time.Duration, startPrice, growthPerBar float64) []models.CandleStick {
	out := make([]models.CandleStick, count)
	p := startPrice
	for i := 0; i < count; i++ {
		osc := 1.0 + 0.004*math.Sin(float64(i)*0.7)
		op := p
		cl := p * (1.0 + growthPerBar) * osc
		if cl <= 0 {
			cl = p * 0.99
		}
		hi := math.Max(op, cl) * 1.003
		lo := math.Min(op, cl) * 0.997
		out[i] = models.CandleStick{
			Timestamp: start.Add(time.Duration(i) * step),
			Open:      op,
			High:      hi,
			Low:       lo,
			Close:     cl,
			Volume:    1000,
		}
		p = cl
	}
	return out
}

func makeCrashCandles(start time.Time, count int, step time.Duration, startPrice float64) []models.CandleStick {
	out := makeSyntheticCandles(start, count, step, startPrice, -0.0015)
	// Final 6 bars experience sharp chaotic crash (-10% drop + high wicks) -> Chaotic BTC state.
	for i := count - 6; i < count; i++ {
		prev := out[i-1].Close
		cl := prev * 0.98
		out[i].Open = prev
		out[i].Close = cl
		out[i].High = prev * 1.02
		out[i].Low = cl * 0.97
	}
	return out
}

func TestTrimUnclosedCandles(t *testing.T) {
	t.Parallel()
	t0 := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	candles := []models.CandleStick{
		{Timestamp: t0, Close: 100},
		{Timestamp: t0.Add(4 * time.Hour), Close: 101},
		{Timestamp: t0.Add(8 * time.Hour), Close: 102},
	}

	trimmed := TrimUnclosedCandles(candles, t0.Add(10*time.Hour), 4*time.Hour)
	if len(trimmed) != 2 {
		t.Fatalf("expected 2 closed candles, got %d", len(trimmed))
	}
	if !trimmed[1].Timestamp.Equal(t0.Add(4 * time.Hour)) {
		t.Fatalf("unexpected last closed timestamp: %v", trimmed[1].Timestamp)
	}

	allClosed := TrimUnclosedCandles(candles, t0.Add(12*time.Hour), 4*time.Hour)
	if len(allClosed) != 3 {
		t.Fatalf("expected 3 closed candles at exact close, got %d", len(allClosed))
	}
}

func TestEvaluateBTCRegime_HysteresisAndLadder(t *testing.T) {
	t.Parallel()
	up := make([]float64, 700)
	for i := range up {
		up[i] = 100.0 + float64(i)*0.5
	}
	regUp := EvaluateBTCRegime(up, 50, 200, 0.01)
	if !regUp.FastBull || !regUp.SlowBull || regUp.EMAMultiplier != 1.0 {
		t.Fatalf("expected full bull regime 1.0, got %+v", regUp)
	}

	down := make([]float64, 700)
	for i := range down {
		down[i] = 500.0 - float64(i)*0.5
	}
	regDown := EvaluateBTCRegime(down, 50, 200, 0.01)
	if regDown.FastBull || regDown.SlowBull || regDown.EMAMultiplier != 0.0 {
		t.Fatalf("expected bear regime 0.0, got %+v", regDown)
	}
}

func TestComputeTargetPortfolio_RanksLeadersAndRespectsHysteresis(t *testing.T) {
	t.Parallel()
	cfg := DefaultConfig()
	cfg.Universe = []string{"BTCUSDC", "ETHUSDC", "SOLUSDC", "ADAUSDC", "DOGEUSDC", "DOTUSDC"}
	cfg.BTCEmaFast = 50
	cfg.BTCEmaSlow = 150
	cfg.CoinEmaLen = 80
	cfg.VolLookbackBars = 40
	cfg.LookbackBars = []int{10, 20, 40}
	cfg.TopK = 2
	cfg.KeepBuffer = 2
	cfg.TargetAnnVol = 0.35

	t0 := time.Date(2025, 1, 1, 0, 0, 0, 0, time.UTC)
	candles := map[string][]models.CandleStick{
		"BTCUSDC":  makeSyntheticCandles(t0, 300, 4*time.Hour, 50000, 0.0010),
		"SOLUSDC":  makeSyntheticCandles(t0, 300, 4*time.Hour, 100, 0.0022),
		"ETHUSDC":  makeSyntheticCandles(t0, 300, 4*time.Hour, 2500, 0.0020),
		"ADAUSDC":  makeSyntheticCandles(t0, 300, 4*time.Hour, 0.5, 0.0015),
		"DOGEUSDC": makeSyntheticCandles(t0, 300, 4*time.Hour, 0.1, 0.0012),
		"DOTUSDC":  makeSyntheticCandles(t0, 300, 4*time.Hour, 10, -0.0015),
	}

	dec, err := ComputeTargetPortfolio(cfg, candles, nil)
	if err != nil {
		t.Fatalf("ComputeTargetPortfolio error: %v", err)
	}
	if dec.EmergencyExit || dec.Regime.EMAMultiplier != 1.0 || dec.Regime.Multiplier <= 0 {
		t.Fatalf("expected bull regime, got %+v", dec.Regime)
	}
	if len(dec.Selected) != 2 {
		t.Fatalf("expected 2 selected leaders, got %v", dec.Selected)
	}
	if dec.TotalExposure <= 0 || dec.TotalExposure > cfg.MaxGrossExposure+1e-9 {
		t.Fatalf("unexpected total exposure: %v", dec.TotalExposure)
	}
	if _, hasDot := dec.TargetWeights["DOTUSDC"]; hasDot {
		t.Fatalf("downtrending DOTUSDC must never be selected")
	}

	// With ADAUSDC already held (within TopK+KeepBuffer=4), hysteresis should keep ADAUSDC.
	decHyst, err := ComputeTargetPortfolio(cfg, candles, map[string]bool{"ADAUSDC": true})
	if err != nil {
		t.Fatalf("ComputeTargetPortfolio hysteresis error: %v", err)
	}
	if _, kept := decHyst.TargetWeights["ADAUSDC"]; !kept {
		t.Fatalf("expected hysteresis to preserve ADAUSDC, got selected=%v", decHyst.Selected)
	}
}

func TestComputeTargetPortfolio_BearChaoticEmergencyExitAndRangeDecoupled(t *testing.T) {
	t.Parallel()
	cfg := DefaultConfig()
	cfg.Universe = []string{"BTCUSDC", "SOLUSDC"}
	cfg.BTCEmaFast = 50
	cfg.BTCEmaSlow = 150
	cfg.CoinEmaLen = 80
	cfg.VolLookbackBars = 40
	cfg.LookbackBars = []int{10, 20}

	t0 := time.Date(2025, 1, 1, 0, 0, 0, 0, time.UTC)

	// 1. Chaotic BTC crash -> 100% USDC EmergencyExit!
	crashCandles := map[string][]models.CandleStick{
		"BTCUSDC": makeCrashCandles(t0, 300, 4*time.Hour, 90000),
		"SOLUSDC": makeSyntheticCandles(t0, 300, 4*time.Hour, 100, 0.0020),
	}
	decCrash, err := ComputeTargetPortfolio(cfg, crashCandles, map[string]bool{"SOLUSDC": true})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if !decCrash.EmergencyExit || len(decCrash.TargetWeights) != 0 || decCrash.TotalExposure != 0 {
		t.Fatalf("expected 100%% USDC emergency exit on BTC chaotic crash, got %+v", decCrash)
	}

	// 2. Mild RangeBound BTC bear + StronglyTrending SOL -> BearDecoupled mode (conservative capped allocation)
	rangeBearCandles := map[string][]models.CandleStick{
		"BTCUSDC": makeSyntheticCandles(t0, 300, 4*time.Hour, 90000, -0.0015),
		"SOLUSDC": makeSyntheticCandles(t0, 300, 4*time.Hour, 100, 0.0020),
	}
	decDecoupled, err := ComputeTargetPortfolio(cfg, rangeBearCandles, nil)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if !decDecoupled.Regime.BearDecoupled || decDecoupled.TotalExposure <= 0 || decDecoupled.TotalExposure > 0.35 {
		t.Fatalf("expected conservative BearDecoupled allocation <= 35%%, got %+v", decDecoupled)
	}
}

type stubSentimentGate struct {
	blocked map[string]bool
}

func (g stubSentimentGate) BlocksEntry(pair string, _ time.Time) (bool, string) {
	if g.blocked[pair] {
		return true, "sour spike"
	}
	return false, ""
}

func TestComputeTargetPortfolio_RespectsSentimentGateForNewEntriesOnly(t *testing.T) {
	t.Parallel()
	cfg := DefaultConfig()
	cfg.Universe = []string{"BTCUSDC", "SOLUSDC", "ETHUSDC"}
	cfg.BTCEmaFast = 50
	cfg.BTCEmaSlow = 150
	cfg.CoinEmaLen = 80
	cfg.VolLookbackBars = 40
	cfg.LookbackBars = []int{10, 20, 40}
	cfg.TopK = 2
	cfg.KeepBuffer = 1
	cfg.SentimentGate = stubSentimentGate{blocked: map[string]bool{"SOLUSDC": true}}

	t0 := time.Date(2025, 1, 1, 0, 0, 0, 0, time.UTC)
	candles := map[string][]models.CandleStick{
		"BTCUSDC": makeSyntheticCandles(t0, 300, 4*time.Hour, 50000, 0.0010),
		"SOLUSDC": makeSyntheticCandles(t0, 300, 4*time.Hour, 100, 0.0022),
		"ETHUSDC": makeSyntheticCandles(t0, 300, 4*time.Hour, 2500, 0.0020),
	}

	// New entry for SOLUSDC must be blocked by SentimentGate.
	decNew, err := ComputeTargetPortfolio(cfg, candles, nil)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if _, hasSol := decNew.TargetWeights["SOLUSDC"]; hasSol {
		t.Fatalf("expected SentimentGate to block new SOLUSDC entry, got %+v", decNew.TargetWeights)
	}

	// Already-held SOLUSDC must NOT be forced out by SentimentGate.
	decHeld, err := ComputeTargetPortfolio(cfg, candles, map[string]bool{"SOLUSDC": true})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if _, hasSol := decHeld.TargetWeights["SOLUSDC"]; !hasSol {
		t.Fatalf("expected already-held SOLUSDC to stay untouched by SentimentGate, got %+v", decHeld.TargetWeights)
	}
}
