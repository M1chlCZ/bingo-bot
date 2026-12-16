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
	"unicode"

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
	// refetchInterval is the shortest time between two requests for the same chart. An answer is reused for as long as it
	// contains the day that was asked for; when it does not (yesterday is published some hours after midnight UTC), the
	// chart is asked for again, but never more often than this.
	refetchInterval = time.Hour
	// retryAfterFailure is how long the whole service is left alone after the connection or the service failed.
	retryAfterFailure = 15 * time.Minute
	// retryAfterAssetError is how long one asset is left alone after the service answered about it with an error.
	retryAfterAssetError = 24 * time.Hour

	maxResponseBytes = 1 << 20
	// maxErrorBodyBytes and maxErrorMessageRunes bound what is read and kept of an error answer.
	maxErrorBodyBytes    = 64 << 10
	maxErrorMessageRunes = 500

	dayLayout = "2006-01-02"
)

// windows are the history lengths the API accepts for days, smallest first.
var windows = []int{3, 7, 14, 30, 90, 180, 365}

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
	Days       int    // 3, 7, 14, 30, 90, 180 or 365
}

// ChartPoint is one UTC day of a series. Value is NaN when the API sent null.
type ChartPoint struct {
	Date  time.Time
	Value float64
}

// Chart is a daily series, oldest first. The API sends finished days only, and the newest one is yesterday or, while
// the data is late, the day before.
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

// tierRestrictedError is the answer of a key that may not read this chart (HTTP 403, code tier_restricted). It is about
// the key and the chart asked for, not about the service, so it does not pause the other charts. Its text carries the
// message the server sent, which names the limit of the key and whom to contact.
type tierRestrictedError struct{ err error }

func (e *tierRestrictedError) Error() string { return e.err.Error() }
func (e *tierRestrictedError) Unwrap() error { return e.err }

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

	if resp.StatusCode != http.StatusOK {
		errBody, _ := io.ReadAll(io.LimitReader(resp.Body, maxErrorBodyBytes))
		code, message := parseAPIError(errBody)
		failure := statusError(resp.StatusCode, code, message)
		switch {
		case resp.StatusCode == http.StatusForbidden && code == "tier_restricted":
			return Chart{}, &tierRestrictedError{err: failure}
		case resp.StatusCode >= 500, resp.StatusCode == http.StatusTooManyRequests,
			resp.StatusCode == http.StatusUnauthorized, resp.StatusCode == http.StatusForbidden:
			return Chart{}, &serviceError{err: failure}
		}
		return Chart{}, failure
	}

	body, err := io.ReadAll(io.LimitReader(resp.Body, maxResponseBytes))
	if err != nil {
		return Chart{}, &serviceError{err: err}
	}
	return parseChart(body)
}

// parseAPIError reads error.code and error.message from an error answer. Both are empty when the body is anything else.
func parseAPIError(body []byte) (code, message string) {
	var parsed struct {
		Error struct {
			Code    string `json:"code"`
			Message string `json:"message"`
		} `json:"error"`
	}
	if json.Unmarshal(body, &parsed) != nil {
		return "", ""
	}
	return strings.TrimSpace(parsed.Error.Code), cleanMessage(parsed.Error.Message)
}

// cleanMessage keeps a server message as it is, except that control characters (a new line would split a log entry)
// become spaces and an absurdly long text is cut.
func cleanMessage(message string) string {
	message = strings.Join(strings.Fields(strings.Map(func(r rune) rune {
		if unicode.IsControl(r) {
			return ' '
		}
		return r
	}, message)), " ")
	if runes := []rune(message); len(runes) > maxErrorMessageRunes {
		message = string(runes[:maxErrorMessageRunes]) + "..."
	}
	return message
}

// statusError describes a failed HTTP answer, with the code and the message of the server when it sent them.
func statusError(status int, code, message string) error {
	text := fmt.Sprintf("HTTP %d", status)
	if code != "" {
		text += " " + code
	}
	if message != "" {
		text += ": " + message
	}
	return errors.New(text)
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
	points []ChartPoint
}

// has reports whether the answer contains the day, whatever its value is.
func (e cacheEntry) has(day time.Time) bool {
	i := sort.Search(len(e.points), func(i int) bool { return !e.points[i].Date.Before(day) })
	return i < len(e.points) && e.points[i].Date.Equal(day)
}

