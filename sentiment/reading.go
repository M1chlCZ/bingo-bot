// Package sentiment holds the daily mood data a strategy may consult before it opens a position. Readings come from a
// Provider: a CSV replay for backtests, or the optional AssetFeed provider (assetfeed.go), which is the only code here
// that uses the network and is off unless it is switched on.
package sentiment

import (
	"math"
	"time"
)

// Reading is one finished UTC day of mood data for one pair.
type Reading struct {
	// Day is 00:00 UTC of the day the reading describes.
	Day time.Time
	// Index is the mood on a 0 (very bearish) to 100 (very bullish) scale, NaN when the day has no value.
	Index float64
	// Mentions is the number of posts about the asset that day, NaN when the day has no value.
	Mentions float64
}

// HasIndex reports whether the day has a mood value.
func (r Reading) HasIndex() bool { return !math.IsNaN(r.Index) }

// HasMentions reports whether the day has a mention count.
func (r Reading) HasMentions() bool { return !math.IsNaN(r.Mentions) }

// Provider returns daily readings. Implementations must never return a day later than the one asked for.
type Provider interface {
	// Readings returns the readings of pair for the n days ending at day (inclusive), oldest first. Days that have no
	// reading are left out.
	Readings(pair string, day time.Time, n int) []Reading
}

// LastFinishedDay is the newest UTC day that is complete before at: a candle that opens on a given day reads the day
// before it, so the data a bar sees was never still being written when the bar was.
func LastFinishedDay(at time.Time) time.Time {
	return at.UTC().Truncate(24*time.Hour).AddDate(0, 0, -1)
}
