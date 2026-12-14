package bot

import (
	"encoding/json"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	sqlite "github.com/M1chlCZ/bingo-bot/db"
	"github.com/M1chlCZ/bingo-bot/interfaces"
	"github.com/M1chlCZ/bingo-bot/logger"
	"github.com/M1chlCZ/bingo-bot/models"
	"github.com/M1chlCZ/bingo-bot/strategies/dualmom"
)

// ManagedPosition tracks one spot coin position managed by PortfolioMomentumBot.
type ManagedPosition struct {
	Symbol     string    `json:"symbol"`
	BaseAsset  string    `json:"base_asset"`
	Qty        float64   `json:"qty"`
	EntryPrice float64   `json:"entry_price"`
	CostBasis  float64   `json:"cost_basis"`
	EntryTime  time.Time `json:"entry_time"`
	OrderID    int64     `json:"order_id"`
}

// PortfolioMomentumState is persisted atomically to disk so restarts on RPi/VPS
// never duplicate rebalances or lose position cost basis.
type PortfolioMomentumState struct {
	LastEvaluatedBar time.Time                   `json:"last_evaluated_bar"`
	LastRebalanceBar time.Time                   `json:"last_rebalance_bar"`
	Positions        map[string]*ManagedPosition `json:"positions"`
	PaperCash        float64                     `json:"paper_cash,omitempty"`
	PaperInitialized bool                        `json:"paper_initialized,omitempty"`
	PaperRealizedPnL float64                     `json:"paper_realized_pnl,omitempty"`
	PaperTrades      int                         `json:"paper_trades,omitempty"`
}

const dryRunFeeRate = 0.001 // 0.10% per side simulated Binance Spot fee in dry-run paper mode

// PortfolioMomentumBot runs the clean Volatility-Targeted Dual Momentum
// spot rotation strategy on strictly closed 4h Binance Spot candles.
type PortfolioMomentumBot struct {
	exchange  interfaces.ExchangeClient
	cfg       dualmom.Config
	statePath string
	nowFn     func() time.Time

	mu       sync.Mutex
	state    PortfolioMomentumState
	stopCh   chan struct{}
	stopOnce sync.Once
	wg       sync.WaitGroup
}

// NewPortfolioMomentumBot creates a new clean spot portfolio momentum bot.
func NewPortfolioMomentumBot(exchange interfaces.ExchangeClient, cfg dualmom.Config, statePath string) *PortfolioMomentumBot {
	if strings.TrimSpace(statePath) == "" {
		statePath = defaultDualMomStatePath()
	}
	b := &PortfolioMomentumBot{
		exchange:  exchange,
		cfg:       cfg,
		statePath: statePath,
		nowFn:     func() time.Time { return time.Now().UTC() },
		state: PortfolioMomentumState{
			Positions: make(map[string]*ManagedPosition),
		},
		stopCh: make(chan struct{}),
	}
	if err := b.loadState(); err != nil {
		logger.Warnf("[DUALMOM] could not load persisted state from %s (starting fresh): %v", statePath, err)
	}
	if b.cfg.DryRun && !b.state.PaperInitialized {
		startBal := b.cfg.DryRunBalance
		if startBal <= 0 {
			startBal = 500.0
		}
		b.state.PaperCash = startBal
		b.state.PaperInitialized = true
	}
	return b
}

func defaultDualMomStatePath() string {
	if fi, err := os.Stat("/app/data"); err == nil && fi.IsDir() {
		return "/app/data/dualmom_state.json"
	}
	return "dualmom_state.json"
}

