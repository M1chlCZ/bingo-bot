package sentiment

import (
	"math"
	"strings"
	"testing"
	"time"
)

func day(text string) time.Time {
	parsed, err := time.Parse("2006-01-02", text)
	if err != nil {
		panic(err)
	}
	return parsed
}

func TestParseCSVReadsRowsAndKeepsEmptyCellsAsMissing(t *testing.T) {
	provider, err := ParseCSV(strings.NewReader("pair,date,index,mentions\nBTCUSDT,2026-12-08,40,1200\nBTCUSDT,2026-12-09,,1500\nBTCUSDT,2026-12-10,35,\n"))
	if err != nil {
		t.Fatal(err)
	}
	got := provider.Readings("BTCUSDT", day("2026-12-10"), 5)
	if len(got) != 3 {
		t.Fatalf("want 3 readings, got %d", len(got))
	}
	if got[0].Index != 40 || got[0].Mentions != 1200 {
		t.Errorf("first row wrong: %+v", got[0])
	}
	if got[1].HasIndex() || !got[1].HasMentions() {
		t.Errorf("empty index must be missing and mentions kept: %+v", got[1])
	}
	if !got[2].HasIndex() || got[2].HasMentions() || !math.IsNaN(got[2].Mentions) {
		t.Errorf("empty mentions must be missing and index kept: %+v", got[2])
	}
}

func TestParseCSVRefusesBadInput(t *testing.T) {
	cases := map[string]string{
		"wrong header":   "symbol,date,index,mentions\nBTCUSDT,2026-12-08,40,1200\n",
		"bad date":       "pair,date,index,mentions\nBTCUSDT,08.12.2026,40,1200\n",
		"bad number":     "pair,date,index,mentions\nBTCUSDT,2026-12-08,high,1200\n",
		"infinite":       "pair,date,index,mentions\nBTCUSDT,2026-12-08,Inf,1200\n",
		"missing column": "pair,date,index,mentions\nBTCUSDT,2026-12-08,40\n",
		"duplicate day":  "pair,date,index,mentions\nBTCUSDT,2026-12-08,40,1200\nBTCUSDT,2026-12-08,41,1300\n",
		"empty file":     "",
	}
	for name, content := range cases {
		t.Run(name, func(t *testing.T) {
			if _, err := ParseCSV(strings.NewReader(content)); err == nil {
				t.Fatal("expected an error")
			}
		})
	}
}

func TestReadingsReturnsOnlyTheAskedWindowOldestFirstAndNeverALaterDay(t *testing.T) {
	provider, err := NewReplayProvider(map[string][]Reading{
		"ETHUSDT": {
			{Day: day("2026-12-10"), Index: 30, Mentions: 10},
			{Day: day("2026-12-08"), Index: 50, Mentions: 8},
			{Day: day("2026-12-09"), Index: 40, Mentions: 9},
			{Day: day("2026-12-11"), Index: 20, Mentions: 99},
		},
	})
	if err != nil {
		t.Fatal(err)
	}

	got := provider.Readings("ETHUSDT", day("2026-12-10"), 2)
	if len(got) != 2 || !got[0].Day.Equal(day("2026-12-09")) || !got[1].Day.Equal(day("2026-12-10")) {
		t.Fatalf("want 09 and 10 in order, got %+v", got)
	}
	for _, reading := range provider.Readings("ETHUSDT", day("2026-12-10"), 30) {
		if reading.Day.After(day("2026-12-10")) {
			t.Fatalf("a later day leaked: %+v", reading)
		}
	}
	if len(provider.Readings("SOLUSDT", day("2026-12-10"), 5)) != 0 {
		t.Error("an unknown pair has no readings")
	}
	if len(provider.Readings("ETHUSDT", day("2026-12-10"), 0)) != 0 {
		t.Error("a zero window has no readings")
	}
}

func TestNilReplayProviderHasNoReadings(t *testing.T) {
	var provider *ReplayProvider
	if got := provider.Readings("BTCUSDT", day("2026-12-10"), 3); got != nil {
		t.Fatalf("want nil, got %+v", got)
	}
}
