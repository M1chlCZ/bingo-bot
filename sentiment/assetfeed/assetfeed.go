package assetfeed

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
	"github.com/M1chlCZ/bingo-bot/sentiment"
)

// The AssetFeed provider is optional and off by default. It is the only code in this package that talks to the
// network, and it only does so once it has been switched on with ASSETFEED_ENABLED and given a key in
// ASSETFEED_API_KEY. Whatever goes wrong, it answers "no data", which the gates treat as "no veto".
const (
	// EnvAssetFeedEnabled is the variable behind the -assetfeed flag. Unset, false or 0 is off; any other value is on.
	EnvAssetFeedEnabled = "ASSETFEED_ENABLED"
	// EnvAssetFeedKey is the only place the API key is read from.
	EnvAssetFeedKey = "ASSETFEED_API_KEY"
	// EnvAssetFeedDays is how many days of history are asked for: 7 (the default), 14, 30, 90, 180 or 365. More than 7
	// needs a key that includes it.
	EnvAssetFeedDays = "ASSETFEED_DAYS"

	assetFeedEndpoint = "https://api.assetfeed.com/api/v2/get_chart_data"

	defaultAssetFeedTimeout = 10 * time.Second
	// defaultDays is the window asked for unless EnvAssetFeedDays says otherwise.
	defaultDays = 7
	// maxDataAge is how many days before today the newest published day may be before it counts as late.
	maxDataAge = 2
	// recheckInterval is the shortest time between two requests for the same chart on one UTC day. An answer with
	// recent enough data is reused until that day ends.
	recheckInterval = 6 * time.Hour
	// retryAfterFailure is how long the whole service is left alone after the connection or the service failed.
	retryAfterFailure = 15 * time.Minute
	// retryAfterAssetError is how long one chart is left alone after the service answered about it with an error.
	retryAfterAssetError = 24 * time.Hour

	maxResponseBytes = 1 << 20
	// maxErrorBodyBytes and maxErrorMessageRunes bound what is read and kept of an error answer.
	maxErrorBodyBytes    = 64 << 10
	maxErrorMessageRunes = 500

	dayLayout = "2006-01-02"
)

// quoteAssets are stripped from the end of a trading pair to get the asset the posts are about.
var quoteAssets = []string{"FDUSD", "USDT", "USDC", "BUSD", "TUSD", "USDP", "EURI", "DAI", "EUR", "GBP", "TRY", "RUB", "BRL", "UAH"}

// AssetFeedSettings is the switch and the key of the provider, read from the environment.
type AssetFeedSettings struct {
	Enabled bool
	APIKey  string
	// Days is the text of EnvAssetFeedDays; empty means 7.
	Days string
	// Timeout is how long one request may take; zero means 10 seconds.
	Timeout time.Duration
}

// AssetFeedSettingsFromEnv reads ASSETFEED_API_KEY and ASSETFEED_DAYS through getenv (os.Getenv in the bot). Whether
// the provider is Enabled is left to the caller.
func AssetFeedSettingsFromEnv(getenv func(string) string) AssetFeedSettings {
	settings := AssetFeedSettings{APIKey: strings.TrimSpace(getenv(EnvAssetFeedKey)), Days: strings.TrimSpace(getenv(EnvAssetFeedDays))}
	return settings
}

// parseDays reads the days setting. The API accepts only these lengths; 3 is too short for the gate.
func parseDays(text string) (int, error) {
	if text == "" {
		return defaultDays, nil
	}
	switch text {
	case "7", "14", "30", "90", "180", "365":
		return strconv.Atoi(text)
	}
	return 0, fmt.Errorf("%s must be 7, 14, 30, 90, 180 or 365, not %q", EnvAssetFeedDays, text)
}

