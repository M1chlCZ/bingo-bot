package dualmom

import (
	"fmt"
	"math"
	"sort"
	"time"

	"github.com/M1chlCZ/bingo-bot/models"
)

// BacktestOptions configures the strict zero-lookahead portfolio backtest.
type BacktestOptions struct {
	InitialCash float64   // Starting quote balance (default: 500 USDC)
	FeeRate     float64   // Per-side trading fee fraction (default: 0.001 = 0.10%)
	SlippageBps float64   // Per-side execution slippage in basis points (default: 5.0 = 0.05%)
	StartTime   time.Time // Evaluation start timestamp (bars before this warm up indicators)
	EndTime     time.Time // Optional evaluation end timestamp (zero = end of data)
}

// DefaultBacktestOptions returns realistic Binance Spot 500 USDC backtest settings.
func DefaultBacktestOptions() BacktestOptions {
	return BacktestOptions{
		InitialCash: 500.0,
		FeeRate:     0.001,
		SlippageBps: 5.0,
	}
}

// BacktestTrade captures a closed or trimmed position.
type BacktestTrade struct {
	Symbol     string
	EntryTime  time.Time
	ExitTime   time.Time
	EntryPrice float64
	ExitPrice  float64
	NetPnL     float64
	NetRetPct  float64
	Fees       float64
	Reason     string
}

// BacktestReport summarizes multi-year performance without lookahead bias.
type BacktestReport struct {
	StartBalance float64
	EndBalance   float64
	TotalRetPct  float64
	CAGRPct      float64
	MaxDDPct     float64
	Sharpe       float64
	Calmar       float64
	Trades       int
	WinRatePct   float64
	ProfitFactor float64
	AvgWinPct    float64
	AvgLossPct   float64
	TotalFees    float64
	InvestedPct  float64
	YearlyRetPct map[int]float64
	TradeLog     []BacktestTrade
}

type btPosition struct {
	Symbol     string
	Qty        float64
	EntryPrice float64
	EntryTime  time.Time
	CostBasis  float64
}

