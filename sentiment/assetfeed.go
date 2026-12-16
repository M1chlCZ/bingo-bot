package sentiment

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/M1chlCZ/bingo-bot/logger"
)

// The AssetFeed provider is optional and off by default. It is the only code in this package that talks to the
// network, and it only does so once it has been switched on with ASSETFEED_ENABLED and given a key in
// ASSETFEED_API_KEY. Whatever goes wrong, it answers "no data", which the gates treat as "no veto".
const (
	// EnvAssetFeedEnabled switches the provider on. Anything but 1, true, yes or on leaves it off.
	EnvAssetFeedEnabled = "ASSETFEED_ENABLED"
	// EnvAssetFeedKey is the only place the API key is read from.
	EnvAssetFeedKey = "ASSETFEED_API_KEY"

	assetFeedEndpoint = "https://api.assetfeed.com/api/v2/get_chart_data"

	defaultAssetFeedTimeout = 10 * time.Second
	// cacheTTL keeps an answer for a day: the data is daily, and the free plan has 100 credits a month.
	cacheTTL = 24 * time.Hour
	// retryAfterFailure is how long the service is left alone after it failed.
	retryAfterFailure = 15 * time.Minute

	maxResponseBytes = 1 << 20

	dayLayout = "2006-01-02"
)

// windows are the history lengths the API accepts for days, smallest first.
var windows = []int{7, 30, 90, 365}

// quoteAssets are stripped from the end of a trading pair to get the asset the posts are about.
var quoteAssets = []string{"FDUSD", "USDT", "USDC", "BUSD", "TUSD", "USDP", "EURI", "DAI", "EUR", "GBP", "TRY", "RUB", "BRL", "UAH"}

// AssetFeedSettings is the switch and the key of the provider, read from the environment.
type AssetFeedSettings struct {
	Enabled bool
	APIKey  string
	// Timeout is how long one request may take; zero means 10 seconds.
	Timeout time.Duration
}

// AssetFeedSettingsFromEnv reads ASSETFEED_ENABLED and ASSETFEED_API_KEY through getenv (os.Getenv in the bot).
func AssetFeedSettingsFromEnv(getenv func(string) string) AssetFeedSettings {
	switch strings.ToLower(strings.TrimSpace(getenv(EnvAssetFeedEnabled))) {
	case "1", "true", "yes", "on":
		return AssetFeedSettings{Enabled: true, APIKey: strings.TrimSpace(getenv(EnvAssetFeedKey))}
	}
	return AssetFeedSettings{APIKey: strings.TrimSpace(getenv(EnvAssetFeedKey))}
}

// NewProvider returns the provider, or nil and no error when the settings are off. A missing key is an error; the
// caller is expected to log it and carry on without a provider.
func (s AssetFeedSettings) NewProvider() (Provider, error) {
	if !s.Enabled {
		return nil, nil
	}
	if strings.TrimSpace(s.APIKey) == "" {
		return nil, fmt.Errorf("AssetFeed is enabled but %s is not set", EnvAssetFeedKey)
	}
	timeout := s.Timeout
	if timeout <= 0 {
		timeout = defaultAssetFeedTimeout
	}
	client, err := NewHTTPChartClient(s.APIKey, timeout)
	if err != nil {
		return nil, err
	}
	return NewAssetFeedProvider(client), nil
}

// ChartQuery is one request to the chart endpoint.
type ChartQuery struct {
	Class      string // crypto, stock, etf, forex or commodity
	Identifier string // BTC, AAPL
	Kind       string // mentions or index
	Days       int    // 7, 30, 90 or 365
}

// ChartPoint is one UTC day of a series. Value is NaN when the API sent null.
type ChartPoint struct {
	Date  time.Time
	Value float64
}

// Chart is a daily series, oldest first. The newest day may still be in progress.
type Chart struct {
	Points []ChartPoint
}

// ChartClient fetches a chart. The HTTP one is HTTPChartClient; tests use a stand-in.
type ChartClient interface {
	Chart(ctx context.Context, q ChartQuery) (Chart, error)
}

// serviceError marks a failure of the service or the connection to it (no network, timeout, HTTP 5xx, 429, a refused
// key) as opposed to an answer about one asset. It pauses the whole provider, not just one asset.
type serviceError struct{ err error }

func (e *serviceError) Error() string { return e.err.Error() }
func (e *serviceError) Unwrap() error { return e.err }

// HTTPChartClient calls the AssetFeed API with the standard library only.
type HTTPChartClient struct {
	endpoint string
	apiKey   string
	timeout  time.Duration
	http     *http.Client
}

