package assetfeed

import (
	"context"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/M1chlCZ/bingo-bot/sentiment"
)

func day(text string) time.Time {
	parsed, err := time.Parse(dayLayout, text)
	if err != nil {
		panic(err)
	}
	return parsed
}

// fakeChart is a ChartClient that never touches the network.
type fakeChart struct {
	mu      sync.Mutex
	calls   []ChartQuery
	respond func(q ChartQuery) (Chart, error)
}

func (f *fakeChart) Chart(_ context.Context, q ChartQuery) (Chart, error) {
	f.mu.Lock()
	f.calls = append(f.calls, q)
	f.mu.Unlock()
	return f.respond(q)
}

func (f *fakeChart) callCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.calls)
}

// chartEnding gives n daily points ending at last (inclusive), each worth value(i) with i counting from the oldest.
func chartEnding(last string, n int, value func(i int) float64) Chart {
	end := day(last)
	points := make([]ChartPoint, 0, n)
	for i := 0; i < n; i++ {
		points = append(points, ChartPoint{Date: end.AddDate(0, 0, -(n - 1 - i)), Value: value(i)})
	}
	return Chart{Points: points}
}

func constant(v float64) func(int) float64 { return func(int) float64 { return v } }

// harness builds a provider with a controllable clock and a captured warning log.
type harness struct {
	provider *AssetFeedProvider
	client   *fakeChart
	now      time.Time
	warnings []string
}

func newHarness(respond func(q ChartQuery) (Chart, error)) *harness {
	h := &harness{client: &fakeChart{respond: respond}, now: time.Date(2026, 12, 10, 8, 0, 0, 0, time.UTC)}
	h.provider = NewAssetFeedProvider(h.client)
	h.provider.now = func() time.Time { return h.now }
	h.provider.warn = func(format string, args ...interface{}) {
		h.warnings = append(h.warnings, fmt.Sprintf(format, args...))
	}
	return h
}

// steadyFeed answers every query with 40 days ending on the day given, 1000 mentions and a calm index.
func steadyFeed(last string) func(ChartQuery) (Chart, error) {
	return func(q ChartQuery) (Chart, error) {
		if q.Kind == "index" {
			return chartEnding(last, 40, constant(55)), nil
		}
		return chartEnding(last, 40, constant(1000)), nil
	}
}

// The switch belongs to main (-assetfeed, ASSETFEED_ENABLED); the settings read only the key and the window.
func TestSettingsReadTheKeyButDoNotSwitchThemselvesOn(t *testing.T) {
	env := map[string]string{EnvAssetFeedEnabled: "true", EnvAssetFeedKey: " test-key "}
	settings := AssetFeedSettingsFromEnv(func(key string) string { return env[key] })
	if settings.Enabled || settings.APIKey != "test-key" {
		t.Fatalf("unexpected settings: enabled=%v keyLen=%d", settings.Enabled, len(settings.APIKey))
	}
	if provider, err := settings.NewProvider(); provider != nil || err != nil {
		t.Fatalf("disabled settings must give no provider and no error, got %v %v", provider, err)
	}
	settings.Enabled = true
	if provider, err := settings.NewProvider(); provider == nil || err != nil {
		t.Fatalf("want a provider, got %v %v", provider, err)
	}
}

func TestSettingsEnabledWithoutKeyIsAnError(t *testing.T) {
	settings := AssetFeedSettings{Enabled: true}
	provider, err := settings.NewProvider()
	if provider != nil || err == nil || !strings.Contains(err.Error(), "ASSETFEED_API_KEY") {
		t.Fatalf("want an error naming the variable, got %v %v", provider, err)
	}
}

func TestBaseAssetStripsTheQuote(t *testing.T) {
	cases := map[string]string{
		"BTCUSDC": "BTC", "ETHUSDT": "ETH", "DOGEFDUSD": "DOGE", "SOLEUR": "SOL", "SANDUSDC": "SAND",
		"USDC": "", "BTC": "", "": "",
	}
	for pair, want := range cases {
		if got := baseAsset(pair); got != want {
			t.Errorf("baseAsset(%q) = %q, want %q", pair, got, want)
		}
	}
}

func TestReadingsMergeMentionsAndIndexAndAskForCryptoDaily(t *testing.T) {
	h := newHarness(steadyFeed("2026-12-09"))
	got := h.provider.Readings("BTCUSDC", day("2026-12-09"), 15)
	if len(got) != 15 {
		t.Fatalf("want 15 readings, got %d", len(got))
	}
	last := got[len(got)-1]
	if !last.Day.Equal(day("2026-12-09")) || last.Index != 55 || last.Mentions != 1000 {
		t.Errorf("last reading wrong: %+v", last)
	}
	if h.client.callCount() != 2 {
		t.Fatalf("want one request per kind, got %d", h.client.callCount())
	}
	for _, q := range h.client.calls {
		if q.Class != "crypto" || q.Identifier != "BTC" || q.Days != 7 {
			t.Errorf("unexpected query %+v", q)
		}
	}
}

