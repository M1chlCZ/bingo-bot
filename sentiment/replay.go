package sentiment

import (
	"encoding/csv"
	"errors"
	"fmt"
	"io"
	"math"
	"os"
	"sort"
	"strconv"
	"strings"
	"time"
)

// ReplayProvider serves readings from memory. It is meant for backtests: load a file once, then ask by day.
type ReplayProvider struct {
	byPair map[string][]Reading
}

// NewReplayProvider builds a provider from readings of one or more pairs. A pair may not have two readings for a day.
func NewReplayProvider(readings map[string][]Reading) (*ReplayProvider, error) {
	byPair := make(map[string][]Reading, len(readings))
	for pair, list := range readings {
		sorted := append([]Reading(nil), list...)
		for i := range sorted {
			sorted[i].Day = sorted[i].Day.UTC().Truncate(24 * time.Hour)
		}
		sort.Slice(sorted, func(i, j int) bool { return sorted[i].Day.Before(sorted[j].Day) })
		for i := 1; i < len(sorted); i++ {
			if sorted[i].Day.Equal(sorted[i-1].Day) {
				return nil, fmt.Errorf("%s has two readings for %s", pair, sorted[i].Day.Format("2006-01-02"))
			}
		}
		byPair[pair] = sorted
	}
	return &ReplayProvider{byPair: byPair}, nil
}

// Readings implements Provider.
func (p *ReplayProvider) Readings(pair string, day time.Time, n int) []Reading {
	if p == nil || n <= 0 {
		return nil
	}
	list := p.byPair[pair]
	day = day.UTC().Truncate(24 * time.Hour)
	from := day.AddDate(0, 0, -(n - 1))
	start := sort.Search(len(list), func(i int) bool { return !list[i].Day.Before(from) })
	end := sort.Search(len(list), func(i int) bool { return list[i].Day.After(day) })
	if start >= end {
		return nil
	}
	return append([]Reading(nil), list[start:end]...)
}

// LoadCSV reads a replay file. See ParseCSV for the format.
func LoadCSV(path string) (*ReplayProvider, error) {
	file, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer file.Close()
	return ParseCSV(file)
}

// ParseCSV reads rows of "pair,date,index,mentions" with a header line. pair is the trading pair as the bot names it
// (BTCUSDT), date is a UTC day (2026-12-10), index and mentions are numbers or empty when the day has no value.
func ParseCSV(r io.Reader) (*ReplayProvider, error) {
	reader := csv.NewReader(r)
	reader.FieldsPerRecord = 4
	reader.TrimLeadingSpace = true

	header, err := reader.Read()
	if err != nil {
		return nil, fmt.Errorf("sentiment csv: no header: %w", err)
	}
	for i, want := range []string{"pair", "date", "index", "mentions"} {
		if strings.ToLower(strings.TrimSpace(header[i])) != want {
			return nil, fmt.Errorf("sentiment csv: header must be pair,date,index,mentions, got %q", strings.Join(header, ","))
		}
	}

	readings := make(map[string][]Reading)
	for line := 2; ; line++ {
		row, err := reader.Read()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return nil, fmt.Errorf("sentiment csv line %d: %w", line, err)
		}
		day, err := time.Parse("2006-01-02", strings.TrimSpace(row[1]))
		if err != nil {
			return nil, fmt.Errorf("sentiment csv line %d: bad date %q", line, row[1])
		}
		index, err := parseNumber(row[2])
		if err != nil {
			return nil, fmt.Errorf("sentiment csv line %d: bad index %q", line, row[2])
		}
		mentions, err := parseNumber(row[3])
		if err != nil {
			return nil, fmt.Errorf("sentiment csv line %d: bad mentions %q", line, row[3])
		}
		pair := strings.TrimSpace(row[0])
		readings[pair] = append(readings[pair], Reading{Day: day, Index: index, Mentions: mentions})
	}
	return NewReplayProvider(readings)
}

func parseNumber(text string) (float64, error) {
	text = strings.TrimSpace(text)
	if text == "" {
		return math.NaN(), nil
	}
	value, err := strconv.ParseFloat(text, 64)
	if err != nil || math.IsNaN(value) || math.IsInf(value, 0) {
		return 0, fmt.Errorf("not a number")
	}
	return value, nil
}
