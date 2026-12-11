package backtest

import (
	"bytes"
	"math"
	"strings"
	"testing"
	"time"

	"github.com/M1chlCZ/bingo-bot/interfaces"
	"github.com/M1chlCZ/bingo-bot/models"
	"github.com/M1chlCZ/bingo-bot/strategies"
)

// spikeSeries is 1h candles of a quiet market with one big up candle at spikeAt, followed by falling candles.
func spikeSeries(total, spikeAt int) []models.CandleStick {
	start := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	price := 100.0
	candles := make([]models.CandleStick, 0, total)
	for i := 0; i < total; i++ {
		open := price
		var closePrice, high, low float64
		switch {
		case i == spikeAt:
			closePrice, high, low = open+9, open+10, open-0.5
		case i > spikeAt && i < spikeAt+6:
			closePrice, high, low = open-1, open+0.2, open-1.2
		case i%2 == 0:
			closePrice, high, low = open+0.1, open+0.5, open-0.5
		default:
			closePrice, high, low = open-0.1, open+0.5, open-0.5
		}
		candles = append(candles, models.CandleStick{
			Timestamp: start.Add(time.Duration(i) * time.Hour),
			Open:      open, High: high, Low: low, Close: closePrice, Volume: 10,
		})
		price = closePrice
	}
	return candles
}

func newSpike() interfaces.Strategy {
	return &strategies.SpikeStrategy{AvgPeriod: 20, VolumeThreshold: 0}
}

func runSeries(t *testing.T, strategy interfaces.Strategy, candles []models.CandleStick) *BacktestResult {
	t.Helper()
	result, err := RunBacktestOnCandles("TESTUSDT", "1h", candles, strategy, candles[0].Timestamp, candles[len(candles)-1].Timestamp, 10000)
	if err != nil {
		t.Fatal(err)
	}
	return result
}

type blockEverything struct{}

func (blockEverything) BlocksEntry(string, time.Time) (bool, string) { return true, "blocked in test" }

func TestRunnerBuysWithTheAmountItSizedInTheQuoteCurrency(t *testing.T) {
	result := runSeries(t, newSpike(), spikeSeries(320, 300))
	if result.Entries == 0 {
		t.Fatal("a spike candle after the warmup must produce a buy; the amount in USDT was once passed as a quantity of the coin and every buy failed")
	}
	if result.Entries != len(result.Transactions)-result.WinningTrades-result.LosingTrades-result.BreakEvenTrades && result.Entries < 1 {
		t.Fatal("entries count the buys")
	}
}

func TestEndingBalanceIsCashPlusPositionsAtTheLastPrice(t *testing.T) {
	candles := spikeSeries(320, 300)
	// Keep the buy but give the exit no chance: the run ends on the spike candle.
	result := runSeries(t, newSpike(), candles[:301])
	if result.Entries == 0 {
		t.Fatal("setup: the run must hold a position at the end")
	}
	usdt := result.FinalBalances["USDT"]
	coin := result.FinalBalances["TEST"]
	last := candles[300].Close
	if coin <= 0 {
		t.Fatalf("setup: expected a position at the end, got %v", result.FinalBalances)
	}
	want := usdt + coin*last
	if math.Abs(result.EndingBalance-want) > 1e-6 {
		t.Fatalf("ending balance %.4f, want cash plus position %.4f", result.EndingBalance, want)
	}
	if math.Abs(result.EndingBalance-(usdt+coin)) < 1 {
		t.Fatal("quantity of the coin must not be added to the cash")
	}
}

func TestMaxDrawdownFollowsTheMarkedEquity(t *testing.T) {
	result := runSeries(t, newSpike(), spikeSeries(320, 300))
	if result.MaxDrawdown <= 0 {
		t.Fatalf("buying a spike that then falls must show a drawdown, got %.4f", result.MaxDrawdown)
	}
	if result.MaxDrawdown >= 100 {
		t.Fatalf("a drawdown is a percentage below 100, got %.4f", result.MaxDrawdown)
	}
}

func TestVetoRunBuysNothingWhenTheGateBlocksEveryEntryAndCountsTheVetoes(t *testing.T) {
	candles := spikeSeries(320, 300)
	comparison, err := RunSentimentComparison("TESTUSDT", "1h", candles, newSpike, blockEverything{}, candles[0].Timestamp, candles[len(candles)-1].Timestamp, 10000)
	if err != nil {
		t.Fatal(err)
	}
	if comparison.Baseline.Entries == 0 || comparison.Baseline.VetoedEntries != 0 {
		t.Fatalf("the baseline buys and vetoes nothing: %+v", comparison.Baseline)
	}
	if comparison.WithVeto.Entries != 0 {
		t.Fatalf("a gate that blocks everything leaves no entry, got %d", comparison.WithVeto.Entries)
	}
	if comparison.WithVeto.VetoedEntries == 0 {
		t.Fatal("the vetoed buys must be counted")
	}
	if comparison.WithVeto.PercentageReturn != 0 {
		t.Fatalf("no trade, no return, got %.4f", comparison.WithVeto.PercentageReturn)
	}
}

func TestComparisonWithoutAGateMatchesTheBaseline(t *testing.T) {
	candles := spikeSeries(320, 300)
	comparison, err := RunSentimentComparison("TESTUSDT", "1h", candles, newSpike, nil, candles[0].Timestamp, candles[len(candles)-1].Timestamp, 10000)
	if err != nil {
		t.Fatal(err)
	}
	if comparison.Baseline.Entries != comparison.WithVeto.Entries ||
		comparison.Baseline.PercentageReturn != comparison.WithVeto.PercentageReturn ||
		comparison.Baseline.MaxDrawdown != comparison.WithVeto.MaxDrawdown {
		t.Fatalf("no gate must change nothing:\nbaseline %+v\nveto %+v", comparison.Baseline, comparison.WithVeto)
	}
}

func TestComparisonTableListsTheAskedMetrics(t *testing.T) {
	candles := spikeSeries(320, 300)
	comparison, err := RunSentimentComparison("TESTUSDT", "1h", candles, newSpike, blockEverything{}, candles[0].Timestamp, candles[len(candles)-1].Timestamp, 10000)
	if err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	comparison.WriteTable(&out)
	for _, want := range []string{"Baseline", "With veto", "Entries (buys)", "Entries vetoed", "Net return after fees", "Max drawdown", "Profit factor"} {
		if !strings.Contains(out.String(), want) {
			t.Errorf("table lacks %q:\n%s", want, out.String())
		}
	}
}