func TestNothingIsRequestedForAPairWithoutABase(t *testing.T) {
	h := newHarness(steadyFeed("2026-12-09"))
	if got := h.provider.Readings("USDC", day("2026-12-09"), 15); got != nil {
		t.Fatalf("want nil, got %v", got)
	}
	if h.client.callCount() != 0 {
		t.Fatal("no request expected")
	}
}

func TestReadingsNeverGoBeyondTheAskedDayAndKeepTheNewestN(t *testing.T) {
	h := newHarness(steadyFeed("2026-12-09"))
	got := h.provider.Readings("BTCUSDC", day("2026-12-05"), 3)
	if len(got) != 3 || !got[2].Day.Equal(day("2026-12-05")) || !got[0].Day.Equal(day("2026-12-03")) {
		t.Fatalf("want 12-03..12-05, got %+v", got)
	}
}

func TestUnfinishedLastDayIsDropped(t *testing.T) {
	// The feed ends on the current UTC day (2026-12-10), which is still being counted.
	h := newHarness(func(q ChartQuery) (Chart, error) {
		if q.Kind == "index" {
			return chartEnding("2026-12-10", 40, constant(55)), nil
		}
		return chartEnding("2026-12-10", 40, constant(1000)), nil
	})
	got := h.provider.Readings("BTCUSDC", day("2026-12-10"), 5)
	if len(got) == 0 {
		t.Fatal("finished days must still be served")
	}
	for _, r := range got {
		if !r.Day.Before(day("2026-12-10")) {
			t.Fatalf("the unfinished day leaked: %+v", r)
		}
	}
	if !got[len(got)-1].Day.Equal(day("2026-12-09")) {
		t.Fatalf("newest day should be 2026-12-09, got %v", got[len(got)-1].Day)
	}
}

func TestNullValuesBecomeMissingNotZero(t *testing.T) {
	h := newHarness(func(q ChartQuery) (Chart, error) {
		if q.Kind == "index" {
			return chartEnding("2026-12-09", 40, func(i int) float64 {
				if i >= 38 { // the last two days have too few posts for an index
					return math.NaN()
				}
				return 55
			}), nil
		}
		return chartEnding("2026-12-09", 40, constant(1000)), nil
	})
	got := h.provider.Readings("BTCUSDC", day("2026-12-09"), 2)
	if len(got) != 2 {
		t.Fatalf("want 2 readings, got %d", len(got))
	}
	for _, r := range got {
		if r.HasIndex() || !r.HasMentions() {
			t.Errorf("index must be missing and mentions present: %+v", r)
		}
	}
}

func TestADayWithNoValueAtAllIsLeftOut(t *testing.T) {
	h := newHarness(func(q ChartQuery) (Chart, error) {
		return chartEnding("2026-12-09", 40, func(i int) float64 {
			if i == 39 {
				return math.NaN()
			}
			return 10
		}), nil
	})
	got := h.provider.Readings("BTCUSDC", day("2026-12-09"), 3)
	if len(got) != 2 || !got[1].Day.Equal(day("2026-12-08")) {
		t.Fatalf("want the empty day left out, got %+v", got)
	}
}

func TestNetworkErrorFailsOpenWarnsAndDoesNotRetryAtOnce(t *testing.T) {
	h := newHarness(func(ChartQuery) (Chart, error) {
		return Chart{}, &serviceError{err: errors.New("dial tcp: i/o timeout")}
	})
	gate := sentiment.NewMoodGate(h.provider)
	at := time.Date(2026, 12, 10, 8, 0, 0, 0, time.UTC)

	for _, pair := range []string{"BTCUSDC", "ETHUSDC", "SOLUSDC"} {
		if blocked, _ := gate.BlocksEntry(pair, at); blocked {
			t.Fatalf("%s: a feed that is down must never block", pair)
		}
	}
	if len(h.warnings) == 0 || !strings.Contains(h.warnings[0], "i/o timeout") {
		t.Fatalf("want a warning that names the cause, got %v", h.warnings)
	}
	if h.client.callCount() != 1 {
		t.Fatalf("a down service must be asked once, then left alone for a while; got %d requests", h.client.callCount())
	}

	// The same chart is not asked for again for some hours, even though the pause for the service is shorter.
	h.now = h.now.Add(retryAfterFailure + time.Minute)
	gate.BlocksEntry("BTCUSDC", at.Add(retryAfterFailure+time.Minute))
	if h.client.callCount() != 1 {
		t.Fatalf("the same chart must wait for the recheck interval, got %d requests", h.client.callCount())
	}

	h.now = h.now.Add(recheckInterval)
	gate.BlocksEntry("BTCUSDC", at.Add(retryAfterFailure+recheckInterval+time.Minute))
	if h.client.callCount() < 2 {
		t.Fatal("after the pause the service must be tried again")
	}
}

