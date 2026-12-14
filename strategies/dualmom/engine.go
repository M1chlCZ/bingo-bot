package dualmom

import (
	"fmt"
	"math"
	"sort"
	"strings"
	"time"

	"github.com/M1chlCZ/bingo-bot/analysis"
	"github.com/M1chlCZ/bingo-bot/interfaces"
	"github.com/M1chlCZ/bingo-bot/models"
)

const (
	barsPerDay4H       = 6.0
	barsPerYear4H      = 365.0 * barsPerDay4H
	minAnnVolFloor     = 0.20
	minScoreVolFloor   = 0.15
	analyzerWindowBars = 211
)

// DefaultUniverse contains 25 highly liquid Binance Spot USDC pairs with
// multi-year history (including underperformers to avoid survivorship bias).
func DefaultUniverse() []string {
	return []string{
		"BTCUSDC", "ETHUSDC", "BNBUSDC", "SOLUSDC", "XRPUSDC",
		"ADAUSDC", "DOGEUSDC", "LINKUSDC", "AVAXUSDC", "DOTUSDC",
		"LTCUSDC", "BCHUSDC", "XLMUSDC", "ATOMUSDC", "UNIUSDC",
		"AAVEUSDC", "NEARUSDC", "FILUSDC", "ALGOUSDC", "ICPUSDC",
		"HBARUSDC", "TRXUSDC", "VETUSDC", "ETCUSDC", "SANDUSDC",
	}
}

// NewCalibratedMarketAnalyzer builds a MarketAnalyzer with properly normalized
// crypto 4h thresholds (percentage ATR and 0..1 candle noise).
func NewCalibratedMarketAnalyzer() *analysis.MarketAnalyzer {
	return analysis.NewMarketAnalyzer(analysis.MarketAnalyzer{
		EMAPeriods:               []int{9, 21, 50, 200},
		ATRPeriod:                14,
		ADXPeriod:                14,
		HighVolatilityThreshold:  0.03,
		StrongTrendThreshold:     22,
		NoiseFilterThreshold:     0.28,
		IchimokuConversionPeriod: 9,
		IchimokuBasePeriod:       26,
		IchimokuSpanBPeriod:      52,
		VolumeThreshold:          12000,
		FractalLookback:          20,
	})
}

// RegimePolicy maps all 5 MarketAnalyzer states (StronglyTrending, Trending,
// Transitional, RangeBound, Chaotic) to exposure and scoring multipliers.
type RegimePolicy struct {
	Enabled                bool
	BTCBullStateMult       map[models.MarketState]float64 // Multiplier on top of BTC EMA ladder when bull (>0)
	BTCBearDecoupledMult   map[models.MarketState]float64 // Exposure allowed when BTC EMA ladder == 0, by BTC MarketState
	CoinScoreMult          map[models.MarketState]float64 // Per-coin score multiplier by coin MarketState (<=0 skips coin)
	BearRequireStrongCoins bool                           // In bear decoupled mode, only allow Trending / StronglyTrending coins
}

// DefaultRegimePolicy returns the 5-year validated V4 all-regime policy
// (+21.4% CAGR, 21.7% MaxDD, 1.05 Sharpe, 1.68 PF across 2022-2026).
func DefaultRegimePolicy() RegimePolicy {
	return RegimePolicy{
		Enabled: true,
		BTCBullStateMult: map[models.MarketState]float64{
			models.StronglyTrending: 1.25,
			models.Trending:         1.05,
			models.Transitional:     0.90,
			models.RangeBound:       0.80,
			models.Chaotic:          0.60,
		},
		BTCBearDecoupledMult: map[models.MarketState]float64{
			models.StronglyTrending: 0.0,  // Strong BTC bear impulse -> stay 100% USDC
			models.Trending:         0.0,  // Established BTC bear trend -> stay 100% USDC
			models.Chaotic:          0.0,  // Chaotic crash/whipsaw -> stay 100% USDC
			models.RangeBound:       0.35, // Sideways BTC consolidation -> decoupled strong alt leaders
			models.Transitional:     0.35, // BTC regime transition -> decoupled strong alt leaders
		},
		CoinScoreMult: map[models.MarketState]float64{
			models.StronglyTrending: 1.30,
			models.Trending:         1.10,
			models.Transitional:     1.00,
			models.RangeBound:       0.85,
			models.Chaotic:          0.50,
		},
		BearRequireStrongCoins: true,
	}
}