// NewHTTPChartClient builds a client that gives up on a request after timeout.
func NewHTTPChartClient(apiKey string, timeout time.Duration) (*HTTPChartClient, error) {
	apiKey = strings.TrimSpace(apiKey)
	if apiKey == "" {
		return nil, errors.New("AssetFeed API key is empty")
	}
	if timeout <= 0 {
		timeout = defaultAssetFeedTimeout
	}
	return &HTTPChartClient{
		endpoint: assetFeedEndpoint,
		apiKey:   apiKey,
		timeout:  timeout,
		http:     &http.Client{Timeout: timeout},
	}, nil
}

type chartResponse struct {
	Success bool `json:"success"`
	Data    *struct {
		Series []struct {
			Date  string   `json:"date"`
			Value *float64 `json:"value"`
		} `json:"series"`
	} `json:"data"`
}

// Chart implements ChartClient. The key goes in the X-Api-Token header and is never put in an error.
func (c *HTTPChartClient) Chart(ctx context.Context, q ChartQuery) (Chart, error) {
	ctx, cancel := context.WithTimeout(ctx, c.timeout)
	defer cancel()

	params := url.Values{}
	params.Set("class", q.Class)
	params.Set("identifier", q.Identifier)
	params.Set("kind", q.Kind)
	params.Set("days", strconv.Itoa(q.Days))
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.endpoint+"?"+params.Encode(), nil)
	if err != nil {
		return Chart{}, err
	}
	req.Header.Set("X-Api-Token", c.apiKey)
	req.Header.Set("Accept", "application/json")

	resp, err := c.http.Do(req)
	if err != nil {
		return Chart{}, &serviceError{err: err}
	}
	defer resp.Body.Close()

	switch {
	case resp.StatusCode >= 500, resp.StatusCode == http.StatusTooManyRequests,
		resp.StatusCode == http.StatusUnauthorized, resp.StatusCode == http.StatusForbidden:
		return Chart{}, &serviceError{err: fmt.Errorf("HTTP %d", resp.StatusCode)}
	case resp.StatusCode != http.StatusOK:
		return Chart{}, fmt.Errorf("HTTP %d", resp.StatusCode)
	}

	body, err := io.ReadAll(io.LimitReader(resp.Body, maxResponseBytes))
	if err != nil {
		return Chart{}, &serviceError{err: err}
	}
	return parseChart(body)
}

func parseChart(body []byte) (Chart, error) {
	var parsed chartResponse
	if err := json.Unmarshal(body, &parsed); err != nil {
		return Chart{}, fmt.Errorf("unreadable answer: %w", err)
	}
	if !parsed.Success {
		return Chart{}, errors.New("answer says success=false")
	}
	if parsed.Data == nil || parsed.Data.Series == nil {
		return Chart{}, errors.New("answer has no data")
	}
	points := make([]ChartPoint, 0, len(parsed.Data.Series))
	for _, item := range parsed.Data.Series {
		if len(item.Date) < len(dayLayout) {
			return Chart{}, fmt.Errorf("bad date %q", item.Date)
		}
		date, err := time.Parse(dayLayout, item.Date[:len(dayLayout)])
		if err != nil {
			return Chart{}, fmt.Errorf("bad date %q", item.Date)
		}
		value := math.NaN()
		if item.Value != nil && !math.IsNaN(*item.Value) && !math.IsInf(*item.Value, 0) {
			value = *item.Value
		}
		points = append(points, ChartPoint{Date: date, Value: value})
	}
	sort.Slice(points, func(i, j int) bool { return points[i].Date.Before(points[j].Date) })
	return Chart{Points: points}, nil
}

type cacheEntry struct {
	points    []ChartPoint
	fetchedAt time.Time
}

// AssetFeedProvider serves daily readings from a ChartClient. It keeps every answer for a day, throws away the day
// that is still in progress, and on any failure logs a warning and returns nothing instead of blocking the caller.
type AssetFeedProvider struct {
	client ChartClient
	now    func() time.Time
	warn   func(format string, args ...interface{})

	mu          sync.Mutex
	cache       map[string]cacheEntry
	failedUntil map[string]time.Time
	pausedUntil time.Time
}

// NewAssetFeedProvider wraps client. Use AssetFeedSettings.NewProvider to build one from the environment.
func NewAssetFeedProvider(client ChartClient) *AssetFeedProvider {
	return &AssetFeedProvider{
		client:      client,
		now:         func() time.Time { return time.Now().UTC() },
		warn:        logger.Warnf,
		cache:       make(map[string]cacheEntry),
		failedUntil: make(map[string]time.Time),
	}
}