func TestAnErrorForOneAssetDoesNotSilenceTheOthers(t *testing.T) {
	h := newHarness(func(q ChartQuery) (Chart, error) {
		if q.Identifier == "SAND" {
			return Chart{}, errors.New("asset not covered")
		}
		return steadyFeed("2026-12-09")(q)
	})
	if got := h.provider.Readings("SANDUSDC", day("2026-12-09"), 5); got != nil {
		t.Fatalf("want nil for the failing asset, got %v", got)
	}
	if got := h.provider.Readings("BTCUSDC", day("2026-12-09"), 5); len(got) != 5 {
		t.Fatalf("a healthy asset must still be served, got %d readings", len(got))
	}
	if len(h.warnings) != 1 {
		t.Fatalf("want exactly one warning, got %v", h.warnings)
	}
	// The failing asset is not hammered either.
	before := h.client.callCount()
	h.provider.Readings("SANDUSDC", day("2026-12-09"), 5)
	if h.client.callCount() != before {
		t.Fatal("a failing asset must not be requested again at once")
	}
}

func TestAnEmptyOrUnsuccessfulAnswerFailsOpen(t *testing.T) {
	h := newHarness(func(ChartQuery) (Chart, error) { return Chart{}, nil })
	if got := h.provider.Readings("BTCUSDC", day("2026-12-09"), 5); got != nil {
		t.Fatalf("want nil, got %v", got)
	}
	gate := sentiment.NewMoodGate(h.provider)
	if blocked, _ := gate.BlocksEntry("BTCUSDC", time.Date(2026, 12, 10, 8, 0, 0, 0, time.UTC)); blocked {
		t.Fatal("no data must not block")
	}
}

func TestStaleDataIsKeptWhenARefreshFails(t *testing.T) {
	failing := false
	h := newHarness(func(q ChartQuery) (Chart, error) {
		if failing {
			return Chart{}, &serviceError{err: errors.New("HTTP 503")}
		}
		return steadyFeed("2026-12-09")(q)
	})
	if len(h.provider.Readings("BTCUSDC", day("2026-12-09"), 5)) != 5 {
		t.Fatal("first read must work")
	}
	failing = true
	h.now = h.now.Add(24 * time.Hour) // 2026-12-11 08:00: the 10th is asked for and the cached answer ends on the 9th
	got := h.provider.Readings("BTCUSDC", day("2026-12-10"), 5)
	if len(got) != 4 || !got[len(got)-1].Day.Equal(day("2026-12-09")) {
		t.Fatalf("old readings are still true and must be served when the refresh fails, got %+v", got)
	}
	if len(h.warnings) == 0 {
		t.Fatal("the failed refresh must be reported")
	}
}

func TestMoodGateBlocksOnAFeedThatShowsASourSpike(t *testing.T) {
	h := newHarness(func(q ChartQuery) (Chart, error) {
		if q.Kind == "index" {
			return chartEnding("2026-12-10", 40, func(i int) float64 {
				if i == 38 { // 2026-12-09
					return 30
				}
				return 55
			}), nil
		}
		return chartEnding("2026-12-10", 40, func(i int) float64 {
			if i == 38 {
				return 2500
			}
			return 1000
		}), nil
	})
	gate := sentiment.NewMoodGate(h.provider)
	blocked, reason := gate.BlocksEntry("BTCUSDC", time.Date(2026, 12, 10, 8, 0, 0, 0, time.UTC))
	if !blocked || reason == "" {
		t.Fatalf("want a block with a reason, got %v %q", blocked, reason)
	}
}

// roundTripFunc lets a test stand in for the network.
type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func respond(status int, body string) *http.Response {
	return &http.Response{StatusCode: status, Body: io.NopCloser(strings.NewReader(body)), Header: make(http.Header)}
}