// Config defines the core parameters of the All-Regime Volatility-Targeted
// Dual Momentum spot rotation strategy plus execution safety guards.
type Config struct {
	Interval        string
	QuoteAsset      string
	BenchmarkSymbol string
	Universe        []string

	// Core strategy parameters (round textbook values, validated 2022-2026)
	LookbackBars       []int        // Multi-horizon momentum windows (default: 42, 84, 180 = 7d, 14d, 30d on 4h)
	RebalanceEveryBars int          // Rebalance cadence in bars (default: 30 = 5 days on 4h)
	TopK               int          // Maximum simultaneous positions (default: 3)
	KeepBuffer         int          // Rank hysteresis buffer to reduce churn (default: 2 -> keep while in top 5)
	BTCEmaFast         int          // BTC fast regime EMA (default: 180 = 30d)
	BTCEmaSlow         int          // BTC slow regime EMA (default: 600 = 100d)
	BTCHysteresis      float64      // +/- band around BTC EMA to prevent whipsaw (default: 0.01 = 1%)
	CoinEmaLen         int          // Per-coin absolute trend EMA (default: 300 = 50d)
	VolLookbackBars    int          // Realized volatility lookback (default: 120 = 20d)
	TargetAnnVol       float64      // Annualized portfolio volatility target (default: 0.35)
	MaxGrossExposure   float64      // Maximum invested fraction of equity (default: 0.98)
	RegimePolicy       RegimePolicy // All-regime MarketAnalyzer adaptation across all 5 MarketStates

	// Execution & account safety guards (tuned for ~500 USDC Binance Spot accounts)
	MinRebalDrift    float64            // Only trim/top-up existing holding if weight drifted >25% relative
	MinOrderNotional float64            // Minimum order size in quote currency (default: 10.5 USDC)
	MinRebalDelta    float64            // Minimum trim/add delta in quote currency (default: 12.0 USDC)
	ReserveAssets    map[string]float64       // Optional base asset reserve untouched by bot (e.g. BNB for fees)
	SentimentGate    interfaces.SentimentGate // Optional daily sentiment veto for NEW entries only (nil = disabled)
	DryRun           bool                     // Paper/shadow mode: simulates orders & tracks virtual equity without touching Binance
	DryRunBalance    float64                  // Virtual starting USDC balance for DryRun paper trading (default: 500 USDC)
}

// DefaultConfig returns the validated V4 all-regime configuration for a Binance Spot USDC account.
func DefaultConfig() Config {
	return Config{
		Interval:           "4h",
		QuoteAsset:         "USDC",
		BenchmarkSymbol:    "BTCUSDC",
		Universe:           DefaultUniverse(),
		LookbackBars:       []int{42, 84, 180},
		RebalanceEveryBars: 30,
		TopK:               3,
		KeepBuffer:         2,
		BTCEmaFast:         180,
		BTCEmaSlow:         600,
		BTCHysteresis:      0.01,
		CoinEmaLen:         300,
		VolLookbackBars:    120,
		TargetAnnVol:       0.35,
		MaxGrossExposure:   0.98,
		RegimePolicy:       DefaultRegimePolicy(),
		MinRebalDrift:      0.25,
		MinOrderNotional:   10.5,
		MinRebalDelta:      12.0,
		ReserveAssets: map[string]float64{
			"BNB": 0.02, // Preserve small BNB balance used for 25% Binance Spot fee discount
		},
		DryRun:        false,
		DryRunBalance: 500.0,
	}
}

// RequiredCandles returns how many closed candles should be fetched per symbol
// so that EMA600 and hysteresis warm up deterministically after any restart.
func (c Config) RequiredCandles() int {
	m := c.BTCEmaSlow
	if c.CoinEmaLen > m {
		m = c.CoinEmaLen
	}
	for _, lb := range c.LookbackBars {
		if lb > m {
			m = lb
		}
	}
	if c.VolLookbackBars > m {
		m = c.VolLookbackBars
	}
	need := m + 350
	if need < 950 {
		need = 950
	}
	return need
}

