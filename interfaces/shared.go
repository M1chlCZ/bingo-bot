package interfaces

import (
	"github.com/M1chlCZ/bingo-bot/models"

	"github.com/adshao/go-binance/v2"
	"time"
)

type Exchange interface {
	FetchCandles(symbol string, interval string, limit int) ([]models.CandleStick, error)

	CreateOrder(symbol, orderType, side string, amount float64) error

	CreateLimitOrder(symbol, side, quantity, price string) (int64, error)

	CreateStopLossLimitOrder(symbol, side, quantity, price, stopLoss string) (int64, error)

	MonitorOrder(symbol string, orderID int64) (bool, error)

	CancelOrder(symbol string, orderID int64) error

	GetBalance(asset string) (float64, error)
}

type Strategy interface {
	Calculate(candles []models.CandleStick, pair string, marketState models.MarketState, pendingCoolDown time.Duration) (int, error)

	GetCandleInterval() string

	Clone() Strategy

	GetMarketState() models.MarketState
}

type ExchangeClient interface {
	AddTradingPair(pair models.TradingPair) error

	GetCurrentPrice(symbol string) (float64, error)

	FetchCandles(symbol, interval string, limit int, priority bool) ([]models.CandleStick, error)

	GetBalance(asset string) (float64, error)

	CreateOrder(symbol, orderType, side string, amount string) (float64, error)

	CreateMarketOrder(symbol, side, quantity string) (int64, float64, error)

	IsTickerTooNew(symbol string) (bool, error)

	GetTradingPairs() map[string]*models.TradingPair

	FetchMarkets(tickers []string, excludedMarkets []string, excludedTradingPairs []models.TradingPair) ([]models.TradingPair, error)

	FetchActiveTrades(symbol string) ([]*binance.TradeV3, error)

	FetchHistoricalCandles(symbol string, interval string, startTime, endTime time.Time, limit int) ([]models.CandleStick, error)
}

// SentimentGate lets a strategy ask whether a new entry is allowed right now. It only ever answers about entries:
// callers must not use it to hold back an exit. at is the time of the candle the decision is made on; an implementation
// reads only data that was complete before that moment. A gate that has no data for the pair or the day must allow.
type SentimentGate interface {
	BlocksEntry(pair string, at time.Time) (blocked bool, reason string)
}