func clientWith(t *testing.T, rt roundTripFunc) *HTTPChartClient {
	t.Helper()
	client, err := NewHTTPChartClient("test-only-token", 2*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	client.http.Transport = rt
	return client
}

func TestHTTPClientSendsTheDocumentedRequest(t *testing.T) {
	var got *http.Request
	client := clientWith(t, func(r *http.Request) (*http.Response, error) {
		got = r
		return respond(200, `{"success":true,"data":{"asset":"BTC","kind":"mentions","unit":"posts","days":7,"series":[{"date":"2026-12-08","value":1200},{"date":"2026-12-09","value":null}]}}`), nil
	})
	chart, err := client.Chart(context.Background(), ChartQuery{Class: "crypto", Identifier: "BTC", Kind: "mentions", Days: 7})
	if err != nil {
		t.Fatal(err)
	}
	if got.Method != http.MethodGet || got.URL.Host != "api.assetfeed.com" || got.URL.Path != "/api/v2/get_chart_data" {
		t.Errorf("wrong endpoint: %s %s", got.Method, got.URL)
	}
	query := got.URL.Query()
	if query.Get("class") != "crypto" || query.Get("identifier") != "BTC" || query.Get("kind") != "mentions" || query.Get("days") != "7" {
		t.Errorf("wrong parameters: %v", query)
	}
	if got.Header.Get("X-Api-Token") != "test-only-token" {
		t.Error("the key must travel in the X-Api-Token header")
	}
	if strings.Contains(got.URL.String(), "test-only-token") {
		t.Error("the key must not appear in the URL")
	}
	if len(chart.Points) != 2 || chart.Points[0].Value != 1200 || !math.IsNaN(chart.Points[1].Value) {
		t.Fatalf("a null value must come back as NaN: %+v", chart.Points)
	}
	if !chart.Points[1].Date.Equal(day("2026-12-09")) {
		t.Errorf("bad date: %v", chart.Points[1].Date)
	}
}

func TestHTTPClientErrorsAreClassified(t *testing.T) {
	cases := map[string]struct {
		status  int
		body    string
		service bool
	}{
		"server error":      {500, `oops`, true},
		"bad gateway":       {502, ``, true},
		"rate limited":      {429, `{"success":false}`, true},
		"bad key":           {401, `{"success":false}`, true},
		"forbidden":         {403, `{"success":false}`, true},
		"unknown asset":     {404, `{"success":false}`, false},
		"bad parameter":     {422, `{"success":false}`, false},
		"success false":     {200, `{"success":false}`, false},
		"data is null":      {200, `{"success":true,"data":null}`, false},
		"not json":          {200, `<html>`, false},
		"series is missing": {200, `{"success":true,"data":{"asset":"BTC"}}`, false},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			client := clientWith(t, func(*http.Request) (*http.Response, error) { return respond(c.status, c.body), nil })
			_, err := client.Chart(context.Background(), ChartQuery{Class: "crypto", Identifier: "BTC", Kind: "index", Days: 7})
			if err == nil {
				t.Fatal("want an error")
			}
			var svc *serviceError
			if errors.As(err, &svc) != c.service {
				t.Fatalf("service error = %v, want %v (%v)", !c.service, c.service, err)
			}
			if strings.Contains(err.Error(), "test-only-token") {
				t.Fatal("the key leaked into an error")
			}
		})
	}
}

func TestForbiddenTierRestrictedSaysWhatToDo(t *testing.T) {
	const message = "This key can read the last 30 days. Longer ranges need a higher level; contact the sender of the key."
	body := `{"success":false,"error":{"code":"tier_restricted","message":"` + message + `"}}`
	client := clientWith(t, func(*http.Request) (*http.Response, error) { return respond(403, body), nil })
	_, err := client.Chart(context.Background(), ChartQuery{Class: "crypto", Identifier: "BTC", Kind: "index", Days: 90})
	var restricted *tierRestrictedError
	if !errors.As(err, &restricted) {
		t.Fatalf("want a tier error, got %v", err)
	}
	var svc *serviceError
	if errors.As(err, &svc) {
		t.Fatal("a restriction of the key is not a failure of the service")
	}
	if strings.Contains(err.Error(), message) || !strings.Contains(err.Error(), "set ASSETFEED_DAYS to 7") {
		t.Fatalf("the error must say what to do in our own words, got %q", err)
	}
	if strings.Contains(err.Error(), "test-only-token") {
		t.Fatal("the key leaked into an error")
	}
}

func TestErrorMessagesAreSingleLineAndBounded(t *testing.T) {
	body := `{"success":false,"error":{"code":"unavailable","message":"line one\nline two\r\n` + strings.Repeat("x", 2000) + `"}}`
	client := clientWith(t, func(*http.Request) (*http.Response, error) { return respond(422, body), nil })
	_, err := client.Chart(context.Background(), ChartQuery{Class: "crypto", Identifier: "BTC", Kind: "index", Days: 90})
	if err == nil || strings.ContainsAny(err.Error(), "\r\n") || len(err.Error()) > 700 {
		t.Fatalf("want one bounded line, got %d bytes: %q", len(err.Error()), err)
	}
	if !strings.Contains(err.Error(), "line one line two") {
		t.Fatalf("the text must be kept as it is apart from the line breaks, got %q", err)
	}
}