// RegimeState describes both the BTC macro EMA ladder and MarketAnalyzer state.
type RegimeState struct {
	BTCClose        float64
	EMAFast         float64
	EMASlow         float64
	FastBull        bool
	SlowBull        bool
	EMAMultiplier   float64            // Raw EMA ladder: 1.0 bull, 0.5 transitional, 0.0 bear
	BTCMarketState  models.MarketState // MarketAnalyzer classification for BTC
	BTCADX          float64
	BTCATR          float64
	BearDecoupled   bool    // True when BTC EMA ladder == 0 but BTC is RangeBound/Transitional allowing strong decoupled leaders
	Multiplier      float64 // Final combined regime exposure multiplier
}

// CoinScore holds the diagnostic momentum/volatility/regime metrics for one symbol.
type CoinScore struct {
	Symbol      string
	Close       float64
	EMA         float64
	BlendedRet  float64
	AnnVol      float64
	MarketState models.MarketState
	ADX         float64
	Score       float64
	Eligible    bool
	Reason      string
}

// Decision is the complete deterministic output of evaluating one closed bar.
type Decision struct {
	BarTime       time.Time
	Regime        RegimeState
	Rankings      []CoinScore
	Selected      []string
	TargetWeights map[string]float64 // symbol -> target fraction of total equity
	TotalExposure float64
	EmergencyExit bool // true when effective regime multiplier is 0.0 (liquidate to 100% USDC)
}

// IntervalDuration parses common Binance candle intervals.
func IntervalDuration(interval string) (time.Duration, error) {
	switch strings.ToLower(strings.TrimSpace(interval)) {
	case "15m":
		return 15 * time.Minute, nil
	case "1h":
		return time.Hour, nil
	case "4h":
		return 4 * time.Hour, nil
	case "1d":
		return 24 * time.Hour, nil
	default:
		return 0, fmt.Errorf("unsupported dualmom interval %q", interval)
	}
}

// TrimUnclosedCandles strips any candle whose close time has not yet passed at `now`.
func TrimUnclosedCandles(candles []models.CandleStick, now time.Time, interval time.Duration) []models.CandleStick {
	if len(candles) == 0 || interval <= 0 {
		return candles
	}
	end := len(candles)
	for end > 0 {
		openTime := candles[end-1].Timestamp
		if !openTime.IsZero() && openTime.Add(interval).After(now) {
			end--
			continue
		}
		break
	}
	return candles[:end]
}

// CalcEMASeries computes a strictly causal exponential moving average series.
func CalcEMASeries(values []float64, period int) []float64 {
	n := len(values)
	out := make([]float64, n)
	for i := range out {
		out[i] = math.NaN()
	}
	if period <= 0 || n == 0 {
		return out
	}
	k := 2.0 / float64(period+1)
	ema := math.NaN()
	for i, x := range values {
		if math.IsNaN(x) || math.IsInf(x, 0) {
			continue
		}
		if math.IsNaN(ema) {
			ema = x
		} else {
			ema = x*k + ema*(1.0-k)
		}
		if i >= period-1 {
			out[i] = ema
		}
	}
	return out
}

// CalcRealizedLogVol computes the sample standard deviation of log returns
// over the trailing `period` returns ending at the last element of closes.
func CalcRealizedLogVol(closes []float64, period int) float64 {
	n := len(closes)
	if period <= 1 || n < period+1 {
		return math.NaN()
	}
	start := n - period
	rets := make([]float64, 0, period)
	sum := 0.0
	for i := start; i < n; i++ {
		prev := closes[i-1]
		curr := closes[i]
		if prev <= 0 || curr <= 0 || math.IsNaN(prev) || math.IsNaN(curr) {
			return math.NaN()
		}
		r := math.Log(curr / prev)
		rets = append(rets, r)
		sum += r
	}
	mean := sum / float64(len(rets))
	varAcc := 0.0
	for _, r := range rets {
		d := r - mean
		varAcc += d * d
	}
	return math.Sqrt(varAcc / float64(len(rets)-1))
}