// AssetFeedProvider serves daily readings from a ChartClient. An answer is kept for as long as it contains the day that
// is asked for; when it does not, the chart is requested again, at most once an hour. It throws away the day that is
// still in progress, and on any failure logs a warning and returns nothing instead of blocking the caller.
type AssetFeedProvider struct {
	client ChartClient
	now    func() time.Time
	warn   func(format string, args ...interface{})

	mu          sync.Mutex
	cache       map[string]cacheEntry
	lastRequest map[string]time.Time
	failedUntil map[string]time.Time
	pausedUntil time.Time
	// warnedOn is the UTC calendar day on which each kind of warning was last logged; see warnDaily.
	warnedOn map[string]string
}

// NewAssetFeedProvider wraps client. Use AssetFeedSettings.NewProvider to build one from the environment.
func NewAssetFeedProvider(client ChartClient) *AssetFeedProvider {
	return &AssetFeedProvider{
		client:      client,
		now:         func() time.Time { return time.Now().UTC() },
		warn:        logger.Warnf,
		cache:       make(map[string]cacheEntry),
		lastRequest: make(map[string]time.Time),
		failedUntil: make(map[string]time.Time),
		warnedOn:    make(map[string]string),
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
//
// A cached answer is used only if it contains the asked day. Otherwise the chart is requested again, but not more than
// once per refetchInterval, so a day that the API has not published yet costs one request an hour; until it is
// there, the older answer is returned and the gate finds no reading for that day and lets the entry through.
func (p *AssetFeedProvider) series(asset, kind string, days int, day time.Time) ([]ChartPoint, bool) {
	key := fmt.Sprintf("%s|%s|%d", asset, kind, days)
	now := p.now().UTC()

	p.mu.Lock()
	entry, have := p.cache[key]
	if have && entry.has(day) {
		p.mu.Unlock()
		return entry.points, true
	}
	if last, asked := p.lastRequest[key]; (asked && now.Sub(last) < refetchInterval) ||
		now.Before(p.pausedUntil) || now.Before(p.failedUntil[key]) {
		p.mu.Unlock()
		return entry.points, have
	}
	p.lastRequest[key] = now
	p.mu.Unlock()

	chart, err := p.client.Chart(context.Background(), ChartQuery{Class: "crypto", Identifier: asset, Kind: kind, Days: days})
	if err == nil && len(chart.Points) == 0 {
		err = errors.New("answer has no points")
	}
	if err != nil {
		var service *serviceError
		var restricted *tierRestrictedError
		p.mu.Lock()
		switch {
		case errors.As(err, &service):
			p.pausedUntil = now.Add(retryAfterFailure)
		case errors.As(err, &restricted):
			// Asked again after refetchInterval: the key may be given more access in the meantime.
		default:
			p.failedUntil[key] = now.Add(retryAfterAssetError)
		}
		p.mu.Unlock()
		if restricted != nil {
			// The server's message is shown as it is. It is the same for every chart, so say it once a day.
			p.warnDaily("restricted|"+err.Error(), now, "[ASSETFEED] %s %s: %v; continuing without it", asset, kind, err)
		} else {
			p.warn("[ASSETFEED] %s %s: %v; continuing without it", asset, kind, err)
		}
		return entry.points, have
	}

	// The API sends finished days only; should it ever send the UTC day that is still being counted, it is not used.
	today := now.Truncate(24 * time.Hour)
	finished := make([]ChartPoint, 0, len(chart.Points))
	for _, point := range chart.Points {
		if point.Date.Before(today) {
			finished = append(finished, point)
		}
	}
	fresh := cacheEntry{points: finished}
	p.mu.Lock()
	p.cache[key] = fresh
	delete(p.failedUntil, key)
	p.mu.Unlock()

	if !fresh.has(day) {
		newest := "none"
		if len(finished) > 0 {
			newest = finished[len(finished)-1].Date.Format(dayLayout)
		}
		p.warnDaily("missing", now, "[ASSETFEED] data for %s is not published yet (%s %s, newest day %s); entries are not vetoed until it is, checking again within the hour",
			day.Format(dayLayout), asset, kind, newest)
	}
	return finished, true
}

// warnDaily logs a warning at most once per UTC calendar day for each topic, however many calls hit the same problem.
func (p *AssetFeedProvider) warnDaily(topic string, now time.Time, format string, args ...interface{}) {
	today := now.UTC().Format(dayLayout)
	p.mu.Lock()
	if p.warnedOn[topic] == today {
		p.mu.Unlock()
		return
	}
	p.warnedOn[topic] = today
	p.mu.Unlock()
	p.warn(format, args...)
}

// windowFor picks the smallest days value the API accepts that reaches back n days from day. It counts the day in
// progress as well, which leaves room for the newest finished day being the day before yesterday while the data is
// late. ok is false when even the longest window is too short.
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