func TestOtherErrorAnswersKeepTheirMessageToo(t *testing.T) {
	client := clientWith(t, func(*http.Request) (*http.Response, error) {
		return respond(500, `{"success":false,"error":{"code":"server_error","message":"Slow down."}}`), nil
	})
	_, err := client.Chart(context.Background(), ChartQuery{Class: "crypto", Identifier: "BTC", Kind: "index", Days: 7})
	var svc *serviceError
	if !errors.As(err, &svc) || !strings.Contains(err.Error(), "Slow down.") {
		t.Fatalf("want a service error with the message, got %v", err)
	}
}

func TestTierRestrictedIsLoggedOnceADayWithTheServerMessageAndDoesNotPauseOtherCharts(t *testing.T) {
	const message = "This key cannot read this chart."
	h := newHarness(nil)
	client := clientWith(t, func(r *http.Request) (*http.Response, error) {
		if r.URL.Query().Get("identifier") != "BTC" {
			return respond(403, `{"success":false,"error":{"code":"tier_restricted","message":"`+message+`"}}`), nil
		}
		return respond(200, `{"success":true,"data":{"series":[{"date":"2026-12-09","value":5}]}}`), nil
	})
	h.client.respond = func(q ChartQuery) (Chart, error) { return client.Chart(context.Background(), q) }

	for _, pair := range []string{"ETHUSDC", "SOLUSDC"} {
		if got := h.provider.Readings(pair, day("2026-12-09"), 7); got != nil {
			t.Fatalf("%s: want no data, got %v", pair, got)
		}
	}
	if len(h.warnings) != 1 || !strings.Contains(h.warnings[0], "does not include this data") || strings.Contains(h.warnings[0], message) {
		t.Fatalf("want one warning in our own words, got %v", h.warnings)
	}
	if got := h.provider.Readings("BTCUSDC", day("2026-12-09"), 7); len(got) != 1 {
		t.Fatalf("a chart the key may read must still be served, got %v", got)
	}
	if len(h.warnings) != 1 {
		t.Fatalf("no new warning expected, got %v", h.warnings)
	}

	// The next day the same refusal is reported again.
	h.now = h.now.Add(24 * time.Hour)
	h.provider.Readings("ETHUSDC", day("2026-12-10"), 7)
	if len(h.warnings) != 2 || !strings.Contains(h.warnings[1], "does not include this data") {
		t.Fatalf("want the warning again on the next day, got %v", h.warnings)
	}
}

func TestHTTPClientGivesUpAtTheTimeout(t *testing.T) {
	client, err := NewHTTPChartClient("test-only-token", 50*time.Millisecond)
	if err != nil {
		t.Fatal(err)
	}
	client.http.Transport = roundTripFunc(func(r *http.Request) (*http.Response, error) {
		<-r.Context().Done() // a server that never answers
		return nil, r.Context().Err()
	})
	started := time.Now()
	_, err = client.Chart(context.Background(), ChartQuery{Class: "crypto", Identifier: "BTC", Kind: "index", Days: 7})
	var svc *serviceError
	if !errors.As(err, &svc) {
		t.Fatalf("a timeout is a service error, got %v", err)
	}
	if time.Since(started) > 2*time.Second {
		t.Fatal("the timeout did not cut the request short")
	}
	if strings.Contains(err.Error(), "test-only-token") {
		t.Fatal("the key leaked into an error")
	}
}

func TestHTTPClientNeedsAKey(t *testing.T) {
	if _, err := NewHTTPChartClient("  ", time.Second); err == nil {
		t.Fatal("an empty key must be refused")
	}
}

// freeKey behaves like the API with a free key: a window longer than 7 days is refused, an answer holds exactly q.Days
// days and the newest is *newest. The newest day is a mentions spike (2500 against 1000) with the given index.
func freeKey(newest *string, index float64) func(ChartQuery) (Chart, error) {
	return func(q ChartQuery) (Chart, error) {
		if q.Days > 7 {
			return Chart{}, &tierRestrictedError{err: errors.New("HTTP 403 tier_restricted")}
		}
		return chartEnding(*newest, q.Days, func(i int) float64 {
			if q.Kind == "index" {
				if i == q.Days-1 {
					return index
				}
				return 55
			}
			if i == q.Days-1 {
				return 2500
			}
			return 1000
		}), nil
	}
}