// NewProvider returns the provider, or nil and no error when the settings are off. A missing key is an error; the
// caller is expected to log it and carry on without a provider.
func (s AssetFeedSettings) NewProvider() (sentiment.Provider, error) {
	if !s.Enabled {
		return nil, nil
	}
	if strings.TrimSpace(s.APIKey) == "" {
		return nil, fmt.Errorf("AssetFeed is enabled but %s is not set", EnvAssetFeedKey)
	}
	days, err := parseDays(s.Days)
	if err != nil {
		return nil, err
	}
	timeout := s.Timeout
	if timeout <= 0 {
		timeout = defaultAssetFeedTimeout
	}
	client, err := NewHTTPChartClient(s.APIKey, timeout)
	if err != nil {
		return nil, err
	}
	provider := NewAssetFeedProvider(client)
	provider.days = days
	return provider, nil
}

// ChartQuery is one request to the chart endpoint.
type ChartQuery struct {
	Class      string // crypto, stock, etf, forex or commodity
	Identifier string // BTC, AAPL
	Kind       string // mentions or index
	Days       int    // 7 unless EnvAssetFeedDays raises it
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
// the key and the chart asked for, not about the service, so it does not pause the other charts.
type tierRestrictedError struct{ err error }

func (e *tierRestrictedError) Error() string { return e.err.Error() }
func (e *tierRestrictedError) Unwrap() error { return e.err }

// quotaError is the answer of a key with no requests left (HTTP 429 with a code that says so, or 402).
// Nothing is asked until resetsAt.
type quotaError struct {
	err      error
	resetsAt time.Time
}

func (e *quotaError) Error() string { return e.err.Error() }
func (e *quotaError) Unwrap() error { return e.err }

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
		code, message, resetsAt := parseAPIError(errBody)
		return Chart{}, refusal(resp.StatusCode, code, message, resetsAt, q.Days)
	}

	body, err := io.ReadAll(io.LimitReader(resp.Body, maxResponseBytes))
	if err != nil {
		return Chart{}, &serviceError{err: err}
	}
	return parseChart(body)
}

// refusal turns a failed HTTP answer into an error that says what happened and what to do. The server's own message is
// kept only for answers that have no wording here.
func refusal(status int, code, message string, resetsAt time.Time, days int) error {
	noneLeft := code == "credits_exhausted" || code == "insufficient_credits" || code == "member_limit_reached"
	switch {
	case status == http.StatusPaymentRequired, status == http.StatusTooManyRequests && noneLeft:
		text := "this key has no requests left for now"
		if !resetsAt.IsZero() {
			text += ", nothing is asked until " + resetsAt.UTC().Format(dayLayout)
		}
		return &quotaError{err: errors.New(text), resetsAt: resetsAt}
	case status == http.StatusTooManyRequests:
		return &serviceError{err: errors.New("too many requests in a short time, trying again later")}
	case status == http.StatusUnauthorized:
		return &serviceError{err: errors.New("the API key was not accepted, check " + EnvAssetFeedKey)}
	case status == http.StatusForbidden && code == "tier_restricted":
		if days > defaultDays {
			return &tierRestrictedError{err: fmt.Errorf("this key does not include that many days, set %s to %d", EnvAssetFeedDays, defaultDays)}
		}
		return &tierRestrictedError{err: errors.New("this key does not include this data")}
	case status == http.StatusForbidden:
		return &serviceError{err: errors.New("this account cannot use the data right now, check it at assetfeed.com")}
	case status >= 500:
		return &serviceError{err: statusError(status, code, message)}
	}
	return statusError(status, code, message)
}

// parseAPIError reads error.code, error.message and error.resets_at from an error answer. All are empty when the body
// is anything else.
func parseAPIError(body []byte) (code, message string, resetsAt time.Time) {
	var parsed struct {
		Error struct {
			Code     string `json:"code"`
			Message  string `json:"message"`
			ResetsAt string `json:"resets_at"`
		} `json:"error"`
	}
	if json.Unmarshal(body, &parsed) != nil {
		return "", "", time.Time{}
	}
	// A missing or unreadable resets_at stays the zero time.
	resetsAt, _ = time.Parse(time.RFC3339, parsed.Error.ResetsAt)
	return strings.TrimSpace(parsed.Error.Code), cleanMessage(parsed.Error.Message), resetsAt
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
	points  []ChartPoint
	fetched time.Time
}