// EvaluateBTCRegime replays the BTC fast/slow EMA hysteresis ladder across the
// closed BTC close series so the regime state is 100% deterministic across restarts.
func EvaluateBTCRegime(btcCloses []float64, fastLen, slowLen int, hysteresis float64) RegimeState {
	n := len(btcCloses)
	if n == 0 {
		return RegimeState{}
	}
	ef := CalcEMASeries(btcCloses, fastLen)
	es := CalcEMASeries(btcCloses, slowLen)

	fastBull := false
	slowBull := false
	for i := 0; i < n; i++ {
		c := btcCloses[i]
		if math.IsNaN(c) || c <= 0 {
			continue
		}
		if !math.IsNaN(es[i]) && es[i] > 0 {
			if !slowBull && c > es[i]*(1.0+hystSafe(hysteresis)) {
				slowBull = true
			} else if slowBull && c < es[i]*(1.0-hystSafe(hysteresis)) {
				slowBull = false
			}
		}
		if !math.IsNaN(ef[i]) && ef[i] > 0 {
			if !fastBull && c > ef[i]*(1.0+hystSafe(hysteresis)) {
				fastBull = true
			} else if fastBull && c < ef[i]*(1.0-hystSafe(hysteresis)) {
				fastBull = false
			}
		}
	}

	mult := 0.0
	if slowBull && fastBull {
		mult = 1.0
	} else if slowBull || fastBull {
		mult = 0.5
	}

	return RegimeState{
		BTCClose:      btcCloses[n-1],
		EMAFast:       ef[n-1],
		EMASlow:       es[n-1],
		FastBull:      fastBull,
		SlowBull:      slowBull,
		EMAMultiplier: mult,
		Multiplier:    mult,
	}
}

func hystSafe(h float64) float64 {
	if h < 0 {
		return 0
	}
	return h
}

func classifyMarketState(ma *analysis.MarketAnalyzer, symbol string, candles []models.CandleStick) (models.MarketState, float64, float64) {
	if ma == nil || len(candles) < 30 {
		return models.Default, 0, 0
	}
	win := candles
	if len(win) > analyzerWindowBars {
		win = win[len(win)-analyzerWindowBars:]
	}
	return ma.AnalyzeMarket(symbol, win)
}

func extractCloses(candles []models.CandleStick) []float64 {
	out := make([]float64, len(candles))
	for i, c := range candles {
		out[i] = c.Close
	}
	return out
}

func barsPerYearForInterval(interval string) float64 {
	switch strings.ToLower(strings.TrimSpace(interval)) {
	case "1d":
		return 365.0
	case "1h":
		return 365.0 * 24.0
	case "15m":
		return 365.0 * 96.0
	default:
		return barsPerYear4H
	}
}