func TestSevenDaysEndingTheDayBeforeYesterdayCanBlock(t *testing.T) {
	newest := "2026-12-08" // the clock says 2026-12-10
	h := newHarness(freeKey(&newest, 30))
	blocked, reason := NewAssetFeedGate(h.provider).BlocksEntry("BTCUSDC", h.now)
	if !blocked || !strings.Contains(reason, "2026-12-08") || !strings.Contains(reason, "6-day average") {
		t.Fatalf("want a block about the 8th against 6 days, got %v %q (%v)", blocked, reason, h.warnings)
	}
	if len(h.client.calls) != 2 || h.client.calls[0].Days != 7 || h.client.calls[1].Days != 7 {
		t.Fatalf("want two requests of 7 days, got %+v", h.client.calls)
	}
}

func TestSevenDaysEndingYesterdayCanBlock(t *testing.T) {
	newest := "2026-12-09"
	h := newHarness(freeKey(&newest, 30))
	if blocked, _ := NewAssetFeedGate(h.provider).BlocksEntry("BTCUSDC", h.now); !blocked {
		t.Fatalf("want a block, warnings %v", h.warnings)
	}
}

func TestADayOlderThanTheDayBeforeYesterdayNeverBlocks(t *testing.T) {
	newest := "2026-12-07"
	h := newHarness(freeKey(&newest, 30))
	if blocked, reason := NewAssetFeedGate(h.provider).BlocksEntry("BTCUSDC", h.now); blocked {
		t.Fatalf("an old spike must not block: %q", reason)
	}
}

func TestTheIndexIsOnlyAskedForWhenMentionsSpike(t *testing.T) {
	h := newHarness(steadyFeed("2026-12-08"))
	if blocked, _ := NewAssetFeedGate(h.provider).BlocksEntry("BTCUSDC", h.now); blocked {
		t.Fatal("a quiet day must not block")
	}
	if len(h.client.calls) != 1 || h.client.calls[0].Kind != "mentions" {
		t.Fatalf("want the mentions chart only, got %+v", h.client.calls)
	}
}

func TestANewestDayWithoutAnIndexDoesNotBlock(t *testing.T) {
	newest := "2026-12-08"
	h := newHarness(freeKey(&newest, math.NaN()))
	if blocked, reason := NewAssetFeedGate(h.provider).BlocksEntry("BTCUSDC", h.now); blocked {
		t.Fatalf("a missing index is not zero: %q", reason)
	}
}

func TestAnswerIsReusedForTheRestOfTheUTCDay(t *testing.T) {
	newest := "2026-12-08"
	h := newHarness(freeKey(&newest, 30))
	gate := NewAssetFeedGate(h.provider)
	for hour := 0; hour < 24; hour++ {
		h.now = time.Date(2026, 12, 10, hour, 5, 0, 0, time.UTC)
		if blocked, _ := gate.BlocksEntry("BTCUSDC", h.now); !blocked {
			t.Fatalf("hour %d: want a block", hour)
		}
	}
	if h.client.callCount() != 2 {
		t.Fatalf("want 2 requests for the whole day, got %d", h.client.callCount())
	}
	newest = "2026-12-09"
	h.now = time.Date(2026, 12, 11, 0, 5, 0, 0, time.UTC)
	gate.BlocksEntry("BTCUSDC", h.now)
	if h.client.callCount() != 4 {
		t.Fatalf("want a refetch on the next day, got %d requests", h.client.callCount())
	}
}

func TestLateDataIsAskedAgainAfterSomeHoursOnly(t *testing.T) {
	newest := "2026-12-07"
	h := newHarness(freeKey(&newest, 30))
	gate := NewAssetFeedGate(h.provider)
	for hour := 0; hour < 24; hour++ {
		h.now = time.Date(2026, 12, 10, hour, 5, 0, 0, time.UTC)
		gate.BlocksEntry("BTCUSDC", h.now)
	}
	if h.client.callCount() != 4 { // 00:05, 06:05, 12:05, 18:05
		t.Fatalf("want 4 requests in a day of late data, got %d", h.client.callCount())
	}
	if len(h.warnings) != 1 || !strings.Contains(h.warnings[0], "2026-12-07") {
		t.Fatalf("want one warning naming the newest day, got %v", h.warnings)
	}
}

