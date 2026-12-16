package sentiment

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
)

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

func TestSettingsAreOffByDefault(t *testing.T) {
	for name, env := range map[string]map[string]string{
		"nothing set":        {},
		"key without switch": {EnvAssetFeedKey: "k"},
		"empty switch":       {EnvAssetFeedEnabled: "", EnvAssetFeedKey: "k"},
		"false":              {EnvAssetFeedEnabled: "false", EnvAssetFeedKey: "k"},
		"zero":               {EnvAssetFeedEnabled: "0", EnvAssetFeedKey: "k"},
	} {
		t.Run(name, func(t *testing.T) {
			settings := AssetFeedSettingsFromEnv(func(key string) string { return env[key] })
			if settings.Enabled {
				t.Fatal("must be disabled")
			}
			provider, err := settings.NewProvider()
			if provider != nil || err != nil {
				t.Fatalf("disabled settings must give no provider and no error, got %v %v", provider, err)
			}
		})
	}
}

func TestSettingsEnabledByExplicitSwitchAndKeyFromEnvironment(t *testing.T) {
	env := map[string]string{EnvAssetFeedEnabled: "true", EnvAssetFeedKey: " test-key "}
	settings := AssetFeedSettingsFromEnv(func(key string) string { return env[key] })
	if !settings.Enabled || settings.APIKey != "test-key" {
		t.Fatalf("unexpected settings: enabled=%v keyLen=%d", settings.Enabled, len(settings.APIKey))
	}
	provider, err := settings.NewProvider()
	if err != nil || provider == nil {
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
		if q.Class != "crypto" || q.Identifier != "BTC" || q.Days != 30 {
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
	gate := NewMoodGate(h.provider)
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

	h.now = h.now.Add(retryAfterFailure + time.Minute)
	gate.BlocksEntry("BTCUSDC", at.Add(retryAfterFailure+time.Minute))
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
	gate := NewMoodGate(h.provider)
	if blocked, _ := gate.BlocksEntry("BTCUSDC", time.Date(2026, 12, 10, 8, 0, 0, 0, time.UTC)); blocked {
		t.Fatal("no data must not block")
	}
}

func TestAnswerIsCachedForADay(t *testing.T) {
	h := newHarness(steadyFeed("2026-12-09"))
	h.provider.Readings("BTCUSDC", day("2026-12-09"), 15)
	h.now = h.now.Add(10 * time.Hour) // 18:00 the same day: still yesterday's data
	h.provider.Readings("BTCUSDC", day("2026-12-09"), 15)
	h.provider.Readings("BTCUSDC", day("2026-12-09"), 10)
	if h.client.callCount() != 2 {
		t.Fatalf("want 2 requests (mentions, index) for the whole day, got %d", h.client.callCount())
	}
}

func TestCacheExpiresAfterADay(t *testing.T) {
	h := newHarness(steadyFeed("2026-12-09"))
	h.provider.Readings("BTCUSDC", day("2026-12-09"), 15)
	h.now = h.now.Add(25 * time.Hour)
	h.provider.Readings("BTCUSDC", day("2026-12-09"), 15)
	if h.client.callCount() != 4 {
		t.Fatalf("want a second round of requests after 25h, got %d", h.client.callCount())
	}
}

func TestCacheFromBeforeTheAskedDayEndedIsNotReused(t *testing.T) {
	h := newHarness(steadyFeed("2026-12-09"))
	h.now = time.Date(2026, 12, 10, 23, 0, 0, 0, time.UTC)
	h.provider.Readings("BTCUSDC", day("2026-12-09"), 15)
	// An hour later the 10th is finished; the entry fetched at 23:00 cannot contain it.
	h.now = time.Date(2026, 12, 11, 0, 0, 20, 0, time.UTC)
	h.provider.Readings("BTCUSDC", day("2026-12-10"), 15)
	if h.client.callCount() != 4 {
		t.Fatalf("want a refetch once the new day is finished, got %d requests", h.client.callCount())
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
	h.now = h.now.Add(25 * time.Hour)
	if got := h.provider.Readings("BTCUSDC", day("2026-12-09"), 5); len(got) != 5 {
		t.Fatalf("old readings are still true and must be served when the refresh fails, got %d", len(got))
	}
	if len(h.warnings) == 0 {
		t.Fatal("the failed refresh must be reported")
	}
}

func TestRequestAsksForTheSmallestWindowThatCoversTheRange(t *testing.T) {
	cases := []struct {
		asked string
		n     int
		want  int
	}{
		{"2026-12-09", 3, 7},   // 1 unfinished + 3
		{"2026-12-09", 15, 30}, // the mood gate default
		{"2026-12-09", 60, 90}, //
		{"2026-12-09", 200, 365},
	}
	for _, c := range cases {
		h := newHarness(steadyFeed(c.asked))
		h.provider.Readings("BTCUSDC", day(c.asked), c.n)
		if h.client.callCount() == 0 || h.client.calls[0].Days != c.want {
			t.Errorf("n=%d: want days=%d, got %+v", c.n, c.want, h.client.calls)
		}
	}
	// A request the API cannot serve (more than a year back) is a plain miss.
	h := newHarness(steadyFeed("2026-12-09"))
	if got := h.provider.Readings("BTCUSDC", day("2026-12-09"), 400); got != nil || h.client.callCount() != 0 {
		t.Fatalf("want nil without a request, got %v after %d requests", got, h.client.callCount())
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
	gate := NewMoodGate(h.provider)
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
