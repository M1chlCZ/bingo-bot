package backtest

import (
	"fmt"
	"io"
	"time"

	"github.com/M1chlCZ/bingo-bot/interfaces"
	"github.com/M1chlCZ/bingo-bot/models"
	"github.com/M1chlCZ/bingo-bot/strategies"
)

// SentimentComparison holds two runs over the same candles: the strategy as it is, and the same strategy behind a
// SentimentVeto.
type SentimentComparison struct {
	Baseline *BacktestResult
	WithVeto *BacktestResult
}

// RunSentimentComparison runs newStrategy twice over the same candles, the second time wrapped in a SentimentVeto with
// the given gate. newStrategy must return a fresh strategy on every call, because strategies keep state between bars.
func RunSentimentComparison(symbol, interval string, candles []models.CandleStick, newStrategy func() interfaces.Strategy, gate interfaces.SentimentGate, startTime, endTime time.Time, initialBalance float64) (*SentimentComparison, error) {
	baseline, err := RunBacktestOnCandles(symbol, interval, candles, newStrategy(), startTime, endTime, initialBalance)
	if err != nil {
		return nil, fmt.Errorf("baseline: %w", err)
	}
	withVeto, err := RunBacktestOnCandles(symbol, interval, candles, strategies.NewSentimentVeto(newStrategy(), gate), startTime, endTime, initialBalance)
	if err != nil {
		return nil, fmt.Errorf("with veto: %w", err)
	}
	return &SentimentComparison{Baseline: baseline, WithVeto: withVeto}, nil
}

// WriteTable prints the two runs side by side as a Markdown table.
func (c *SentimentComparison) WriteTable(w io.Writer) {
	row := func(name, format string, baseline, withVeto any) {
		fmt.Fprintf(w, "| %s | "+format+" | "+format+" |\n", name, baseline, withVeto)
	}
	fmt.Fprintln(w, "| | Baseline | With veto |")
	fmt.Fprintln(w, "|---|---|---|")
	row("Entries (buys)", "%d", c.Baseline.Entries, c.WithVeto.Entries)
	row("Entries vetoed", "%d", c.Baseline.VetoedEntries, c.WithVeto.VetoedEntries)
	row("Closed trades", "%d", c.Baseline.WinningTrades+c.Baseline.LosingTrades+c.Baseline.BreakEvenTrades, c.WithVeto.WinningTrades+c.WithVeto.LosingTrades+c.WithVeto.BreakEvenTrades)
	row("Net return after fees", "%.2f%%", c.Baseline.PercentageReturn, c.WithVeto.PercentageReturn)
	row("Max drawdown", "%.2f%%", c.Baseline.MaxDrawdown, c.WithVeto.MaxDrawdown)
	row("Profit factor", "%.2f", c.Baseline.ProfitFactor, c.WithVeto.ProfitFactor)
	row("Win rate", "%.1f%%", c.Baseline.WinRate, c.WithVeto.WinRate)
}
