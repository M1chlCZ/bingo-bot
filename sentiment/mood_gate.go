package sentiment

import (
	"fmt"
	"math"
	"time"
)

// MoodGate blocks a new entry on a day when the asset is suddenly everywhere in the posts and the mood about it is
// sour: yesterday's mentions are at least MentionSpike times their recent average and yesterday's index is at or below
// MaxIndex. Anything it cannot judge (no provider, no reading for yesterday, a missing value, too little history) lets
// the entry through, so a gate without data behaves like no gate.
type MoodGate struct {
	Provider Provider
	// LookbackDays is how many days before yesterday form the average of mentions.
	LookbackDays int
	// MinHistoryDays is how many of those days must have a value before the gate judges at all.
	MinHistoryDays int
	// MentionSpike is how many times the average yesterday's mentions must reach.
	MentionSpike float64
	// MaxIndex is the mood (0 bearish, 100 bullish) at or below which a spike blocks.
	MaxIndex float64
}

// NewMoodGate returns a gate with the default rule: 14 days of history (at least 7 with a value), a 2x spike, index 35.
func NewMoodGate(provider Provider) *MoodGate {
	return &MoodGate{Provider: provider, LookbackDays: 14, MinHistoryDays: 7, MentionSpike: 2, MaxIndex: 35}
}

// BlocksEntry implements interfaces.SentimentGate. It reads the last finished UTC day before at, never the day of at.
func (g *MoodGate) BlocksEntry(pair string, at time.Time) (bool, string) {
	if g == nil || g.Provider == nil || g.LookbackDays <= 0 {
		return false, ""
	}
	day := LastFinishedDay(at)
	readings := g.Provider.Readings(pair, day, g.LookbackDays+1)
	if len(readings) == 0 {
		return false, ""
	}
	latest := readings[len(readings)-1]
	if !latest.Day.Equal(day) || !latest.HasIndex() || !latest.HasMentions() {
		return false, ""
	}

	var sum float64
	var count int
	for _, reading := range readings[:len(readings)-1] {
		if reading.HasMentions() {
			sum += reading.Mentions
			count++
		}
	}
	if count < g.MinHistoryDays || count == 0 {
		return false, ""
	}
	average := sum / float64(count)
	if average <= 0 || math.IsNaN(average) {
		return false, ""
	}

	if latest.Mentions >= g.MentionSpike*average && latest.Index <= g.MaxIndex {
		return true, fmt.Sprintf("%s on %s: mentions %.0f are %.1fx the %d-day average, index %.0f",
			pair, day.Format("2006-01-02"), latest.Mentions, latest.Mentions/average, count, latest.Index)
	}
	return false, ""
}