// ComputeTargetPortfolio evaluates the latest closed candles across the universe
// using both the BTC EMA ladder and the calibrated 5-state MarketAnalyzer.
func ComputeTargetPortfolio(
	cfg Config,
	closedCandles map[string][]models.CandleStick,
	heldSymbols map[string]bool,
) (Decision, error) {
	btcCandles := closedCandles[cfg.BenchmarkSymbol]
	if len(btcCandles) < cfg.BTCEmaSlow {
		return Decision{}, fmt.Errorf("insufficient benchmark %s candles: got %d, need >= %d", cfg.BenchmarkSymbol, len(btcCandles), cfg.BTCEmaSlow)
	}

	btcCloses := extractCloses(btcCandles)
	regime := EvaluateBTCRegime(btcCloses, cfg.BTCEmaFast, cfg.BTCEmaSlow, cfg.BTCHysteresis)
	barTime := btcCandles[len(btcCandles)-1].Timestamp

	var ma *analysis.MarketAnalyzer
	if cfg.RegimePolicy.Enabled {
		ma = NewCalibratedMarketAnalyzer()
		btcState, btcATR, btcADX := classifyMarketState(ma, cfg.BenchmarkSymbol, btcCandles)
		regime.BTCMarketState = btcState
		regime.BTCATR = btcATR
		regime.BTCADX = btcADX

		if regime.EMAMultiplier > 0 {
			stateMult := 1.0
			if v, ok := cfg.RegimePolicy.BTCBullStateMult[btcState]; ok {
				stateMult = v
			}
			regime.Multiplier = regime.EMAMultiplier * stateMult
		} else {
			if v, ok := cfg.RegimePolicy.BTCBearDecoupledMult[btcState]; ok && v > 0 {
				regime.Multiplier = v
				regime.BearDecoupled = true
			} else {
				regime.Multiplier = 0.0
			}
		}
	}

	decision := Decision{
		BarTime:       barTime,
		Regime:        regime,
		TargetWeights: make(map[string]float64),
	}

	if regime.Multiplier <= 0 {
		decision.EmergencyExit = true
		return decision, nil
	}

	maxLB := 0
	for _, lb := range cfg.LookbackBars {
		if lb > maxLB {
			maxLB = lb
		}
	}
	barsPerYear := barsPerYearForInterval(cfg.Interval)
	sqrtBPY := math.Sqrt(barsPerYear)

	eligible := make([]CoinScore, 0, len(cfg.Universe))
	allScores := make([]CoinScore, 0, len(cfg.Universe))

	for _, sym := range cfg.Universe {
		candles := closedCandles[sym]
		if len(candles) <= maxLB || len(candles) < cfg.CoinEmaLen || len(candles) <= cfg.VolLookbackBars {
			allScores = append(allScores, CoinScore{Symbol: sym, Eligible: false, Reason: "insufficient_history"})
			continue
		}
		closes := extractCloses(candles)
		lastIdx := len(closes) - 1
		cl := closes[lastIdx]
		emaSeries := CalcEMASeries(closes, cfg.CoinEmaLen)
		emaVal := emaSeries[lastIdx]
		volBar := CalcRealizedLogVol(closes, cfg.VolLookbackBars)

		if cl <= 0 || math.IsNaN(emaVal) || emaVal <= 0 || math.IsNaN(volBar) || volBar <= 0 {
			allScores = append(allScores, CoinScore{Symbol: sym, Close: cl, Eligible: false, Reason: "invalid_metrics"})
			continue
		}

		retSum := 0.0
		validRets := true
		for _, lb := range cfg.LookbackBars {
			pOld := closes[lastIdx-lb]
			if pOld <= 0 || math.IsNaN(pOld) {
				validRets = false
				break
			}
			retSum += cl/pOld - 1.0
		}
		if !validRets || len(cfg.LookbackBars) == 0 {
			allScores = append(allScores, CoinScore{Symbol: sym, Close: cl, Eligible: false, Reason: "invalid_returns"})
			continue
		}

		blended := retSum / float64(len(cfg.LookbackBars))
		annVol := volBar * sqrtBPY
		baseScore := blended / math.Max(annVol, minScoreVolFloor)

		cs := CoinScore{
			Symbol:     sym,
			Close:      cl,
			EMA:        emaVal,
			BlendedRet: blended,
			AnnVol:     annVol,
			Score:      baseScore,
		}

		if cfg.RegimePolicy.Enabled && ma != nil {
			// Fresh analyzer instance per symbol avoids cross-symbol hysteresis bleed on single-shot calls.
			coinMA := NewCalibratedMarketAnalyzer()
			cst, _, cadx := classifyMarketState(coinMA, sym, candles)
			cs.MarketState = cst
			cs.ADX = cadx
		}

		if cl <= emaVal {
			cs.Reason = "below_ema"
			allScores = append(allScores, cs)
			continue
		}
		if blended <= 0 {
			cs.Reason = "neg_momentum"
			allScores = append(allScores, cs)
			continue
		}

		if cfg.RegimePolicy.Enabled {
			if regime.BearDecoupled && cfg.RegimePolicy.BearRequireStrongCoins {
				if cs.MarketState != models.StronglyTrending && cs.MarketState != models.Trending {
					cs.Reason = "bear_requires_strong_trend:" + cs.MarketState.String()
					allScores = append(allScores, cs)
					continue
				}
			}
			coinMult := 1.0
			if v, ok := cfg.RegimePolicy.CoinScoreMult[cs.MarketState]; ok {
				coinMult = v
			}
			if coinMult <= 0 {
				cs.Reason = "state_veto:" + cs.MarketState.String()
				allScores = append(allScores, cs)
				continue
			}
			cs.Score = baseScore * coinMult
		}

		// Optional SentimentGate veto (blocks NEW entries only; never forces exit of already-held positions).
		if cfg.SentimentGate != nil && !heldSymbols[sym] {
			if blocked, reason := cfg.SentimentGate.BlocksEntry(sym, barTime); blocked {
				cs.Reason = "sentiment_veto:" + reason
				allScores = append(allScores, cs)
				continue
			}
		}

		cs.Eligible = true
		cs.Reason = "ok"
		eligible = append(eligible, cs)
		allScores = append(allScores, cs)
	}

	sort.Slice(eligible, func(i, j int) bool {
		if eligible[i].Score == eligible[j].Score {
			return eligible[i].Symbol < eligible[j].Symbol
		}
		return eligible[i].Score > eligible[j].Score
	})
	sort.Slice(allScores, func(i, j int) bool {
		if allScores[i].Eligible != allScores[j].Eligible {
			return allScores[i].Eligible
		}
		if allScores[i].Score == allScores[j].Score {
			return allScores[i].Symbol < allScores[j].Symbol
		}
		return allScores[i].Score > allScores[j].Score
	})
	decision.Rankings = allScores

	rankMap := make(map[string]int, len(eligible))
	volMap := make(map[string]float64, len(eligible))
	for idx, cs := range eligible {
		rankMap[cs.Symbol] = idx
		volMap[cs.Symbol] = math.Max(cs.AnnVol, minAnnVolFloor)
	}

	// Deterministic hysteresis selection: preserve currently held symbols still in TopK + KeepBuffer.
	selected := make([]string, 0, cfg.TopK)
	selectedSet := make(map[string]bool, cfg.TopK)

	heldList := make([]string, 0, len(heldSymbols))
	for sym, active := range heldSymbols {
		if active {
			heldList = append(heldList, sym)
		}
	}
	sort.Slice(heldList, func(i, j int) bool {
		ri, oki := rankMap[heldList[i]]
		rj, okj := rankMap[heldList[j]]
		if oki != okj {
			return oki
		}
		if ri != rj {
			return ri < rj
		}
		return heldList[i] < heldList[j]
	})

	for _, sym := range heldList {
		if len(selected) >= cfg.TopK {
			break
		}
		if rank, ok := rankMap[sym]; ok && rank < cfg.TopK+cfg.KeepBuffer {
			selected = append(selected, sym)
			selectedSet[sym] = true
		}
	}
	for _, cs := range eligible {
		if len(selected) >= cfg.TopK {
			break
		}
		if !selectedSet[cs.Symbol] {
			selected = append(selected, cs.Symbol)
			selectedSet[cs.Symbol] = true
		}
	}

	decision.Selected = selected
	if len(selected) == 0 {
		return decision, nil
	}

	// Inverse-volatility weights scaled to portfolio TargetAnnVol and combined RegimeMultiplier.
	invVol := make(map[string]float64, len(selected))
	totInv := 0.0
	for _, sym := range selected {
		v := volMap[sym]
		invVol[sym] = 1.0 / v
		totInv += invVol[sym]
	}

	rawW := make(map[string]float64, len(selected))
	weightedVol := 0.0
	for _, sym := range selected {
		w := invVol[sym] / totInv
		rawW[sym] = w
		weightedVol += w * volMap[sym]
	}

	volScale := 1.0
	if cfg.TargetAnnVol > 0 && weightedVol > 0 {
		volScale = cfg.TargetAnnVol / weightedVol
	}
	slotScale := float64(len(selected)) / float64(cfg.TopK)
	grossExposure := math.Min(cfg.MaxGrossExposure, volScale*slotScale*regime.Multiplier)

	totExp := 0.0
	for _, sym := range selected {
		w := rawW[sym] * grossExposure
		decision.TargetWeights[sym] = w
		totExp += w
	}
	decision.TotalExposure = totExp
	return decision, nil
}