func TestARefusedWindowIsNotAskedAgainThatDay(t *testing.T) {
	h := newHarness(func(ChartQuery) (Chart, error) {
		return Chart{}, &tierRestrictedError{err: errors.New("HTTP 403 tier_restricted")}
	})
	gate := NewAssetFeedGate(h.provider)
	for hour := 8; hour < 24; hour++ {
		h.now = time.Date(2026, 12, 10, hour, 0, 0, 0, time.UTC)
		gate.BlocksEntry("BTCUSDC", h.now)
	}
	if h.client.callCount() != 1 {
		t.Fatalf("want one request, got %d", h.client.callCount())
	}
}

func TestExhaustedRequestsPauseEverythingUntilTheReset(t *testing.T) {
	client, err := NewHTTPChartClient("test-key", time.Second)
	if err != nil {
		t.Fatal(err)
	}
	calls := 0
	client.http.Transport = roundTripFunc(func(*http.Request) (*http.Response, error) {
		calls++
		body := `{"success":false,"error":{"code":"credits_exhausted","message":"used up","resets_at":"2026-12-20T00:00:00Z"}}`
		return &http.Response{StatusCode: 429, Header: http.Header{}, Body: io.NopCloser(strings.NewReader(body))}, nil
	})
	now := time.Date(2026, 12, 10, 8, 0, 0, 0, time.UTC)
	provider := NewAssetFeedProvider(client)
	provider.now = func() time.Time { return now }
	warnings := 0
	provider.warn = func(string, ...interface{}) { warnings++ }
	gate := NewAssetFeedGate(provider)
	for ; now.Before(time.Date(2026, 12, 19, 23, 0, 0, 0, time.UTC)); now = now.Add(7 * time.Hour) {
		gate.BlocksEntry("BTCUSDC", now)
		gate.BlocksEntry("ETHUSDC", now)
	}
	if calls != 1 || warnings != 10 {
		t.Fatalf("want one request and one warning a day until the reset, got %d and %d", calls, warnings)
	}
	now = time.Date(2026, 12, 20, 0, 5, 0, 0, time.UTC)
	gate.BlocksEntry("BTCUSDC", now)
	if calls != 2 {
		t.Fatalf("want a new request after the reset, got %d", calls)
	}
}

func TestDaysSettingComesFromTheEnvironment(t *testing.T) {
	for value, want := range map[string]int{"": 7, "7": 7, "30": 30, " 365 ": 365} {
		env := map[string]string{EnvAssetFeedEnabled: "true", EnvAssetFeedKey: "k", EnvAssetFeedDays: value}
		provider, err := enabledFromEnv(env).NewProvider()
		if err != nil || provider.(*AssetFeedProvider).days != want {
			t.Errorf("%q: want %d days, got %v %v", value, want, provider, err)
		}
	}
	for _, value := range []string{"3", "10", "400", "a month"} {
		env := map[string]string{EnvAssetFeedEnabled: "true", EnvAssetFeedKey: "k", EnvAssetFeedDays: value}
		_, err := enabledFromEnv(env).NewProvider()
		if err == nil || !strings.Contains(err.Error(), "ASSETFEED_DAYS") {
			t.Errorf("%q: want an error naming the variable, got %v", value, err)
		}
	}
}

func TestMoreDaysAreAskedForAndAveraged(t *testing.T) {
	newest := "2026-12-08"
	h := newHarness(func(q ChartQuery) (Chart, error) {
		return chartEnding(newest, q.Days, func(i int) float64 {
			if q.Kind == "index" {
				return 30
			}
			if i == q.Days-1 {
				return 2500
			}
			return 1000
		}), nil
	})
	h.provider.days = 30
	blocked, reason := NewAssetFeedGate(h.provider).BlocksEntry("BTCUSDC", h.now)
	if !blocked || !strings.Contains(reason, "29-day average") {
		t.Fatalf("want a block against 29 days, got %v %q", blocked, reason)
	}
	for _, q := range h.client.calls {
		if q.Days != 30 {
			t.Fatalf("want days=30, got %+v", q)
		}
	}
}

// answering builds a gate over the real HTTP client whose every request gets this answer.
func answering(t *testing.T, days, status int, header http.Header, body string) (*sentiment.MoodGate, *[]string, *time.Time) {
	t.Helper()
	client := clientWith(t, func(*http.Request) (*http.Response, error) {
		return &http.Response{StatusCode: status, Header: header, Body: io.NopCloser(strings.NewReader(body))}, nil
	})
	now := time.Date(2026, 12, 10, 8, 0, 0, 0, time.UTC)
	warnings := []string{}
	provider := NewAssetFeedProvider(client)
	provider.days = days
	provider.now = func() time.Time { return now }
	provider.warn = func(format string, args ...interface{}) { warnings = append(warnings, fmt.Sprintf(format, args...)) }
	return NewAssetFeedGate(provider), &warnings, &now
}