// Start runs an immediate evaluation on the latest closed 4h bar and then wakes
// up 20 seconds after every subsequent 4h UTC candle close until Stop is called.
func (b *PortfolioMomentumBot) Start() {
	b.wg.Add(1)
	defer b.wg.Done()

	intervalDur, err := dualmom.IntervalDuration(b.cfg.Interval)
	if err != nil {
		logger.Errorf("[DUALMOM] invalid interval %q: %v", b.cfg.Interval, err)
		return
	}

	logger.Infof(
		"[DUALMOM] Starting clean spot momentum bot (interval=%s quote=%s universe=%d topK=%d buf=%d rebal=%dbars targetVol=%.0f%% dryRun=%t state=%s)",
		b.cfg.Interval, b.cfg.QuoteAsset, len(b.cfg.Universe), b.cfg.TopK, b.cfg.KeepBuffer,
		b.cfg.RebalanceEveryBars, b.cfg.TargetAnnVol*100, b.cfg.DryRun, b.statePath,
	)

	// Run one immediate check on startup so restarts never miss a pending close or risk-off.
	if err := b.EvaluateOnce(b.nowFn()); err != nil {
		logger.Errorf("[DUALMOM] startup evaluation failed: %v", err)
	}

	for {
		now := b.nowFn()
		nextWake := nextCandleCloseWake(now, intervalDur, 20*time.Second)
		wait := time.Until(nextWake)
		if wait < 5*time.Second {
			wait = 5 * time.Second
		}
		logger.Infof("[DUALMOM] Next %s close check scheduled at %s (in %s)", b.cfg.Interval, nextWake.UTC().Format(time.RFC3339), wait.Round(time.Second))

		timer := time.NewTimer(wait)
		select {
		case <-b.stopCh:
			timer.Stop()
			logger.Infof("[DUALMOM] Stopped")
			return
		case <-timer.C:
			if err := b.EvaluateOnce(b.nowFn()); err != nil {
				logger.Errorf("[DUALMOM] evaluation cycle failed: %v", err)
			}
		}
	}
}

// Stop signals the bot loop to exit cleanly and waits for any in-flight cycle.
func (b *PortfolioMomentumBot) Stop() {
	b.stopOnce.Do(func() {
		close(b.stopCh)
	})
	b.wg.Wait()
}

// nextCandleCloseWake returns the next UTC boundary of `interval` plus `buffer`.
func nextCandleCloseWake(now time.Time, interval, buffer time.Duration) time.Time {
	utc := now.UTC()
	nextBoundary := utc.Truncate(interval).Add(interval)
	return nextBoundary.Add(buffer)
}

// EvaluateOnce performs one complete deterministic evaluation and (when due or
// on emergency risk-off) rebalances the portfolio.
func (b *PortfolioMomentumBot) EvaluateOnce(now time.Time) error {
	b.mu.Lock()
	defer b.mu.Unlock()

	intervalDur, err := dualmom.IntervalDuration(b.cfg.Interval)
	if err != nil {
		return err
	}

	needCandles := b.cfg.RequiredCandles()
	// Fetch +2 extra bars so trimming an open candle still leaves >= needCandles.
	fetchLimit := needCandles + 2
	if fetchLimit > 1000 {
		fetchLimit = 1000
	}

	// 1. Fetch closed benchmark candles first.
	btcRaw, err := b.exchange.FetchCandles(b.cfg.BenchmarkSymbol, b.cfg.Interval, fetchLimit, true)
	if err != nil {
		return fmt.Errorf("fetch benchmark %s candles: %w", b.cfg.BenchmarkSymbol, err)
	}
	btcClosed := dualmom.TrimUnclosedCandles(btcRaw, now, intervalDur)
	if len(btcClosed) < b.cfg.BTCEmaSlow {
		return fmt.Errorf("benchmark %s returned only %d closed candles (need >= %d)", b.cfg.BenchmarkSymbol, len(btcClosed), b.cfg.BTCEmaSlow)
	}
	latestBarTime := btcClosed[len(btcClosed)-1].Timestamp.UTC()
	if !b.state.LastEvaluatedBar.IsZero() && !latestBarTime.After(b.state.LastEvaluatedBar) {
		logger.Debugf("[DUALMOM] Bar %s already evaluated; skipping", latestBarTime.Format(time.RFC3339))
		return nil
	}

	// 2. Fetch closed candles for all configured universe symbols.
	closedCandles := make(map[string][]models.CandleStick, len(b.cfg.Universe)+1)
	closedCandles[b.cfg.BenchmarkSymbol] = btcClosed

	for _, sym := range b.cfg.Universe {
		if sym == b.cfg.BenchmarkSymbol {
			continue
		}
		raw, ferr := b.exchange.FetchCandles(sym, b.cfg.Interval, fetchLimit, false)
		if ferr != nil {
			logger.Warnf("[DUALMOM] skipping %s (candle fetch error: %v)", sym, ferr)
			continue
		}
		trimmed := dualmom.TrimUnclosedCandles(raw, now, intervalDur)
		if len(trimmed) > 0 {
			closedCandles[sym] = trimmed
		}
	}

	// 3. Reconcile managed holdings against live exchange balances.
	b.reconcileBalances(closedCandles)

	heldSet := make(map[string]bool, len(b.state.Positions))
	for sym, pos := range b.state.Positions {
		if pos != nil && pos.Qty > 0 {
			heldSet[sym] = true
		}
	}

	// 4. Compute deterministic target portfolio from strictly closed bars.
	decision, err := dualmom.ComputeTargetPortfolio(b.cfg, closedCandles, heldSet)
	if err != nil {
		return fmt.Errorf("compute target portfolio: %w", err)
	}

	// Calculate bars elapsed since last rebalance.
	rebalDue := b.state.LastRebalanceBar.IsZero()
	barsSinceRebal := 0
	if !rebalDue {
		barsSinceRebal = int(latestBarTime.Sub(b.state.LastRebalanceBar) / intervalDur)
		if barsSinceRebal >= b.cfg.RebalanceEveryBars {
			rebalDue = true
		}
	}

	// 4.5 Check live quote balance & log clear status (verifies authenticated API even in RISK-OFF).
	b.logEvaluationStatus(latestBarTime, decision, closedCandles, barsSinceRebal)

	// 5. Execute emergency exit OR scheduled rebalance.
	if decision.EmergencyExit {
		if len(b.state.Positions) > 0 {
			logger.Infof("[DUALMOM] BTC regime turned RISK-OFF (0.0) -> liquidating %d position(s) to 100%% %s", len(b.state.Positions), b.cfg.QuoteAsset)
			b.executeRebalance(map[string]float64{}, closedCandles, now, "REGIME_RISK_OFF")
		}
		// Reset rebalance timer so we enter cleanly once BTC reclaims trend.
		b.state.LastRebalanceBar = time.Time{}
	} else if rebalDue {
		b.executeRebalance(decision.TargetWeights, closedCandles, now, "SCHEDULED_REBAL")
		b.state.LastRebalanceBar = latestBarTime
	}

	b.state.LastEvaluatedBar = latestBarTime
	if serr := b.saveState(); serr != nil {
		logger.Warnf("[DUALMOM] failed to persist state to %s: %v", b.statePath, serr)
	}
	return nil
}

