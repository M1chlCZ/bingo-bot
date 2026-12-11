package sentiment

import (
	"math"
	"testing"
	"time"
)

// steadyDays gives n days ending at last with the same mentions and a calm mood.
func steadyDays(last time.Time, n int, mentions float64) []Reading {
	list := make([]Reading, 0, n)
	for i := n - 1; i >= 0; i-- {
		list = append(list, Reading{Day: last.AddDate(0, 0, -i), Index: 55, Mentions: mentions})
	}
	return list
}

func gateWith(t *testing.T, list []Reading) *MoodGate {
	t.Helper()
	provider, err := NewReplayProvider(map[string][]Reading{"BTCUSDT": list})
	if err != nil {
		t.Fatal(err)
	}
	return NewMoodGate(provider)
}

// withLast replaces the newest day of the list.
func withLast(list []Reading, index, mentions float64) []Reading {
	list[len(list)-1].Index = index
	list[len(list)-1].Mentions = mentions
	return list
}

func TestBlocksWhenYesterdayIsASourSpike(t *testing.T) {
	gate := gateWith(t, withLast(steadyDays(day("2026-12-09"), 15, 1000), 30, 2500))
	blocked, reason := gate.BlocksEntry("BTCUSDT", time.Date(2026, 12, 10, 8, 0, 0, 0, time.UTC))
	if !blocked || reason == "" {
		t.Fatalf("want a block with a reason, got %v %q", blocked, reason)
	}
}

func TestLetsThroughWhenOnlyOneHalfOfTheRuleHolds(t *testing.T) {
	cases := map[string]Reading{
		"spike but cheerful mood":   {Index: 70, Mentions: 2500},
		"sour mood but no spike":    {Index: 20, Mentions: 1100},
		"spike just under the line": {Index: 20, Mentions: 1990},
	}
	for name, last := range cases {
		t.Run(name, func(t *testing.T) {
			gate := gateWith(t, withLast(steadyDays(day("2026-12-09"), 15, 1000), last.Index, last.Mentions))
			if blocked, _ := gate.BlocksEntry("BTCUSDT", time.Date(2026, 12, 10, 8, 0, 0, 0, time.UTC)); blocked {
				t.Fatal("must not block")
			}
		})
	}
}

func TestSpikeAtTheLineBlocks(t *testing.T) {
	gate := gateWith(t, withLast(steadyDays(day("2026-12-09"), 15, 1000), 35, 2000))
	if blocked, _ := gate.BlocksEntry("BTCUSDT", time.Date(2026, 12, 10, 8, 0, 0, 0, time.UTC)); !blocked {
		t.Fatal("exactly 2x and index 35 is on the line and blocks")
	}
}

// The day of the candle is still being written: only the day before it may be read.
func TestBarsOfDayDReadDayBeforeAndNeverDayD(t *testing.T) {
	list := steadyDays(day("2026-12-09"), 15, 1000)
	list = append(list, Reading{Day: day("2026-12-10"), Index: 5, Mentions: 9000}) // a spike on day D itself
	gate := gateWith(t, list)

	for _, at := range []time.Time{
		time.Date(2026, 12, 10, 0, 0, 0, 0, time.UTC),
		time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC),
		time.Date(2026, 12, 10, 23, 59, 59, 0, time.UTC),
	} {
		if blocked, _ := gate.BlocksEntry("BTCUSDT", at); blocked {
			t.Fatalf("a bar at %s read the spike of its own day", at.Format(time.RFC3339))
		}
	}

	// The next day's bars do see it, because it is finished by then.
	if blocked, _ := gate.BlocksEntry("BTCUSDT", time.Date(2026, 12, 11, 0, 0, 0, 0, time.UTC)); !blocked {
		t.Fatal("the bar after the spike day must see the spike")
	}
}