// Readings implements Provider. Only pairs that map to a crypto asset (BTCUSDC -> BTC) are served.
func (p *AssetFeedProvider) Readings(pair string, day time.Time, n int) []Reading {
	if p == nil || p.client == nil || n <= 0 {
		return nil
	}
	asset := baseAsset(pair)
	if asset == "" {
		return nil
	}
	day = day.UTC().Truncate(24 * time.Hour)
	days, ok := windowFor(p.now().UTC(), day, n)
	if !ok {
		return nil
	}

	mentions, ok := p.series(asset, "mentions", days, day)
	if !ok {
		return nil
	}
	index, ok := p.series(asset, "index", days, day)
	if !ok {
		return nil
	}

	out := mergeReadings(mentions, index, day.AddDate(0, 0, -(n-1)), day)
	if len(out) == 0 {
		return nil
	}
	return out
}

// mergeReadings joins the two series by date. The window is the calendar days from..to; a day without a value does
// not pull an older one into it, and a day with neither value is left out.
func mergeReadings(mentions, index []ChartPoint, from, to time.Time) []Reading {
	byDay := make(map[time.Time]*Reading)
	add := func(points []ChartPoint, set func(*Reading, float64)) {
		for _, point := range points {
			if point.Date.After(to) || point.Date.Before(from) {
				continue
			}
			reading, found := byDay[point.Date]
			if !found {
				reading = &Reading{Day: point.Date, Index: math.NaN(), Mentions: math.NaN()}
				byDay[point.Date] = reading
			}
			set(reading, point.Value)
		}
	}
	add(mentions, func(r *Reading, v float64) { r.Mentions = v })
	add(index, func(r *Reading, v float64) { r.Index = v })

	out := make([]Reading, 0, len(byDay))
	for _, reading := range byDay {
		if reading.HasIndex() || reading.HasMentions() {
			out = append(out, *reading)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Day.Before(out[j].Day) })
	return out
}

// series returns the finished days of one chart. ok is false when there is nothing usable, not even an old copy.
func (p *AssetFeedProvider) series(asset, kind string, days int, day time.Time) ([]ChartPoint, bool) {
	key := fmt.Sprintf("%s|%s|%d", asset, kind, days)
	now := p.now().UTC()

	p.mu.Lock()
	entry, have := p.cache[key]
	// An answer is reused for a day, but only if it was fetched after the asked day was over: otherwise it cannot
	// contain that day, however young it is.
	if have && now.Sub(entry.fetchedAt) < cacheTTL && !entry.fetchedAt.Before(day.AddDate(0, 0, 1)) {
		p.mu.Unlock()
		return entry.points, true
	}
	if now.Before(p.pausedUntil) || now.Before(p.failedUntil[key]) {
		p.mu.Unlock()
		return entry.points, have
	}
	p.mu.Unlock()

	chart, err := p.client.Chart(context.Background(), ChartQuery{Class: "crypto", Identifier: asset, Kind: kind, Days: days})
	if err == nil && len(chart.Points) == 0 {
		err = errors.New("answer has no points")
	}
	if err != nil {
		p.mu.Lock()
		var service *serviceError
		if errors.As(err, &service) {
			p.pausedUntil = now.Add(retryAfterFailure)
		} else {
			p.failedUntil[key] = now.Add(cacheTTL)
		}
		p.mu.Unlock()
		p.warn("[ASSETFEED] %s %s: %v; continuing without it", asset, kind, err)
		return entry.points, have
	}

	// The newest day of the series is the UTC day that is still being counted; it is never ready.
	today := now.Truncate(24 * time.Hour)
	finished := make([]ChartPoint, 0, len(chart.Points))
	for _, point := range chart.Points {
		if point.Date.Before(today) {
			finished = append(finished, point)
		}
	}
	p.mu.Lock()
	p.cache[key] = cacheEntry{points: finished, fetchedAt: now}
	delete(p.failedUntil, key)
	p.mu.Unlock()
	return finished, true
}

// windowFor picks the smallest days value the API accepts that reaches back n days from day, counting the day in
// progress. ok is false when even the longest window is too short.
func windowFor(now, day time.Time, n int) (int, bool) {
	age := int(now.Truncate(24*time.Hour).Sub(day) / (24 * time.Hour))
	if age < 0 {
		age = 0
	}
	need := age + n
	for _, window := range windows {
		if need <= window {
			return window, true
		}
	}
	return 0, false
}

// baseAsset turns a trading pair into the asset it is about: BTCUSDC -> BTC. It returns "" when the pair has no
// known quote asset or nothing is left once the quote is removed.
func baseAsset(pair string) string {
	pair = strings.ToUpper(strings.TrimSpace(pair))
	for _, quote := range quoteAssets {
		if strings.HasSuffix(pair, quote) {
			return strings.TrimSuffix(pair, quote)
		}
	}
	return ""
}