func (b *PortfolioMomentumBot) logEvaluationStatus(
	barTime time.Time,
	decision dualmom.Decision,
	closedCandles map[string][]models.CandleStick,
	barsSinceRebal int,
) {
	liveQuote, balErr := b.exchange.GetBalance(b.cfg.QuoteAsset)
	posVal := 0.0
	for sym, pos := range b.state.Positions {
		if pos == nil {
			continue
		}
		px := lastClosePrice(closedCandles[sym])
		if px > 0 {
			posVal += pos.Qty * px
		}
	}

	acctStr := "balance_unavailable"
	if b.cfg.DryRun {
		liveTag := "liveWallet=err"
		if balErr != nil {
			logger.Warnf("[DUALMOM] Authenticated %s balance check failed: %v", b.cfg.QuoteAsset, balErr)
		} else {
			liveTag = fmt.Sprintf("liveWallet=%.2f", liveQuote)
		}
		paperEq := b.state.PaperCash + posVal
		acctStr = fmt.Sprintf("paperEquity=%.2f %s (cash=%.2f, invested=%.2f, realizedPnL=%+.2f, trades=%d | %s)",
			paperEq, b.cfg.QuoteAsset, b.state.PaperCash, posVal, b.state.PaperRealizedPnL, b.state.PaperTrades, liveTag)
	} else if balErr != nil {
		logger.Warnf("[DUALMOM] Authenticated %s balance check failed: %v", b.cfg.QuoteAsset, balErr)
	} else {
		acctStr = fmt.Sprintf("equity=%.2f %s (free=%.2f, invested=%.2f)", liveQuote+posVal, b.cfg.QuoteAsset, liveQuote, posVal)
	}

	reg := decision.Regime
	regimeLabel := "RISK-OFF"
	if reg.BearDecoupled {
		regimeLabel = "BEAR-DECOUPLED"
	} else if reg.EMAMultiplier >= 1.0 {
		regimeLabel = "BULL"
	} else if reg.EMAMultiplier > 0 {
		regimeLabel = "TRANSITIONAL"
	}

	logger.Infof(
		"[DUALMOM] Bar=%s %s | Regime=%s(mult=%.2f, btcState=%s, ADX=%.1f) BTC=%.2f (EMA30d=%.2f EMA100d=%.2f) held=%d rebal=%d/%d targetExp=%.1f%% selected=%v",
		barTime.Format("2006-01-02 15:04Z"),
		acctStr,
		regimeLabel, reg.Multiplier, reg.BTCMarketState.String(), reg.BTCADX,
		reg.BTCClose, reg.EMAFast, reg.EMASlow,
		len(b.state.Positions), barsSinceRebal, b.cfg.RebalanceEveryBars,
		decision.TotalExposure*100, decision.Selected,
	)

	if len(decision.Rankings) > 0 {
		limit := 5
		if len(decision.Rankings) < limit {
			limit = len(decision.Rankings)
		}
		parts := make([]string, 0, limit)
		for i := 0; i < limit; i++ {
			r := decision.Rankings[i]
			parts = append(parts, fmt.Sprintf("%s(%s,ret=%+.1f%%,elig=%t)", r.Symbol, r.MarketState.String(), r.BlendedRet*100, r.Eligible))
		}
		logger.Infof("[DUALMOM] Top universe states: %s", strings.Join(parts, " | "))
	}

	if decision.EmergencyExit && reg.BTCClose > 0 && reg.EMAFast > 0 && reg.EMASlow > 0 {
		fastTrigger := reg.EMAFast * (1.0 + b.cfg.BTCHysteresis)
		slowTrigger := reg.EMASlow * (1.0 + b.cfg.BTCHysteresis)
		distFast := (fastTrigger/reg.BTCClose - 1.0) * 100.0
		distSlow := (slowTrigger/reg.BTCClose - 1.0) * 100.0
		logger.Infof(
			"[DUALMOM] Staying 100%% %s | Entry triggers: 50%% bull at BTC >= %.2f (%+.1f%%), 100%% bull at BTC >= %.2f (%+.1f%%), or decoupled leaders when BTC enters RangeBound/Transitional",
			b.cfg.QuoteAsset, fastTrigger, distFast, slowTrigger, distSlow,
		)
	}
}

