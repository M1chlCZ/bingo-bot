package strategies

import (
	"errors"
	"testing"
	"time"

	"github.com/M1chlCZ/bingo-bot/interfaces"
	"github.com/M1chlCZ/bingo-bot/models"
)

type scriptedStrategy struct {
	signal int
	err    error
	calls  int
}

func (s *scriptedStrategy) Calculate([]models.CandleStick, string, models.MarketState, time.Duration) (int, error) {
	s.calls++
	return s.signal, s.err
}
func (s *scriptedStrategy) GetCandleInterval() string          { return "4h" }
func (s *scriptedStrategy) Clone() interfaces.Strategy         { c := *s; return &c }
func (s *scriptedStrategy) GetMarketState() models.MarketState { return models.Default }

type fixedGate struct {
	blocked bool
	seen    []time.Time
}

func (g *fixedGate) BlocksEntry(_ string, at time.Time) (bool, string) {
	g.seen = append(g.seen, at)
	return g.blocked, "test reason"
}

func candlesAt(times ...time.Time) []models.CandleStick {
	list := make([]models.CandleStick, 0, len(times))
	for _, at := range times {
		list = append(list, models.CandleStick{Timestamp: at, Close: 100})
	}
	return list
}

var bar = time.Date(2026, 12, 10, 8, 0, 0, 0, time.UTC)

func TestVetoTurnsABuyIntoAHoldWhenTheGateBlocks(t *testing.T) {
	veto := NewSentimentVeto(&scriptedStrategy{signal: 1}, &fixedGate{blocked: true})
	signal, err := veto.Calculate(candlesAt(bar.Add(-4*time.Hour), bar), "BTCUSDT", models.Default, 0)
	if err != nil || signal != 0 {
		t.Fatalf("want a hold, got %d %v", signal, err)
	}
	if veto.Vetoed() != 1 {
		t.Fatalf("want 1 veto counted, got %d", veto.Vetoed())
	}
}

func TestVetoNeverTouchesExitsOrHolds(t *testing.T) {
	for _, signal := range []int{-2, -1, 0} {
		gate := &fixedGate{blocked: true}
		veto := NewSentimentVeto(&scriptedStrategy{signal: signal}, gate)
		got, err := veto.Calculate(candlesAt(bar), "BTCUSDT", models.Default, 0)
		if err != nil || got != signal {
			t.Fatalf("signal %d must pass unchanged, got %d %v", signal, got, err)
		}
		if len(gate.seen) != 0 {
			t.Fatalf("the gate must not even be asked about signal %d", signal)
		}
		if veto.Vetoed() != 0 {
			t.Fatalf("nothing vetoed for signal %d", signal)
		}
	}
}

func TestVetoPassesABuyWhenTheGateAllows(t *testing.T) {
	veto := NewSentimentVeto(&scriptedStrategy{signal: 1}, &fixedGate{blocked: false})
	if got, _ := veto.Calculate(candlesAt(bar), "BTCUSDT", models.Default, 0); got != 1 {
		t.Fatalf("want the buy, got %d", got)
	}
	if veto.Vetoed() != 0 {
		t.Fatal("nothing vetoed")
	}
}

func TestVetoWithoutAGateBehavesLikeTheWrappedStrategy(t *testing.T) {
	inner := &scriptedStrategy{signal: 1}
	veto := NewSentimentVeto(inner, nil)
	if got, err := veto.Calculate(candlesAt(bar), "BTCUSDT", models.Default, 0); got != 1 || err != nil {
		t.Fatalf("want the buy, got %d %v", got, err)
	}
	var typedNil *fixedGate
	if typedNil != nil {
		t.Fatal("setup")
	}
}

func TestVetoKeepsTheWrappedStrategiesError(t *testing.T) {
	boom := errors.New("not enough candles")
	veto := NewSentimentVeto(&scriptedStrategy{signal: 1, err: boom}, &fixedGate{blocked: true})
	if _, err := veto.Calculate(candlesAt(bar), "BTCUSDT", models.Default, 0); !errors.Is(err, boom) {
		t.Fatalf("want the error back, got %v", err)
	}
}

func TestVetoAsksTheGateAboutTheTimeOfTheNewestCandle(t *testing.T) {
	gate := &fixedGate{}
	veto := NewSentimentVeto(&scriptedStrategy{signal: 1}, gate)
	older := bar.Add(-24 * time.Hour)
	_, _ = veto.Calculate(candlesAt(older, bar), "BTCUSDT", models.Default, 0)
	if len(gate.seen) != 1 || !gate.seen[0].Equal(bar) {
		t.Fatalf("want the newest candle time %s, got %v", bar, gate.seen)
	}
}

func TestVetoWithNoCandlesPassesTheSignal(t *testing.T) {
	veto := NewSentimentVeto(&scriptedStrategy{signal: 1}, &fixedGate{blocked: true})
	if got, _ := veto.Calculate(nil, "BTCUSDT", models.Default, 0); got != 1 {
		t.Fatalf("want the signal untouched, got %d", got)
	}
}

func TestVetoDelegatesTheRestOfTheInterface(t *testing.T) {
	veto := NewSentimentVeto(&scriptedStrategy{}, nil)
	if veto.GetCandleInterval() != "4h" || veto.GetMarketState() != models.Default {
		t.Fatal("interval and market state come from the wrapped strategy")
	}
}

func TestCloneKeepsTheGateAndSharesTheCount(t *testing.T) {
	gate := &fixedGate{blocked: true}
	veto := NewSentimentVeto(&scriptedStrategy{signal: 1}, gate)
	clone, ok := veto.Clone().(*SentimentVeto)
	if !ok || clone.Gate != interfaces.SentimentGate(gate) {
		t.Fatal("the clone must be a SentimentVeto with the same gate")
	}
	_, _ = clone.Calculate(candlesAt(bar), "BTCUSDT", models.Default, 0)
	if veto.Vetoed() != 1 {
		t.Fatalf("the count is shared, got %d", veto.Vetoed())
	}
}