// RunZeroLookaheadBacktest executes the Dual Momentum strategy strictly causally:
//   - Indicators and signals at bar i ONLY read candles 0..i.
//   - Decisions made at bar i close ALWAYS execute at bar i+1 OPEN.
//   - Fees and slippage are charged on every fill.
func RunZeroLookaheadBacktest(
	cfg Config,
	candlesBySymbol map[string][]models.CandleStick,
	opts BacktestOptions,
) (BacktestReport, error) {
	if opts.InitialCash <= 0 {
		opts.InitialCash = 500.0
	}
	slip := opts.SlippageBps / 10000.0
	fee := opts.FeeRate

	btcCandles := candlesBySymbol[cfg.BenchmarkSymbol]
	if len(btcCandles) < cfg.BTCEmaSlow+2 {
		return BacktestReport{}, fmt.Errorf("insufficient benchmark %s candles (%d)", cfg.BenchmarkSymbol, len(btcCandles))
	}

	n := len(btcCandles)
	timestamps := make([]time.Time, n)
	tsToIdx := make(map[int64]int, n)
	for i, c := range btcCandles {
		timestamps[i] = c.Timestamp
		tsToIdx[c.Timestamp.Unix()] = i
	}

	// Align all universe symbols onto benchmark bar timestamps.
	type alignedSeries struct {
		open  []float64
		close []float64
		ema   []float64
		vol   []float64
	}
	series := make(map[string]*alignedSeries, len(cfg.Universe)+1)
	symbolsToAlign := make([]string, 0, len(cfg.Universe)+1)
	seen := make(map[string]bool, len(cfg.Universe)+1)
	for _, s := range append([]string{cfg.BenchmarkSymbol}, cfg.Universe...) {
		if seen[s] {
			continue
		}
		seen[s] = true
		symbolsToAlign = append(symbolsToAlign, s)
	}

	for _, sym := range symbolsToAlign {
		bars := candlesBySymbol[sym]
		op := make([]float64, n)
		cl := make([]float64, n)
		for i := 0; i < n; i++ {
			op[i] = math.NaN()
			cl[i] = math.NaN()
		}
		for _, b := range bars {
			if idx, ok := tsToIdx[b.Timestamp.Unix()]; ok {
				op[idx] = b.Open
				cl[idx] = b.Close
			}
		}
		volSeries := calcRollingLogVolSeries(cl, cfg.VolLookbackBars)
		series[sym] = &alignedSeries{
			open:  op,
			close: cl,
			ema:   CalcEMASeries(cl, cfg.CoinEmaLen),
			vol:   volSeries,
		}
	}

	btcSer := series[cfg.BenchmarkSymbol]
	btcEmaFast := CalcEMASeries(btcSer.close, cfg.BTCEmaFast)
	btcEmaSlow := CalcEMASeries(btcSer.close, cfg.BTCEmaSlow)

	maxLB := 0
	for _, lb := range cfg.LookbackBars {
		if lb > maxLB {
			maxLB = lb
		}
	}
	barsPerYear := barsPerYearForInterval(cfg.Interval)
	sqrtBPY := math.Sqrt(barsPerYear)

	cash := opts.InitialCash
	positions := make(map[string]*btPosition)
	var trades []BacktestTrade
	totalFees := 0.0

	equity := make([]float64, n)
	invested := make([]float64, n)
	for i := range equity {
		equity[i] = opts.InitialCash
	}

	var pendingWeights map[string]float64
	hasPending := false
	barsSinceRebal := cfg.RebalanceEveryBars
	btcFastBull := false
	btcSlowBull := false

	for i := 0; i < n; i++ {
		ts := timestamps[i]
		if !opts.EndTime.IsZero() && !ts.Before(opts.EndTime) {
			break
		}

		// Warmup bars before StartTime: update BTC hysteresis state only.
		if !opts.StartTime.IsZero() && ts.Before(opts.StartTime) {
			updateBTCHysteresis(btcSer.close[i], btcEmaFast[i], btcEmaSlow[i], cfg.BTCHysteresis, &btcFastBull, &btcSlowBull)
			equity[i] = cash
			continue
		}

		// 1. Execute pending rebalance at bar i OPEN.
		if hasPending {
			// Liquidate exited symbols first.
			for sym, pos := range positions {
				if w, ok := pendingWeights[sym]; !ok || w <= 0 {
					op := series[sym].open[i]
					if math.IsNaN(op) || op <= 0 {
						continue
					}
					fill := op * (1.0 - slip)
					gross := pos.Qty * fill
					fSell := gross * fee
					net := gross - fSell
					cash += net
					totalFees += fSell
					pnl := net - pos.CostBasis
					trades = append(trades, BacktestTrade{
						Symbol:     sym,
						EntryTime:  pos.EntryTime,
						ExitTime:   ts,
						EntryPrice: pos.EntryPrice,
						ExitPrice:  fill,
						NetPnL:     pnl,
						NetRetPct:  pnl / pos.CostBasis * 100.0,
						Fees:       fSell + pos.CostBasis*fee/(1.0+fee),
						Reason:     "ROTATE_OUT",
					})
					delete(positions, sym)
				}
			}

			// Compute portfolio equity at bar i OPEN.
			curEq := cash
			for sym, pos := range positions {
				op := series[sym].open[i]
				if !math.IsNaN(op) && op > 0 {
					curEq += pos.Qty * op
				}
			}

			// Deterministic symbol iteration order for trims and buys.
			syms := make([]string, 0, len(pendingWeights))
			for sym, w := range pendingWeights {
				if w > 0 {
					syms = append(syms, sym)
				}
			}
			sort.Strings(syms)

			// Trim significantly overweight positions.
			for _, sym := range syms {
				pos, held := positions[sym]
				if !held {
					continue
				}
				op := series[sym].open[i]
				if math.IsNaN(op) || op <= 0 {
					continue
				}
				targetVal := curEq * pendingWeights[sym]
				curVal := pos.Qty * op
				if curVal > targetVal*(1.0+cfg.MinRebalDrift) && (curVal-targetVal) >= cfg.MinRebalDelta {
					sellQty := (curVal - targetVal) / op
					fill := op * (1.0 - slip)
					gross := sellQty * fill
					fSell := gross * fee
					cash += gross - fSell
					totalFees += fSell
					frac := sellQty / pos.Qty
					costPart := pos.CostBasis * frac
					pos.Qty -= sellQty
					pos.CostBasis -= costPart
					pnl := (gross - fSell) - costPart
					trades = append(trades, BacktestTrade{
						Symbol:     sym,
						EntryTime:  pos.EntryTime,
						ExitTime:   ts,
						EntryPrice: pos.EntryPrice,
						ExitPrice:  fill,
						NetPnL:     pnl,
						NetRetPct:  pnl / costPart * 100.0,
						Fees:       fSell,
						Reason:     "VOL_TRIM",
					})
				}
			}

			// Buy new positions or top up significantly underweight holdings.
			for _, sym := range syms {
				op := series[sym].open[i]
				if math.IsNaN(op) || op <= 0 {
					continue
				}
				targetVal := curEq * pendingWeights[sym]
				pos, held := positions[sym]
				if !held {
					spend := math.Min(targetVal, cash*0.995)
					if spend < cfg.MinOrderNotional {
						continue
					}
					fill := op * (1.0 + slip)
					fBuy := spend * fee
					qty := (spend - fBuy) / fill
					cash -= spend
					totalFees += fBuy
					positions[sym] = &btPosition{
						Symbol:     sym,
						Qty:        qty,
						EntryPrice: fill,
						EntryTime:  ts,
						CostBasis:  spend,
					}
				} else {
					curVal := pos.Qty * op
					if targetVal > curVal*(1.0+cfg.MinRebalDrift) && (targetVal-curVal) >= cfg.MinRebalDelta {
						spend := math.Min(targetVal-curVal, cash*0.995)
						if spend >= cfg.MinOrderNotional {
							fill := op * (1.0 + slip)
							fBuy := spend * fee
							qtyAdd := (spend - fBuy) / fill
							cash -= spend
							totalFees += fBuy
							pos.EntryPrice = (pos.CostBasis + spend) / (pos.Qty + qtyAdd)
							pos.Qty += qtyAdd
							pos.CostBasis += spend
						}
					}
				}
			}

			pendingWeights = nil
			hasPending = false
		}

		// 2. Mark-to-market at bar i CLOSE.
		posVal := 0.0
		for sym, pos := range positions {
			cl := series[sym].close[i]
			if !math.IsNaN(cl) && cl > 0 {
				posVal += pos.Qty * cl
			}
		}
		equity[i] = cash + posVal
		if equity[i] > 0 {
			invested[i] = posVal / equity[i]
		}

		// 3. Causal decision at bar i CLOSE -> scheduled for bar i+1 OPEN.
		updateBTCHysteresis(btcSer.close[i], btcEmaFast[i], btcEmaSlow[i], cfg.BTCHysteresis, &btcFastBull, &btcSlowBull)
		regimeMult := 0.0
		if btcSlowBull && btcFastBull {
			regimeMult = 1.0
		} else if btcSlowBull || btcFastBull {
			regimeMult = 0.5
		}

		barsSinceRebal++
		if regimeMult == 0.0 {
			if len(positions) > 0 {
				pendingWeights = map[string]float64{}
				hasPending = true
				barsSinceRebal = 0
			}
			continue
		}

		if barsSinceRebal >= cfg.RebalanceEveryBars {
			barsSinceRebal = 0
			eligible := make([]CoinScore, 0, len(cfg.Universe))
			for _, sym := range cfg.Universe {
				s := series[sym]
				if s == nil || i < maxLB {
					continue
				}
				cl := s.close[i]
				emaVal := s.ema[i]
				volBar := s.vol[i]
				if math.IsNaN(cl) || cl <= 0 || math.IsNaN(emaVal) || emaVal <= 0 || math.IsNaN(volBar) || volBar <= 0 {
					continue
				}
				retSum := 0.0
				okRets := true
				for _, lb := range cfg.LookbackBars {
					pOld := s.close[i-lb]
					if math.IsNaN(pOld) || pOld <= 0 {
						okRets = false
						break
					}
					retSum += cl/pOld - 1.0
				}
				if !okRets || len(cfg.LookbackBars) == 0 {
					continue
				}
				blended := retSum / float64(len(cfg.LookbackBars))
				annVol := volBar * sqrtBPY
				if cl > emaVal && blended > 0 {
					eligible = append(eligible, CoinScore{
						Symbol:     sym,
						Close:      cl,
						EMA:        emaVal,
						BlendedRet: blended,
						AnnVol:     annVol,
						Score:      blended / math.Max(annVol, minScoreVolFloor),
						Eligible:   true,
					})
				}
			}

			sort.Slice(eligible, func(a, b int) bool {
				if eligible[a].Score == eligible[b].Score {
					return eligible[a].Symbol < eligible[b].Symbol
				}
				return eligible[a].Score > eligible[b].Score
			})

			rankMap := make(map[string]int, len(eligible))
			volMap := make(map[string]float64, len(eligible))
			for idx, cs := range eligible {
				rankMap[cs.Symbol] = idx
				volMap[cs.Symbol] = math.Max(cs.AnnVol, minAnnVolFloor)
			}

			selected := make([]string, 0, cfg.TopK)
			selectedSet := make(map[string]bool, cfg.TopK)
			heldList := make([]string, 0, len(positions))
			for sym := range positions {
				heldList = append(heldList, sym)
			}
			sort.Slice(heldList, func(a, b int) bool {
				ra, oka := rankMap[heldList[a]]
				rb, okb := rankMap[heldList[b]]
				if oka != okb {
					return oka
				}
				if ra != rb {
					return ra < rb
				}
				return heldList[a] < heldList[b]
			})
			for _, sym := range heldList {
				if len(selected) >= cfg.TopK {
					break
				}
				if r, ok := rankMap[sym]; ok && r < cfg.TopK+cfg.KeepBuffer {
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

			weights := make(map[string]float64, len(selected))
			if len(selected) > 0 {
				invVol := make(map[string]float64, len(selected))
				totInv := 0.0
				for _, sym := range selected {
					invVol[sym] = 1.0 / volMap[sym]
					totInv += invVol[sym]
				}
				weightedVol := 0.0
				rawW := make(map[string]float64, len(selected))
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
				gross := math.Min(cfg.MaxGrossExposure, volScale*slotScale) * regimeMult
				for _, sym := range selected {
					weights[sym] = rawW[sym] * gross
				}
			}
			pendingWeights = weights
			hasPending = true
		}
	}

	return buildBacktestReport(timestamps, equity, invested, trades, totalFees, opts, barsPerYear), nil
}

func updateBTCHysteresis(c, ef, es, hyst float64, fastBull, slowBull *bool) {
	if math.IsNaN(c) || c <= 0 {
		return
	}
	if !math.IsNaN(es) && es > 0 {
		if !*slowBull && c > es*(1.0+hyst) {
			*slowBull = true
		} else if *slowBull && c < es*(1.0-hyst) {
			*slowBull = false
		}
	}
	if !math.IsNaN(ef) && ef > 0 {
		if !*fastBull && c > ef*(1.0+hyst) {
			*fastBull = true
		} else if *fastBull && c < ef*(1.0-hyst) {
			*fastBull = false
		}
	}
}

func calcRollingLogVolSeries(closes []float64, period int) []float64 {
	n := len(closes)
	out := make([]float64, n)
	for i := range out {
		out[i] = math.NaN()
	}
	if period <= 1 || n <= period {
		return out
	}
	rets := make([]float64, n)
	for i := range rets {
		rets[i] = math.NaN()
	}
	for i := 1; i < n; i++ {
		if !math.IsNaN(closes[i]) && !math.IsNaN(closes[i-1]) && closes[i] > 0 && closes[i-1] > 0 {
			rets[i] = math.Log(closes[i] / closes[i-1])
		}
	}
	// O(N) sliding window sum and sum-of-squares with valid counter.
	sum := 0.0
	sumSq := 0.0
	valid := 0
	for i := 1; i < n; i++ {
		r := rets[i]
		if !math.IsNaN(r) {
			sum += r
			sumSq += r * r
			valid++
		}
		if i > period {
			old := rets[i-period]
			if !math.IsNaN(old) {
				sum -= old
				sumSq -= old * old
				valid--
			}
		}
		if i >= period && valid == period {
			mean := sum / float64(period)
			variance := (sumSq - float64(period)*mean*mean) / float64(period-1)
			if variance < 0 {
				variance = 0
			}
			out[i] = math.Sqrt(variance)
		}
	}
	return out
}

func buildBacktestReport(
	timestamps []time.Time,
	equity []float64,
	invested []float64,
	trades []BacktestTrade,
	totalFees float64,
	opts BacktestOptions,
	barsPerYear float64,
) BacktestReport {
	idxs := make([]int, 0, len(timestamps))
	for i, ts := range timestamps {
		if !opts.StartTime.IsZero() && ts.Before(opts.StartTime) {
			continue
		}
		if !opts.EndTime.IsZero() && !ts.Before(opts.EndTime) {
			continue
		}
		idxs = append(idxs, i)
	}
	if len(idxs) < 2 {
		return BacktestReport{StartBalance: opts.InitialCash, EndBalance: opts.InitialCash}
	}

	sEq := equity[idxs[0]]
	eEq := equity[idxs[len(idxs)-1]]
	totalRet := (eEq/sEq - 1.0) * 100.0
	years := timestamps[idxs[len(idxs)-1]].Sub(timestamps[idxs[0]]).Hours() / (24.0 * 365.25)
	cagr := -100.0
	if years > 0 && eEq > 0 && sEq > 0 {
		cagr = (math.Pow(eEq/sEq, 1.0/years) - 1.0) * 100.0
	}

	peak := sEq
	maxDD := 0.0
	barRets := make([]float64, 0, len(idxs))
	prev := sEq
	invSum := 0.0
	yearEndEq := make(map[int]float64)
	yearsSeen := make([]int, 0, 8)
	yearVisited := make(map[int]bool)

	for _, idx := range idxs {
		v := equity[idx]
		if v > peak {
			peak = v
		}
		if peak > 0 {
			dd := (peak - v) / peak * 100.0
			if dd > maxDD {
				maxDD = dd
			}
		}
		if prev > 0 {
			barRets = append(barRets, (v-prev)/prev)
		}
		prev = v
		invSum += invested[idx]

		y := timestamps[idx].UTC().Year()
		if !yearVisited[y] {
			yearVisited[y] = true
			yearsSeen = append(yearsSeen, y)
		}
		yearEndEq[y] = v
	}

	meanR := 0.0
	for _, r := range barRets {
		meanR += r
	}
	if len(barRets) > 0 {
		meanR /= float64(len(barRets))
	}
	varR := 0.0
	for _, r := range barRets {
		d := r - meanR
		varR += d * d
	}
	sdR := 0.0
	if len(barRets) > 1 {
		sdR = math.Sqrt(varR / float64(len(barRets)-1))
	}
	sharpe := 0.0
	if sdR > 0 {
		sharpe = (meanR / sdR) * math.Sqrt(barsPerYear)
	}
	calmar := 0.0
	if maxDD > 0 {
		calmar = cagr / maxDD
	}

	sort.Ints(yearsSeen)
	yearlyRet := make(map[int]float64, len(yearsSeen))
	prevYrEnd := sEq
	for _, y := range yearsSeen {
		endV := yearEndEq[y]
		if prevYrEnd > 0 {
			yearlyRet[y] = (endV/prevYrEnd - 1.0) * 100.0
		}
		prevYrEnd = endV
	}

	var grossWin, grossLoss, sumWinRet, sumLossRet float64
	wins, losses := 0, 0
	for _, tr := range trades {
		if tr.NetPnL > 0 {
			wins++
			grossWin += tr.NetPnL
			sumWinRet += tr.NetRetPct
		} else {
			losses++
			grossLoss += -tr.NetPnL
			sumLossRet += tr.NetRetPct
		}
	}
	pf := 0.0
	if grossLoss > 0 {
		pf = grossWin / grossLoss
	} else if grossWin > 0 {
		pf = 99.0
	}
	wr := 0.0
	if len(trades) > 0 {
		wr = float64(wins) / float64(len(trades)) * 100.0
	}
	avgWin := 0.0
	if wins > 0 {
		avgWin = sumWinRet / float64(wins)
	}
	avgLoss := 0.0
	if losses > 0 {
		avgLoss = sumLossRet / float64(losses)
	}

	return BacktestReport{
		StartBalance: sEq,
		EndBalance:   eEq,
		TotalRetPct:  totalRet,
		CAGRPct:      cagr,
		MaxDDPct:     maxDD,
		Sharpe:       sharpe,
		Calmar:       calmar,
		Trades:       len(trades),
		WinRatePct:   wr,
		ProfitFactor: pf,
		AvgWinPct:    avgWin,
		AvgLossPct:   avgLoss,
		TotalFees:    totalFees,
		InvestedPct:  invSum / float64(len(idxs)) * 100.0,
		YearlyRetPct: yearlyRet,
		TradeLog:     trades,
	}
}