func TestLastBarBeforeMidnightStillReadsTwoDaysBack(t *testing.T) {
	// Spike on 12-09 only. A bar at 12-09 23:59:59 reads 12-08 (calm), a bar at 12-10 00:00 reads 12-09 (spike).
	list := withLast(steadyDays(day("2026-12-09"), 15, 1000), 30, 2500)
	gate := gateWith(t, list)
	if blocked, _ := gate.BlocksEntry("BTCUSDT", time.Date(2026, 12, 9, 23, 59, 59, 0, time.UTC)); blocked {
		t.Fatal("a bar still inside 12-09 must not read 12-09")
	}
	if blocked, _ := gate.BlocksEntry("BTCUSDT", time.Date(2026, 12, 10, 0, 0, 0, 0, time.UTC)); !blocked {
		t.Fatal("the first bar of 12-10 reads the finished 12-09")
	}
}

func TestTimezoneOfTheCandleDoesNotMoveTheDay(t *testing.T) {
	gate := gateWith(t, withLast(steadyDays(day("2026-12-09"), 15, 1000), 30, 2500))
	moscow := time.FixedZone("MSK", 3*3600)
	// 2026-12-10 02:00 in Moscow is still 2026-12-09 23:00 UTC, so it reads 12-08, not 12-09.
	if blocked, _ := gate.BlocksEntry("BTCUSDT", time.Date(2026, 12, 10, 2, 0, 0, 0, moscow)); blocked {
		t.Fatal("the UTC day decides, not the local one")
	}
}

func TestLetsThroughWhatItCannotJudge(t *testing.T) {
	spike := func() []Reading { return withLast(steadyDays(day("2026-12-09"), 15, 1000), 30, 2500) }
	at := time.Date(2026, 12, 10, 8, 0, 0, 0, time.UTC)

	t.Run("no reading for yesterday", func(t *testing.T) {
		list := spike()
		if blocked, _ := gateWith(t, list[:len(list)-1]).BlocksEntry("BTCUSDT", at); blocked {
			t.Fatal("must pass")
		}
	})
	t.Run("unknown pair", func(t *testing.T) {
		if blocked, _ := gateWith(t, spike()).BlocksEntry("DOGEUSDT", at); blocked {
			t.Fatal("must pass")
		}
	})
	t.Run("missing index", func(t *testing.T) {
		if blocked, _ := gateWith(t, withLast(spike(), math.NaN(), 2500)).BlocksEntry("BTCUSDT", at); blocked {
			t.Fatal("must pass")
		}
	})
	t.Run("missing mentions", func(t *testing.T) {
		if blocked, _ := gateWith(t, withLast(spike(), 30, math.NaN())).BlocksEntry("BTCUSDT", at); blocked {
			t.Fatal("must pass")
		}
	})
	t.Run("too little history", func(t *testing.T) {
		list := withLast(steadyDays(day("2026-12-09"), 4, 1000), 30, 2500)
		if blocked, _ := gateWith(t, list).BlocksEntry("BTCUSDT", at); blocked {
			t.Fatal("must pass")
		}
	})
	t.Run("history without values does not count", func(t *testing.T) {
		list := spike()
		for i := 0; i < 9; i++ {
			list[i].Mentions = math.NaN()
		}
		if blocked, _ := gateWith(t, list).BlocksEntry("BTCUSDT", at); blocked {
			t.Fatal("only 5 days with a value is below the minimum")
		}
	})
	t.Run("average of zero", func(t *testing.T) {
		if blocked, _ := gateWith(t, withLast(steadyDays(day("2026-12-09"), 15, 0), 30, 50)).BlocksEntry("BTCUSDT", at); blocked {
			t.Fatal("must pass")
		}
	})
}

func TestGateWithoutProviderOrReceiverAllows(t *testing.T) {
	at := time.Date(2026, 12, 10, 8, 0, 0, 0, time.UTC)
	var gate *MoodGate
	if blocked, _ := gate.BlocksEntry("BTCUSDT", at); blocked {
		t.Fatal("nil gate must allow")
	}
	if blocked, _ := (&MoodGate{LookbackDays: 14}).BlocksEntry("BTCUSDT", at); blocked {
		t.Fatal("gate without provider must allow")
	}
}

func TestLastFinishedDay(t *testing.T) {
	got := LastFinishedDay(time.Date(2026, 12, 10, 15, 30, 0, 0, time.UTC))
	if !got.Equal(day("2026-12-09")) {
		t.Fatalf("got %s", got)
	}
}