func (b *PortfolioMomentumBot) baseAssetOf(symbol string) string {
	return strings.TrimSuffix(strings.ToUpper(symbol), strings.ToUpper(b.cfg.QuoteAsset))
}

func (b *PortfolioMomentumBot) sellableBalance(symbol string, trackedQty float64) float64 {
	if b.cfg.DryRun {
		return trackedQty
	}
	base := b.baseAssetOf(symbol)
	bal, err := b.exchange.GetBalance(base)
	if err != nil {
		logger.Warnf("[DUALMOM] GetBalance(%s) failed, falling back to tracked qty %.8f: %v", base, trackedQty, err)
		return trackedQty
	}
	reserve := b.cfg.ReserveAssets[base]
	avail := bal - reserve
	if avail < 0 {
		return 0
	}
	// Never sell more than the bot's own tracked position (protects any manual long-term stack).
	if trackedQty > 0 && avail > trackedQty {
		return trackedQty
	}
	return avail
}

func (b *PortfolioMomentumBot) reconcileBalances(closedCandles map[string][]models.CandleStick) {
	if b.cfg.DryRun {
		return
	}
	for sym, pos := range b.state.Positions {
		if pos == nil {
			delete(b.state.Positions, sym)
			continue
		}
		base := b.baseAssetOf(sym)
		bal, err := b.exchange.GetBalance(base)
		if err != nil {
			continue
		}
		avail := bal - b.cfg.ReserveAssets[base]
		if avail < 0 {
			avail = 0
		}
		px := lastClosePrice(closedCandles[sym])
		if avail <= 0 || (px > 0 && avail*px < 2.0) {
			logger.Infof("[DUALMOM] Reconcile: %s balance is dust/zero (avail=%.8f) -> removing from managed positions", sym, avail)
			delete(b.state.Positions, sym)
			continue
		}
		if avail < pos.Qty*0.99 {
			logger.Infof("[DUALMOM] Reconcile: adjusting %s tracked qty %.8f -> %.8f", sym, pos.Qty, avail)
			frac := avail / pos.Qty
			pos.Qty = avail
			pos.CostBasis *= frac
		}
	}
}

func lastClosePrice(candles []models.CandleStick) float64 {
	if len(candles) == 0 {
		return 0
	}
	return candles[len(candles)-1].Close
}

func (b *PortfolioMomentumBot) currentPrice(symbol string, closedCandles map[string][]models.CandleStick) float64 {
	if px, err := b.exchange.GetCurrentPrice(symbol); err == nil && px > 0 && !math.IsNaN(px) {
		return px
	}
	return lastClosePrice(closedCandles[symbol])
}