// current reports whether the answer was fetched on the UTC day of now and its newest day is not late.
func (e cacheEntry) current(now time.Time) bool {
	today := now.Truncate(24 * time.Hour)
	return len(e.points) > 0 && e.fetched.Truncate(24*time.Hour).Equal(today) &&
		!e.points[len(e.points)-1].Date.Before(today.AddDate(0, 0, -maxDataAge))
}

// AssetFeedProvider serves daily readings from a ChartClient. It asks for 7 days unless told otherwise and keeps an answer
// until the UTC day ends, or for recheckInterval when the newest day in it is late. It throws away the day that is still
// in progress, and on any failure logs a warning and returns nothing instead of blocking the caller.
type AssetFeedProvider struct {
	client ChartClient
	now    func() time.Time
	warn   func(format string, args ...interface{})

	mu          sync.Mutex
	cache       map[string]cacheEntry
	lastRequest map[string]time.Time
	failedUntil map[string]time.Time
	pausedUntil time.Time
	// refusedAll is why everything is paused when the key itself was refused (no requests left, or the window asked
	// for is not included), nil otherwise.
	refusedAll error
	// days is the window asked for.
	days int
	// warnedOn is the UTC calendar day on which each kind of warning was last logged; see warnDaily.
	warnedOn map[string]string
}

// NewAssetFeedGate is the mood gate for live use with AssetFeed. It judges the newest published day, yesterday or the
// day before, against the other days asked for: up to 6 with the default 7 days, at least 3 of them with a value (7 when
// more days are asked for).
func NewAssetFeedGate(provider sentiment.Provider) *sentiment.MoodGate {
	gate := sentiment.NewMoodGate(provider)
	days := defaultDays
	if assetFeed, ok := provider.(*AssetFeedProvider); ok {
		days = assetFeed.days
	}
	gate.LookbackDays, gate.MinHistoryDays, gate.MaxStaleDays = days-1, min(days/2, 7), 1
	return gate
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
		days:        defaultDays,
	}
}

// Readings implements Provider. Only pairs that map to a crypto asset (BTCUSDC -> BTC) are served.
func (p *AssetFeedProvider) Readings(pair string, day time.Time, n int) []sentiment.Reading {
	return p.readings(pair, day, n, true)
}

// MentionReadings is Readings without the index, at half the requests. MoodGate asks for the index only after the
// mentions have spiked.
func (p *AssetFeedProvider) MentionReadings(pair string, day time.Time, n int) []sentiment.Reading {
	return p.readings(pair, day, n, false)
}

func (p *AssetFeedProvider) readings(pair string, day time.Time, n int, withIndex bool) []sentiment.Reading {
	if p == nil || p.client == nil || n <= 0 {
		return nil
	}
	asset := baseAsset(pair)
	if asset == "" {
		return nil
	}
	day = day.UTC().Truncate(24 * time.Hour)
	// Nothing older than this can be in an answer, so there is nothing to ask for.
	if day.Before(p.now().UTC().Truncate(24*time.Hour).AddDate(0, 0, -(p.days + maxDataAge))) {
		return nil
	}

	mentions, ok := p.series(asset, "mentions")
	if !ok {
		return nil
	}
	var index []ChartPoint
	if withIndex {
		if index, ok = p.series(asset, "index"); !ok {
			return nil
		}
	}

	out := mergeReadings(mentions, index, day.AddDate(0, 0, -(n-1)), day)
	if len(out) == 0 {
		return nil
	}
	return out
}

