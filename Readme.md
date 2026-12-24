# Bingo-Bot

Bingo-Bot (Binance Go Bot) is an automated spot trading engine and backtesting framework for Binance, written in Go. It is designed around clean, deterministic strategies, regime-aware portfolio allocation, strict zero-lookahead validation, and low-footprint deployment on Linux servers and Raspberry Pi devices.

![Bingo-Bot Preview](https://raw.githubusercontent.com/M1chlCZ/bingo-bot/refs/heads/main/github_assets/screenshot.png)

[![Support me on Ko-fi](https://ko-fi.com/img/githubbutton_sm.svg)](https://ko-fi.com/m1chl)
<a href="https://buymeacoffee.com/xdujifyzvt"><img src="https://cdn.buymeacoffee.com/buttons/v2/default-yellow.png" alt="Buy me a coffee" height="30"></a>

---

## What Changed

The repository recently underwent a major architectural and strategic overhaul focused on net profitability after Binance Spot fees, drawdown control, and simulation-to-live parity:

- **New Default Strategy (`-mode=dualmom`) — All-Regime 4h Volatility-Targeted Dual Momentum:** Replaces high-turnover single-pair scalping (which suffered from fee drag and whipsaws on long-only spot markets) with a disciplined cross-sectional portfolio rotation engine (`strategies/dualmom`, `bot/portfolio_momentum_bot.go`). The original multi-pair `compound` engine remains available behind `-mode=legacy`.
- **Calibrated 5-State `MarketAnalyzer` (`analysis/marketAnalysis.go`):** Fixed two unit-mismatch bugs where raw price-denominated ATR was compared against a percentage volatility threshold and default candle noise filtering (`0.001`) caused high-priced assets such as BTC to be classified as `Chaotic` nearly continuously. All five states (`StronglyTrending`, `Trending`, `Transitional`, `RangeBound`, `Chaotic`) now operate cleanly across assets of any price scale.
- **Built-In Paper Trading Mode (`DRY_RUN=true`):** Simulates full portfolio execution against live Binance candles and prices using a configurable virtual starting balance (`DRY_RUN_BALANCE=500`), charging realistic 0.10% per-side spot fees and persisting paper cash, positions, and realized PnL atomically to disk.
- **Zero-Lookahead Go Portfolio Backtester (`cmd/dualmom-backtest`):** Evaluates strategies strictly on closed bars with next-bar open execution, explicit fee/slippage modeling, and multi-year yearly breakdowns.
- **Decoupled Daily Sentiment Veto (`interfaces.SentimentGate`, `sentiment/`, `strategies/sentimentVeto.go`):** Network-free entry veto interface with a causal `D-1` CSV replay provider and A/B backtest comparison (`-sentiment-csv`), also wired optionally into `dualmom.Config` for new entries only.
- **Core Reliability Fixes:** Fixed duplicate `order_id` schema creation in fresh SQLite databases (`db/sqLite.go`), quote-to-base order sizing and mark-to-market drawdown accounting in `backtest/runner.go`, subcommand flag parsing in `backtest/cmd.go`, and `COALESCE` handling for empty `completed_trades` metrics (`metrics/performance.go`).

---

## How the Default Strategy Works (`dualmom`)

Binance Spot is long-only and charges roughly 0.10% per side (0.075% with BNB discount) plus spread. High-frequency scalping struggles to overcome this friction, whereas capturing sustained multi-day momentum moves while holding USDC during chaotic drawdowns produces an asymmetric payoff profile.

### 1. Universe and Execution Cadence
- Trades a curated universe of **25 liquid Binance Spot USDC pairs** (`BTCUSDC`, `ETHUSDC`, `BNBUSDC`, `SOLUSDC`, `XRPUSDC`, `ADAUSDC`, `DOGEUSDC`, `LINKUSDC`, `AVAXUSDC`, `DOTUSDC`, `LTCUSDC`, `BCHUSDC`, `XLMUSDC`, `ATOMUSDC`, `UNIUSDC`, `AAVEUSDC`, `NEARUSDC`, `FILUSDC`, `ALGOUSDC`, `ICPUSDC`, `HBARUSDC`, `TRXUSDC`, `VETUSDC`, `ETCUSDC`, `SANDUSDC`).
- Evaluates strictly on **closed `4h` UTC candles** (`00:00`, `04:00`, `08:00`, `12:00`, `16:00`, `20:00` UTC + 20s finalization buffer). Any still-forming candle is stripped via `TrimUnclosedCandles` to eliminate repainting.
- Performs scheduled portfolio rebalances every **5 days (`30` x `4h` bars)**, with **immediate risk-off liquidation** on any `4h` bar close where macro protection triggers.

### 2. Macro and Per-Asset Regime Adaptation (`MarketAnalyzer`)
Every closed `4h` bar combines a deterministic **BTC EMA hysteresis ladder** (`EMA 30d` = 180 bars and `EMA 100d` = 600 bars, with a +/-1% anti-whipsaw band) with the calibrated 5-state `MarketAnalyzer` classification for both BTC and each candidate pair:

| `MarketState` | BTC Bull (`EMA Ladder > 0`) | BTC Bear (`EMA Ladder = 0`) | Per-Coin Score Multiplier |
|---|---|---|---|
| `StronglyTrending` | `1.25x` exposure multiplier | `0.00x` (100% USDC protection) | `1.30x` |
| `Trending` | `1.05x` exposure multiplier | `0.00x` (100% USDC protection) | `1.10x` |
| `Transitional` | `0.90x` exposure multiplier | `0.35x` (`BEAR-DECOUPLED` mode) | `1.00x` |
| `RangeBound` | `0.80x` exposure multiplier | `0.35x` (`BEAR-DECOUPLED` mode) | `0.85x` |
| `Chaotic` | `0.60x` defensive exposure | `0.00x` (100% USDC protection) | `0.50x` |

- **Macro Risk-Off:** During strong BTC downtrends or `Chaotic` selloffs, the portfolio holds 100% USDC.
- **Bear-Decoupled Mode:** When BTC is below its long-term EMAs but stabilizes into `RangeBound` or `Transitional`, the bot unlocks a capped `0.35x` allocation exclusively for individual coins that are themselves classified as `Trending` or `StronglyTrending` above their own 50-day EMA.

### 3. Cross-Sectional Ranking and Turnover Control
- **Absolute Momentum Gate:** A coin is eligible only if `Close > EMA 50d` (`300` x `4h` bars) and its blended multi-horizon return (`7d`, `14d`, `30d`) is strictly positive.
- **Risk-Adjusted Score:** Eligible assets are ranked by `(blended_return / realized_annualized_vol) * coin_state_multiplier`.
- **Rank Hysteresis (`TopK = 3`, `KeepBuffer = 2`):** Holds up to 3 leaders and keeps an existing holding as long as it remains within the top 5 and passes trend checks, cutting unnecessary turnover.
- **Drift Band (`25%` / `12 USDC`):** Existing holdings are trimmed or topped up only when weight drift exceeds 25% relative and at least 12 USDC, avoiding fee burn on minor adjustments.

### 4. Volatility Targeting and Account Safety
- **Inverse-Volatility Sizing:** Selected coins are weighted inversely to their 20-day realized volatility and scaled to the portfolio annualized volatility target (`DUALMOM_TARGET_VOL`, default `0.35`, capped at `98%` gross exposure). In high-volatility regimes, excess capital stays in USDC automatically.
- **Minimum Notional & Fee Reserve:** Enforces a `10.5 USDC` minimum order notional (safe for Binance Spot filters on accounts around 500 USDC) and preserves a configurable `0.02 BNB` reserve untouched so spot fee discounts remain active.
- **Atomic State Persistence:** Stores last evaluated bar, last rebalance bar, managed positions, and paper balances in `/app/data/dualmom_state.json` (or `./dualmom_state.json` locally) using atomic temp-file renames, ensuring restarts never duplicate rebalances or lose cost basis.
- **Optional `SentimentGate`:** If an `interfaces.SentimentGate` is provided in `dualmom.Config`, it can veto new entries without ever forcing exits of already-held positions.

---

## Historical Backtest Summary (2022-2026)

Backtested with `strategies/dualmom/backtest.go` over 5 years of `4h` Binance Spot candles (`2022-01-01` to `2026-12-01`) across 25 pre-2022 liquid pairs (including underperforming assets to reduce survivorship bias), starting from **500 USDC**, executing strictly on **next-bar open**, with **0.10% fee + 5 bps slippage per side (0.30% round-trip)**:

| Strategy | 500 USDC -> End | 5Y CAGR | Max Drawdown | Sharpe | Profit Factor | 2022 | 2023 | 2024 | 2025 (OOS) | 2026 (OOS) |
|---|---:|---:|---:|---:|---:|---:|---:|---:|---:|---:|
| BTC Buy & Hold | $647 | +4.7% | 66.9% | 0.34 | - | -65% | +156% | +121% | -6% | -32% |
| 25-Coin Equal-Weight | $240 | -14.6% | 75.4% | 0.04 | - | -75% | +93% | +89% | -26% | -32% |
| DualMom Baseline (EMA ladder only, VT 35%) | $1,022 | +15.7% | 33.4% | 0.78 | 1.47 | -10% | +33% | +32% | +17% | +10% |
| **All-Regime DualMom V4 (`MarketAnalyzer`, VT 35%)** | **$1,295** | **+21.4%** | **21.7%** | **1.05** | **1.68** | **-9%** | **+39%** | **+55%** | **+11%** | **+19%** |

*Note: Historical simulations do not guarantee future returns. Always validate in `DRY_RUN=true` before trading live capital.*

---

## Getting Started

### Prerequisites
- **Go 1.25+** (pure Go build with `CGO_ENABLED=0`; uses `modernc.org/sqlite`, no C compiler required)
- **Docker** and **Docker Compose** (recommended for 24/7 operation on Linux / Raspberry Pi)
- A **Binance Spot API Key and Secret** (with `Enable Reading` and `Enable Spot & Margin Trading`, restricted to your server's IP)

### Installation

1. **Clone the repository:**
   ```bash
   git clone https://github.com/M1chlCZ/bingo-bot.git
   cd bingo-bot
   ```

2. **Configure environment variables:**
   ```bash
   cp .env.sample .env
   ```
   Set your credentials in `.env`:
   ```env
   BINANCE_API_KEY=your_api_key
   BINANCE_API_SECRET=your_api_secret
   ```

3. **Run in Paper / Dry-Run Mode first (recommended):**
   ```bash
   DRY_RUN=true DRY_RUN_BALANCE=500 DUALMOM_TARGET_VOL=0.35 go run .
   ```

4. **Deploy with Docker Compose (Linux / Raspberry Pi):**
   Update the volume path and `DRY_RUN` setting in `docker-compose.yml` as needed, then run:
   ```bash
   docker compose up -d --build
   docker logs -f trading-bot
   ```

---

## Configuration Flags and Environment Variables

| CLI Flag | Environment Variable | Default | Description |
|---|---|---|---|
| `-mode` | `BOT_MODE` | `dualmom` | Engine mode: `dualmom` (default all-regime rotation) or `legacy` (`MultiPairTradingBot` + `compound`) |
| `-dry-run` | `DRY_RUN` | `false` | Paper trading mode: simulates orders and 0.10% fees without placing real Binance orders |
| `-dry-run-balance` | `DRY_RUN_BALANCE` | `500` | Virtual starting USDC capital used when `DRY_RUN=true` |
| `-target-vol` | `DUALMOM_TARGET_VOL` | `0.35` | Annualized portfolio volatility target (validated plateau: `0.25` conservative to `0.40` aggressive) |
| `-assetfeed` | `ASSETFEED_ENABLED` | `false` | Optional AssetFeed sentiment gate for new dualmom entries (see below); needs `ASSETFEED_API_KEY` |
| `-state-path` | `DUALMOM_STATE_PATH` | `/app/data/dualmom_state.json` or `./dualmom_state.json` | Path for persisted bot and paper portfolio state |
| `-log` | `LOG_LEVEL` | `info` | Logging verbosity (`trace`, `debug`, `info`, `warn`, `error`) |
| `-color` | `COLOR_ENABLED` | `true` | Enable ANSI color output |

For legacy `MultiTrading` configuration options, see [CONFIGURATION.md](CONFIGURATION.md).

### Optional: AssetFeed sentiment gate

Off by default. When switched on, `dualmom` reads daily mentions and mood for each coin from [AssetFeed](https://assetfeed.com/market-data/api?utm_source=github&utm_medium=pr&utm_campaign=integrations&utm_content=bingo-bot) and skips a **new entry** when the newest published day (yesterday or the day before) had at least twice the average mentions of the other days asked for (6 by default) and the mood index is 35 or lower. Held positions and exits are never touched.

1. Get an API key at https://assetfeed.com/market-data/api?utm_source=github&utm_medium=pr&utm_campaign=integrations&utm_content=bingo-bot.
2. Put it in your environment or `.env` (never commit it): `ASSETFEED_API_KEY=...`. The key is read only from this variable.
3. Switch the gate on with `ASSETFEED_ENABLED=true` or the `-assetfeed` flag.

Good to know:

- Requests ask for 7 days unless you set `ASSETFEED_DAYS` to 14, 30, 90, 180 or 365, which needs a key that includes that many days. The data is daily, covers finished UTC days only and can be late: the newest day may be the day before yesterday. A newer spike than that is not seen, and if the newest published day is older, nothing is vetoed.
- The gate needs at least 3 days with data before the judged one (7 when you ask for more than 7 days). A missing value is not counted as zero, and a day with no mood value (too few posts) never blocks.
- The mentions chart is asked for when a coin is about to be entered; the mood index only if the mentions spiked. An answer is kept in memory until the UTC day ends. If its newest day is late, or the request failed, the same chart is not asked for again for 6 hours (after an answer about that one chart, such as HTTP 403, for 24 hours).
- When something is refused, the log says what happened and what to do: the key was not accepted, it does not include that many days, or it has no requests left for now. In the last case nothing is asked until the reset time the server sends, and the log repeats it once a day.
- A request times out after 10 seconds. If the API is down, slow, or refuses the key, the bot logs a warning and carries on without the veto.
- Requests grow with the number of coins, and a restart fetches again. The default 25-coin universe can use many requests a day, so check the request allowance of your key before enabling it.

---

## Backtesting

### 1. Zero-Lookahead Portfolio Backtest (`dualmom`)
```bash
go run ./cmd/dualmom-backtest \
  -data-dir=./data \
  -quote=USDC \
  -interval=4h \
  -start=2024-06-01 \
  -balance=500 \
  -fee=0.001 \
  -slip-bps=5 \
  -target-vol=0.35
```

### 2. Single-Pair Backtest and Sentiment Veto A/B Comparison
```bash
go run . run-backtest \
  -symbol=BTCUSDT \
  -strategy=spike-detection \
  -interval=1h \
  -start=2026-01-01 \
  -end=2026-12-01 \
  -balance=10000 \
  -sentiment-csv=sentiment.csv
```

See [BACKTESTING.md](BACKTESTING.md) for data fetching, CSV format details, and sentiment replay rules.

---

## Extending the Bot

Core contracts live in `interfaces/shared.go`:

- **`interfaces.Strategy`** — Pure, network-free signal interface (`Calculate`, `GetCandleInterval`, `Clone`, `GetMarketState`). Strategies under `./strategies/` must remain deterministic with no direct HTTP calls.
- **`interfaces.SentimentGate`** — Optional entry-only veto interface (`BlocksEntry(pair string, at time.Time) (bool, string)`). Implementations must only read data completed prior to `at` and fail open on missing data.
- **`interfaces.ExchangeClient`** — Exchange adapter contract for candles, prices, balances, and market/limit orders.

---

## Project Structure

```plaintext
bingo-bot/
├── algos/                  # Technical indicators (EMA, RSI, MACD, Bollinger, ATR, ADX, etc.)
├── analysis/               # Calibrated 5-state MarketAnalyzer and regime scoring
├── audit/                  # Structured trade and access audit logging
├── backtest/               # Single-pair backtester, mock exchange, and sentiment A/B runner
├── bot/                    # PortfolioMomentumBot (dualmom) and legacy MultiPairTradingBot
├── client/                 # Rate-limited Binance Spot API client
├── cmd/
│   ├── backtest.go         # CLI router for fetch-data and run-backtest
│   └── dualmom-backtest/   # Zero-lookahead multi-asset Dual Momentum backtester CLI
├── config/                 # Legacy MultiTrading configuration profiles
├── db/                     # SQLite persistence and schema migrations
├── interfaces/             # Shared Strategy, ExchangeClient, and SentimentGate contracts
├── logger/                 # Structured logger and env helpers
├── metrics/                # Periodic performance summary reporting
├── models/                 # Domain models (CandleStick, MarketState, ActiveTrade, etc.)
├── sentiment/              # Causal daily sentiment replay provider, MoodGate and the optional AssetFeed provider
├── strategies/
│   ├── dualmom/            # All-Regime 4h Volatility-Targeted Dual Momentum engine & backtester
│   ├── compound.go         # Legacy multi-indicator compound strategy
│   ├── sentimentVeto.go    # Entry-only SentimentGate decorator for Strategy
│   └── spike.go            # Spike detection strategy
├── main.go                 # Application entrypoint
├── Dockerfile              # Container build definition
└── docker-compose.yml      # Docker Compose deployment configuration
```

---

## Risk Disclaimer

Bingo-Bot is experimental trading software provided for educational and research purposes. Cryptocurrency markets are highly volatile and trading carries substantial risk of capital loss. Always test thoroughly in `DRY_RUN=true` mode before deploying real capital, and never trade funds you cannot afford to lose.

## Contributing

Pull requests, bug reports, and architecture proposals are welcome. Please keep strategies under `./strategies/` deterministic and free of direct network calls, include unit tests (`go test -race ./...`), and report backtest results transparently with realistic fees and slippage.

## License

MIT License. See [LICENSE.txt](LICENSE.txt) for details.
