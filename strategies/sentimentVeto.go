package strategies

import (
	"sync/atomic"
	"time"

	"github.com/M1chlCZ/bingo-bot/interfaces"
	"github.com/M1chlCZ/bingo-bot/logger"
	"github.com/M1chlCZ/bingo-bot/models"
)

// SentimentVeto wraps a Strategy and turns its buy signals into holds on days a SentimentGate blocks. It never touches
// a sell or a hold, and it makes no network calls: the gate is injected and answers from data it already has. Without a
// gate the wrapper returns exactly what the wrapped strategy returns.
type SentimentVeto struct {
	Inner interfaces.Strategy
	Gate  interfaces.SentimentGate

	vetoed *atomic.Int64
}

// NewSentimentVeto wraps inner. A nil gate is allowed and means no veto.
func NewSentimentVeto(inner interfaces.Strategy, gate interfaces.SentimentGate) *SentimentVeto {
	return &SentimentVeto{Inner: inner, Gate: gate, vetoed: new(atomic.Int64)}
}

// Vetoed is how many buy signals the gate has turned into holds, across clones.
func (v *SentimentVeto) Vetoed() int64 {
	if v.vetoed == nil {
		return 0
	}
	return v.vetoed.Load()
}

func (v *SentimentVeto) Calculate(candles []models.CandleStick, pair string, marketState models.MarketState, pendingCoolDown time.Duration) (int, error) {
	signal, err := v.Inner.Calculate(candles, pair, marketState, pendingCoolDown)
	if err != nil || signal <= 0 || v.Gate == nil || len(candles) == 0 {
		return signal, err
	}

	blocked, reason := v.Gate.BlocksEntry(pair, candles[len(candles)-1].Timestamp)
	if !blocked {
		return signal, nil
	}

	if v.vetoed != nil {
		v.vetoed.Add(1)
	}
	logger.Infof("[SENTIMENT VETO] %s => no new entry (%s)", pair, reason)
	return 0, nil
}

func (v *SentimentVeto) GetCandleInterval() string {
	return v.Inner.GetCandleInterval()
}

func (v *SentimentVeto) Clone() interfaces.Strategy {
	return &SentimentVeto{Inner: v.Inner.Clone(), Gate: v.Gate, vetoed: v.vetoed}
}

func (v *SentimentVeto) GetMarketState() models.MarketState {
	return v.Inner.GetMarketState()
}