func (b *PortfolioMomentumBot) executeRebalance(
	targetWeights map[string]float64,
	closedCandles map[string][]models.CandleStick,
	now time.Time,
	reason string,
) {
	// Step 1: Sell exited positions completely to free quote balance first.
	heldSyms := make([]string, 0, len(b.state.Positions))
	for sym := range b.state.Positions {
		heldSyms = append(heldSyms, sym)
	}
	sort.Strings(heldSyms)

	for _, sym := range heldSyms {
		if w, keep := targetWeights[sym]; keep && w > 0 {
			continue
		}
		pos := b.state.Positions[sym]
		qty := b.sellableBalance(sym, pos.Qty)
		px := b.currentPrice(sym, closedCandles)
		if qty <= 0 || px <= 0 || qty*px < b.cfg.MinOrderNotional {
			logger.Infof("[DUALMOM] Skipping exit sell for %s (notional %.2f < %.2f); clearing slot", sym, qty*px, b.cfg.MinOrderNotional)
			delete(b.state.Positions, sym)
			continue
		}
		b.executeSell(sym, pos, qty, px, now, reason, true)
	}

	// Step 2: Compute total equity (free quote + remaining managed holdings).
	var freeQuote float64
	if b.cfg.DryRun {
		freeQuote = b.state.PaperCash
	} else {
		var err error
		freeQuote, err = b.exchange.GetBalance(b.cfg.QuoteAsset)
		if err != nil {
			logger.Errorf("[DUALMOM] Failed to fetch %s balance: %v", b.cfg.QuoteAsset, err)
			return
		}
	}
	totalEquity := freeQuote
	prices := make(map[string]float64, len(targetWeights)+len(b.state.Positions))
	for sym, pos := range b.state.Positions {
		px := b.currentPrice(sym, closedCandles)
		prices[sym] = px
		if px > 0 {
			totalEquity += pos.Qty * px
		}
	}
	for sym := range targetWeights {
		if _, ok := prices[sym]; !ok {
			prices[sym] = b.currentPrice(sym, closedCandles)
		}
	}

	logger.Infof("[DUALMOM] Rebalance equity=%.2f %s (free=%.2f %s, targets=%d)", totalEquity, b.cfg.QuoteAsset, freeQuote, b.cfg.QuoteAsset, len(targetWeights))
	if totalEquity < b.cfg.MinOrderNotional {
		logger.Warnf("[DUALMOM] Total equity %.2f %s below minimum order notional %.2f", totalEquity, b.cfg.QuoteAsset, b.cfg.MinOrderNotional)
		return
	}

	targetSyms := make([]string, 0, len(targetWeights))
	for sym, w := range targetWeights {
		if w > 0 {
			targetSyms = append(targetSyms, sym)
		}
	}
	sort.Strings(targetSyms)

	// Step 3: Trim significantly overweight existing holdings.
	for _, sym := range targetSyms {
		pos, held := b.state.Positions[sym]
		if !held || pos == nil {
			continue
		}
		px := prices[sym]
		if px <= 0 {
			continue
		}
		targetVal := totalEquity * targetWeights[sym]
		curVal := pos.Qty * px
		if curVal > targetVal*(1.0+b.cfg.MinRebalDrift) && (curVal-targetVal) >= b.cfg.MinRebalDelta {
			trimQty := (curVal - targetVal) / px
			avail := b.sellableBalance(sym, pos.Qty)
			if trimQty > avail {
				trimQty = avail
			}
			if trimQty*px >= b.cfg.MinOrderNotional {
				b.executeSell(sym, pos, trimQty, px, now, "VOL_TRIM", false)
			}
		}
	}

	// Refresh free quote after trims.
	if b.cfg.DryRun {
		freeQuote = b.state.PaperCash
	} else if refreshed, rerr := b.exchange.GetBalance(b.cfg.QuoteAsset); rerr == nil {
		freeQuote = refreshed
	}

	// Step 4: Buy new target holdings or top up significantly underweight holdings.
	for _, sym := range targetSyms {
		px := prices[sym]
		if px <= 0 {
			continue
		}
		targetVal := totalEquity * targetWeights[sym]
		pos, held := b.state.Positions[sym]
		var spend float64
		if !held || pos == nil {
			spend = math.Min(targetVal, freeQuote*0.992)
			if spend < b.cfg.MinOrderNotional {
				logger.Infof("[DUALMOM] Skipping new buy %s: target=%.2f free=%.2f < min=%.2f", sym, targetVal, freeQuote, b.cfg.MinOrderNotional)
				continue
			}
		} else {
			curVal := pos.Qty * px
			if targetVal > curVal*(1.0+b.cfg.MinRebalDrift) && (targetVal-curVal) >= b.cfg.MinRebalDelta {
				spend = math.Min(targetVal-curVal, freeQuote*0.992)
				if spend < b.cfg.MinOrderNotional {
					continue
				}
			} else {
				continue
			}
		}

		spent := b.executeBuy(sym, spend, px, now, reason)
		if spent > 0 {
			freeQuote -= spent
			if freeQuote < 0 {
				freeQuote = 0
			}
		}
	}
}