// mergeReadings joins the two series by date. The window is the calendar days from..to; a day without a value does
// not pull an older one into it, and a day with neither value is left out.
func mergeReadings(mentions, index []ChartPoint, from, to time.Time) []sentiment.Reading {
	byDay := make(map[time.Time]*sentiment.Reading)
	add := func(points []ChartPoint, set func(*sentiment.Reading, float64)) {
		for _, point := range points {
			if point.Date.After(to) || point.Date.Before(from) {
				continue
			}
			reading, found := byDay[point.Date]
			if !found {
				reading = &sentiment.Reading{Day: point.Date, Index: math.NaN(), Mentions: math.NaN()}
				byDay[point.Date] = reading
			}
			set(reading, point.Value)
		}
	}
	add(mentions, func(r *sentiment.Reading, v float64) { r.Mentions = v })
	add(index, func(r *sentiment.Reading, v float64) { r.Index = v })

	out := make([]sentiment.Reading, 0, len(byDay))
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
// A current answer is reused. Otherwise the chart is requested again, but not more than once per recheckInterval on one
// UTC day; until then the older answer is returned.
func (p *AssetFeedProvider) series(asset, kind string) ([]ChartPoint, bool) {
	key := asset + "|" + kind
	now := p.now().UTC()
	today := now.Truncate(24 * time.Hour)

	p.mu.Lock()
	entry, have := p.cache[key]
	if have && entry.current(now) {
		p.mu.Unlock()
		return entry.points, true
	}
	if p.refusedAll != nil && now.Before(p.pausedUntil) {
		why := p.refusedAll
		p.mu.Unlock()
		p.warnDaily("refused", now, "[ASSETFEED] %v; entries are not vetoed", why)
		return entry.points, have
	}
	last, asked := p.lastRequest[key]
	if (asked && last.Truncate(24*time.Hour).Equal(today) && now.Sub(last) < recheckInterval) ||
		now.Before(p.pausedUntil) || now.Before(p.failedUntil[key]) {
		p.mu.Unlock()
		return entry.points, have
	}
	p.lastRequest[key] = now
	p.mu.Unlock()

	chart, err := p.client.Chart(context.Background(), ChartQuery{Class: "crypto", Identifier: asset, Kind: kind, Days: p.days})
	if err == nil && len(chart.Points) == 0 {
		err = errors.New("answer has no points")
	}
	if err != nil {
		var service *serviceError
		var restricted *tierRestrictedError
		var quota *quotaError
		p.mu.Lock()
		switch {
		case errors.As(err, &quota):
			p.refusedAll = quota
			p.pausedUntil = quota.resetsAt
			if !quota.resetsAt.After(now) {
				p.pausedUntil = now.Add(retryAfterAssetError)
			}
		case errors.As(err, &service):
			p.refusedAll = nil
			p.pausedUntil = now.Add(retryAfterFailure)
		case errors.As(err, &restricted):
			// A window longer than the default is refused for every chart alike, so asking for the others is pointless.
			if p.days > defaultDays {
				p.refusedAll = restricted
				p.pausedUntil = now.Add(retryAfterAssetError)
			} else {
				p.failedUntil[key] = now.Add(retryAfterAssetError)
			}
		default:
			p.failedUntil[key] = now.Add(retryAfterAssetError)
		}
		p.mu.Unlock()
		if quota != nil {
			p.warnDaily("refused", now, "[ASSETFEED] %v; entries are not vetoed", err)
		} else if restricted != nil {
			// It is the same for every chart, so say it once a day.
			topic := "restricted|" + err.Error()
			if p.days > defaultDays {
				topic = "refused"
			}
			p.warnDaily(topic, now, "[ASSETFEED] %s %s: %v; continuing without it", asset, kind, err)
		} else {
			p.warn("[ASSETFEED] %s %s: %v; continuing without it", asset, kind, err)
		}
		return entry.points, have
	}

	// The API sends finished days only; should it ever send the UTC day that is still being counted, it is not used.
	finished := make([]ChartPoint, 0, len(chart.Points))
	for _, point := range chart.Points {
		if point.Date.Before(today) {
			finished = append(finished, point)
		}
	}
	fresh := cacheEntry{points: finished, fetched: now}
	p.mu.Lock()
	// An answer with no finished day does not replace an older one that has some.
	if old := p.cache[key]; len(finished) == 0 && len(old.points) > 0 {
		fresh = old
	}
	p.cache[key] = fresh
	p.refusedAll = nil
	delete(p.failedUntil, key)
	p.mu.Unlock()

	if !fresh.current(now) {
		newest := "none"
		if len(fresh.points) > 0 {
			newest = fresh.points[len(fresh.points)-1].Date.Format(dayLayout)
		}
		p.warnDaily("late", now, "[ASSETFEED] data is late (%s %s, newest day %s); entries are not vetoed until newer data arrives",
			asset, kind, newest)
	}
	return fresh.points, true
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
