# AssetFeed sentiment gate

An optional live provider for `sentiment.MoodGate`, backed by the [AssetFeed API](https://assetfeed.com/market-data/api). It is off by default.

The live rule is experimental. It judges 7 days of data, while the CSV backtest uses a 14-day rule, so the backtest results do not describe it.

## Setup

1. Get an API key at https://assetfeed.com/market-data/api.
2. Put it in your environment or `.env` (never commit it): `ASSETFEED_API_KEY=...`. The key is read only from this variable.
3. Switch the gate on with `ASSETFEED_ENABLED=true` or the `-assetfeed` flag.

`ASSETFEED_ENABLED` is read like the other switches of the bot: unset, `false` or `0` is off, and any other value is on. A typed flag wins, so `-assetfeed=false` turns the gate off.

## What it does

A **new entry** is skipped when the newest published day (yesterday or the day before) had at least twice the average mentions of the other days asked for (6 by default) and the mood index is 35 or lower. Held positions and exits are never touched.

`dualmom` asks the gate about every coin it does not hold that passed its trend, momentum and regime filters, each time it computes target positions, not only about the coins that end up being bought.

- Requests ask for 7 days unless you set `ASSETFEED_DAYS` to 14, 30, 90, 180 or 365, which needs a key that includes that many days.
- The data is daily, covers finished UTC days only and can be late: the newest day may be the day before yesterday. A newer spike than that is not seen, and if the newest published day is older, nothing is vetoed.
- The gate needs at least 3 days with data before the judged one (7 when you ask for more than 7 days). A missing value is not counted as zero, and a day with no mood value (too few posts) never blocks.

## Requests

- The mentions chart is asked for when the gate is consulted about a coin; the mood index only if the mentions spiked. An answer is kept in memory until the UTC day ends.
- If the newest day is late, or a request failed, the same chart is not asked for again for 6 hours (after an answer about that one chart, such as HTTP 403 with the default window, for 24 hours).
- If a longer window is refused, nothing at all is asked for 24 hours. If the key has no requests left, nothing is asked until the reset time the server sends.
- A request times out after 10 seconds. If the API is down, slow, or refuses the key, the bot logs a warning that says what happened and carries on without the veto.
- Requests grow with the number of coins, and a restart fetches again. The default 25-coin universe can use many requests a day, so check the request allowance of your key before enabling it.