func (b *PortfolioMomentumBot) executeBuy(symbol string, spendQuote, estPrice float64, now time.Time, reason string) float64 {
	qty := spendQuote / estPrice
	if qty <= 0 || math.IsNaN(qty) || math.IsInf(qty, 0) {
		return 0
	}

	if b.cfg.DryRun {
		fee := spendQuote * dryRunFeeRate
		netSpend := spendQuote - fee
		netQty := netSpend / estPrice
		b.state.PaperCash -= spendQuote
		if b.state.PaperCash < 0 {
			b.state.PaperCash = 0
		}
		logger.Infof("[DUALMOM DRY-RUN] PAPER BUY %s qty=%.6f (~%.2f %s @ %.4f, simFee=%.2f) reason=%s", symbol, netQty, spendQuote, b.cfg.QuoteAsset, estPrice, fee, reason)
		b.recordBuyPosition(symbol, netQty, estPrice, spendQuote, 0, now)
		return spendQuote
	}

	qtyStr := strconv.FormatFloat(qty, 'f', 8, 64)
	orderID, avgPrice, err := b.exchange.CreateMarketOrder(symbol, "BUY", qtyStr)
	if err != nil {
		logger.Errorf("[DUALMOM] BUY %s failed (qty=%s ~%.2f %s): %v", symbol, qtyStr, spendQuote, b.cfg.QuoteAsset, err)
		return 0
	}
	if avgPrice <= 0 {
		avgPrice = estPrice
	}
	actualSpend := qty * avgPrice
	logger.Infof("[DUALMOM] FILLED BUY %s orderID=%d qty=%.6f avgPrice=%.4f (~%.2f %s) reason=%s", symbol, orderID, qty, avgPrice, actualSpend, b.cfg.QuoteAsset, reason)

	b.recordBuyPosition(symbol, qty, avgPrice, actualSpend, orderID, now)
	if sqlite.SQLiteDB.DB != nil {
		_ = sqlite.SQLiteDB.LogTrade(symbol, "BUY", qty, avgPrice)
		_ = sqlite.SQLiteDB.LogActiveTrade(symbol, avgPrice, qty, orderID, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0)
	}
	return actualSpend
}

func (b *PortfolioMomentumBot) recordBuyPosition(symbol string, qty, fillPrice, costBasis float64, orderID int64, now time.Time) {
	existing, ok := b.state.Positions[symbol]
	if !ok || existing == nil {
		b.state.Positions[symbol] = &ManagedPosition{
			Symbol:     symbol,
			BaseAsset:  b.baseAssetOf(symbol),
			Qty:        qty,
			EntryPrice: fillPrice,
			CostBasis:  costBasis,
			EntryTime:  now.UTC(),
			OrderID:    orderID,
		}
		return
	}
	newQty := existing.Qty + qty
	newCost := existing.CostBasis + costBasis
	if newQty > 0 {
		existing.EntryPrice = newCost / newQty
	}
	existing.Qty = newQty
	existing.CostBasis = newCost
	if orderID != 0 {
		existing.OrderID = orderID
	}
}