func TestRefusalsSayWhatHappenedAndWhatToDo(t *testing.T) {
	coded := func(code string) string {
		return `{"success":false,"error":{"code":"` + code + `","message":"SERVER WORDING","resets_at":"2026-12-20T00:00:00Z"}}`
	}
	cases := []struct {
		name   string
		days   int
		status int
		body   string
		want   string
	}{
		{"wrong key", 7, 401, coded("invalid_api_key"), "the API key was not accepted, check ASSETFEED_API_KEY"},
		{"too many days", 30, 403, coded("tier_restricted"), "this key does not include that many days, set ASSETFEED_DAYS to 7"},
		{"blocked account", 7, 403, `{"error":"account_blocked"}`, "this account cannot use the data right now"},
		{"no requests left", 7, 429, coded("credits_exhausted"), "this key has no requests left for now, nothing is asked until 2026-12-20"},
		{"not enough left", 7, 429, coded("insufficient_credits"), "this key has no requests left for now"},
		{"organization limit", 7, 429, coded("member_limit_reached"), "this key has no requests left for now"},
		{"payment required", 7, 402, coded("insufficient_credits"), "this key has no requests left for now"},
		{"hourly limit", 7, 429, coded("rate_limited"), "too many requests in a short time, trying again later"},
	}
	for _, c := range cases {
		gate, warnings, now := answering(t, c.days, c.status, http.Header{}, c.body)
		if blocked, _ := gate.BlocksEntry("BTCUSDC", *now); blocked {
			t.Errorf("%s: must not block", c.name)
		}
		if len(*warnings) != 1 || !strings.Contains((*warnings)[0], c.want) || strings.Contains((*warnings)[0], "SERVER WORDING") {
			t.Errorf("%s: want %q, got %v", c.name, c.want, *warnings)
		}
	}
}

func TestAPauseIsReportedEveryDayItLasts(t *testing.T) {
	gate, warnings, now := answering(t, 7, 429, http.Header{}, `{"error":{"code":"credits_exhausted","resets_at":"2026-12-20T00:00:00Z"}}`)
	for day := 10; day <= 12; day++ {
		*now = time.Date(2026, 12, day, 8, 0, 0, 0, time.UTC)
		gate.BlocksEntry("BTCUSDC", *now)
		gate.BlocksEntry("ETHUSDC", *now)
	}
	if len(*warnings) != 3 {
		t.Fatalf("want one warning a day, got %v", *warnings)
	}
}

func enabledFromEnv(env map[string]string) AssetFeedSettings {
	settings := AssetFeedSettingsFromEnv(func(key string) string { return env[key] })
	settings.Enabled = true
	return settings
}

func TestARefusedLongerWindowPausesEveryChartForADay(t *testing.T) {
	h := newHarness(func(ChartQuery) (Chart, error) {
		return Chart{}, refusal(403, "tier_restricted", "", time.Time{}, 30)
	})
	h.provider.days = 30
	gate := NewAssetFeedGate(h.provider)
	for _, pair := range []string{"BTCUSDC", "ETHUSDC", "SOLUSDC"} {
		gate.BlocksEntry(pair, h.now)
	}
	if h.client.callCount() != 1 || len(h.warnings) != 1 {
		t.Fatalf("want one request and one warning, got %d and %v", h.client.callCount(), h.warnings)
	}
	h.now = h.now.Add(25 * time.Hour)
	gate.BlocksEntry("ETHUSDC", h.now)
	if h.client.callCount() != 2 {
		t.Fatalf("want one new request after a day, got %d", h.client.callCount())
	}
}

func TestAnAnswerWithoutAFinishedDayKeepsTheOlderOne(t *testing.T) {
	h := newHarness(steadyFeed("2026-12-09"))
	if len(h.provider.MentionReadings("BTCUSDC", day("2026-12-09"), 7)) == 0 {
		t.Fatal("want readings from the first answer")
	}
	h.now = h.now.Add(24 * time.Hour)
	h.client.respond = func(ChartQuery) (Chart, error) {
		return chartEnding("2026-12-11", 1, constant(5)), nil // only the day still being counted
	}
	for i := 0; i < 2; i++ {
		readings := h.provider.MentionReadings("BTCUSDC", day("2026-12-10"), 7)
		if len(readings) == 0 || !readings[len(readings)-1].Day.Equal(day("2026-12-09")) {
			t.Fatalf("call %d: the older answer must stay, got %v", i+1, readings)
		}
		h.now = h.now.Add(time.Hour)
	}
	if h.client.callCount() != 2 {
		t.Fatalf("want no extra request within the recheck interval, got %d", h.client.callCount())
	}
}
