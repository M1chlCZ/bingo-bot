# Backtesting Guide

This guide explains how to use the backtesting functionality to evaluate trading strategies using historical data from Binance.

## Overview

The backtesting framework allows you to:

1. Fetch historical data from Binance
2. Run backtests using the fetched data
3. Analyze the performance of trading strategies

## Prerequisites

- Binance API key and secret (for fetching historical data)
- Go installed on your system
- The Binance trading bot repository cloned to your local machine

## Fetching Historical Data

Before running a backtest, you need to fetch historical data from Binance. You can do this using the `fetch-data` command:

```bash
make fetch-data SYMBOL=BTCUSDT INTERVAL=1h START=2022-01-01 END=2022-12-31 API_KEY=your_api_key API_SECRET=your_api_secret
```

Parameters:
- `SYMBOL`: The trading pair symbol (e.g., BTCUSDT)
- `INTERVAL`: The candle interval (e.g., 1m, 5m, 15m, 1h, 4h, 1d)
- `START`: The start date in YYYY-MM-DD format
- `END`: The end date in YYYY-MM-DD format
- `API_KEY`: Your Binance API key
- `API_SECRET`: Your Binance API secret

If you don't specify a start date, it defaults to 1 year ago. If you don't specify an end date, it defaults to today.

The fetched data is stored in the `data` directory in JSON format.

## Running a Backtest

After fetching historical data, you can run a backtest using the `run-backtest` command:

```bash
make run-backtest SYMBOL=BTCUSDT INTERVAL=1h STRATEGY=compound START=2022-01-01 END=2022-12-31 BALANCE=10000.0
```

Parameters:
- `SYMBOL`: The trading pair symbol (e.g., BTCUSDT)
- `INTERVAL`: The candle interval (e.g., 1m, 5m, 15m, 1h, 4h, 1d)
- `STRATEGY`: The strategy to use (`compound` or `spike-detection`)
- `START`: The start date in YYYY-MM-DD format
- `END`: The end date in YYYY-MM-DD format
- `BALANCE`: The initial balance for the backtest

If you don't specify a start date, it defaults to 6 months ago. If you don't specify an end date, it defaults to today.

## Backtest Results

The backtest results include:

- Starting and ending balance
- Total return percentage
- Number of trades (total, winning, losing, break-even)
- Win rate
- Average profit and loss
- Largest profit and loss
- Profit factor
- Final balances for each asset
- Transaction summary

## Comparing a run with and without a sentiment veto

The `-sentiment-csv` flag runs the same strategy twice on the same candles: once as it is, and once with a veto that blocks new entries on days when the crowd mood looks bad. Exits are never blocked. The result is a small table with both runs side by side.

```bash
bingo-bot run-backtest -symbol=BTCUSDT -strategy=spike-detection -interval=1h -start=2026-01-01 -end=2026-12-01 -balance=10000 -sentiment-csv=sentiment.csv
```

The CSV has one row per pair and day. A blank cell means there is no reading for that day:

```
pair,date,index,mentions
BTCUSDT,2026-01-01,52,1840
BTCUSDT,2026-01-02,,1710
```

How it works:

- A candle on day D only sees the readings of day D-1 and earlier. Today's reading is never used, so the test does not look into the future.
- The veto blocks a new entry when yesterday's mentions are at least twice the average of the previous 14 days and yesterday's index is 35 or lower. Both numbers are defaults in `sentiment/mood_gate.go`.
- If a day is missing, or there are fewer than 7 earlier days, the entry passes through.
- Strategies do not make network calls. The gate is a small interface (`interfaces.SentimentGate`), and the CSV provider is one way to fill it.

## Example Workflow

1. Fetch historical data for BTCUSDT with 1-hour candles for the year 2022:

```bash
make fetch-data SYMBOL=BTCUSDT INTERVAL=1h START=2022-01-01 END=2022-12-31 API_KEY=your_api_key API_SECRET=your_api_secret
```

2. Run a backtest using the compound strategy:

```bash
make run-backtest SYMBOL=BTCUSDT INTERVAL=1h STRATEGY=compound START=2022-01-01 END=2022-12-31 BALANCE=10000.0
```

3. Analyze the results to evaluate the strategy's performance.

## Adding New Strategies

To add a new strategy for backtesting, you need to:

1. Implement the strategy in the `strategies` package
2. Update the `RunBacktestCmd` function in `backtest/cmd.go` to include your new strategy

## Limitations

- The backtesting framework uses historical data and may not perfectly simulate real-world trading conditions
- Transaction fees are simulated but may not exactly match actual exchange fees
- Market impact (slippage) is not simulated
- The framework assumes you can always execute trades at the close price of each candle