func (b *PortfolioMomentumBot) executeSell(symbol string, pos *ManagedPosition, sellQty, estPrice float64, now time.Time, reason string, fullExit bool) {
	if sellQty <= 0 || math.IsNaN(sellQty) || math.IsInf(sellQty, 0) {
		return
	}

	avgPrice := estPrice
	var orderID int64
	if b.cfg.DryRun {
		logger.Infof("[DUALMOM DRY-RUN] SELL %s qty=%.6f (~%.2f %s @ ~%.4f) full=%t reason=%s", symbol, sellQty, sellQty*estPrice, b.cfg.QuoteAsset, estPrice, fullExit, reason)
	} else {
		qtyStr := strconv.FormatFloat(sellQty, 'f', 8, 64)
		var err error
		orderID, avgPrice, err = b.exchange.CreateMarketOrder(symbol, "SELL", qtyStr)
		if err != nil {
			logger.Errorf("[DUALMOM] SELL %s failed (qty=%s): %v", symbol, qtyStr, err)
			return
		}
		if avgPrice <= 0 {
			avgPrice = estPrice
		}
		logger.Infof("[DUALMOM] FILLED SELL %s orderID=%d qty=%.6f avgPrice=%.4f (~%.2f %s) full=%t reason=%s", symbol, orderID, sellQty, avgPrice, sellQty*avgPrice, b.cfg.QuoteAsset, fullExit, reason)
	}

	frac := 1.0
	if !fullExit && pos.Qty > 0 {
		frac = math.Min(1.0, sellQty/pos.Qty)
	}
	costPart := pos.CostBasis * frac
	grossProceeds := sellQty * avgPrice
	netProceeds := grossProceeds
	if b.cfg.DryRun {
		simFee := grossProceeds * dryRunFeeRate
		netProceeds = grossProceeds - simFee
		b.state.PaperCash += netProceeds
		b.state.PaperRealizedPnL += netProceeds - costPart
		b.state.PaperTrades++
	}
	pnl := netProceeds - costPart
	retPct := 0.0
	if costPart > 0 {
		retPct = pnl / costPart * 100.0
	}
	logger.Infof("[DUALMOM] CLOSED %s pnl=%+.2f %s (%+.2f%%) reason=%s", symbol, pnl, b.cfg.QuoteAsset, retPct, reason)

	if !b.cfg.DryRun && sqlite.SQLiteDB.DB != nil {
		_ = sqlite.SQLiteDB.LogTrade(symbol, "SELL", sellQty, avgPrice)
		_ = sqlite.SQLiteDB.LogCompletedTrade(
			symbol, pos.EntryPrice, avgPrice, sellQty, pnl,
			0, 0, 0, 0, 0, 0, 0, 0, 0, 0,
			pos.EntryTime.Unix(), orderID,
		)
		if fullExit {
			if active, aerr := sqlite.SQLiteDB.GetActiveTrades(symbol); aerr == nil {
				for _, tr := range active {
					_ = sqlite.SQLiteDB.RemoveActiveTrade(tr.ID)
				}
			}
		}
	}

	if fullExit || sellQty >= pos.Qty*0.99 {
		delete(b.state.Positions, symbol)
	} else {
		pos.Qty -= sellQty
		pos.CostBasis -= costPart
	}
}

func (b *PortfolioMomentumBot) loadState() error {
	data, err := os.ReadFile(b.statePath)
	if err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		return err
	}
	var st PortfolioMomentumState
	if err := json.Unmarshal(data, &st); err != nil {
		return err
	}
	if st.Positions == nil {
		st.Positions = make(map[string]*ManagedPosition)
	}
	b.state = st
	return nil
}

func (b *PortfolioMomentumBot) saveState() error {
	dir := filepath.Dir(b.statePath)
	if dir != "" && dir != "." {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			return err
		}
	}
	data, err := json.MarshalIndent(b.state, "", "  ")
	if err != nil {
		return err
	}
	tmp := b.statePath + ".tmp"
	if err := os.WriteFile(tmp, data, 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, b.statePath)
}

// SnapshotState returns a copy of current persisted state (useful for tests/diagnostics).
func (b *PortfolioMomentumBot) SnapshotState() PortfolioMomentumState {
	b.mu.Lock()
	defer b.mu.Unlock()
	cp := PortfolioMomentumState{
		LastEvaluatedBar: b.state.LastEvaluatedBar,
		LastRebalanceBar: b.state.LastRebalanceBar,
		Positions:        make(map[string]*ManagedPosition, len(b.state.Positions)),
		PaperCash:        b.state.PaperCash,
		PaperInitialized: b.state.PaperInitialized,
		PaperRealizedPnL: b.state.PaperRealizedPnL,
		PaperTrades:      b.state.PaperTrades,
	}
	for k, v := range b.state.Positions {
		if v != nil {
			posCopy := *v
			cp.Positions[k] = &posCopy
		}
	}
	return cp
}
