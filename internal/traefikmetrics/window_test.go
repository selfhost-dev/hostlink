package traefikmetrics

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

type series struct {
	code     string
	protocol string
	n        float64
	buckets  [4]float64 // cumulative counts at le 0.1, 0.3, 1.2, 5
	sum      float64
}

func epScrape(name string, rows ...series) string {
	var b strings.Builder
	for _, r := range rows {
		proto := r.protocol
		if proto == "" {
			proto = "http"
		}
		l := `code="` + r.code + `",entrypoint="` + name + `",method="GET",protocol="` + proto + `"`
		b.WriteString("traefik_entrypoint_requests_total{" + l + "} " + fmtFloat(r.n) + "\n")
		for i, le := range []string{"0.1", "0.3", "1.2", "5"} {
			b.WriteString("traefik_entrypoint_request_duration_seconds_bucket{" + l + `,le="` + le + `"} ` + fmtFloat(r.buckets[i]) + "\n")
		}
		b.WriteString("traefik_entrypoint_request_duration_seconds_bucket{" + l + `,le="+Inf"} ` + fmtFloat(r.n) + "\n")
		b.WriteString("traefik_entrypoint_request_duration_seconds_sum{" + l + "} " + fmtFloat(r.sum) + "\n")
		b.WriteString("traefik_entrypoint_request_duration_seconds_count{" + l + "} " + fmtFloat(r.n) + "\n")
	}
	return b.String()
}

func routerScrape(router string, rows ...series) string {
	var b strings.Builder
	for _, r := range rows {
		proto := r.protocol
		if proto == "" {
			proto = "http"
		}
		l := `code="` + r.code + `",method="GET",protocol="` + proto + `",router="` + router + `",service="svc@docker"`
		b.WriteString("traefik_router_requests_total{" + l + "} " + fmtFloat(r.n) + "\n")
		for i, le := range []string{"0.1", "0.3", "1.2", "5"} {
			b.WriteString("traefik_router_request_duration_seconds_bucket{" + l + `,le="` + le + `"} ` + fmtFloat(r.buckets[i]) + "\n")
		}
		b.WriteString("traefik_router_request_duration_seconds_bucket{" + l + `,le="+Inf"} ` + fmtFloat(r.n) + "\n")
		b.WriteString("traefik_router_request_duration_seconds_sum{" + l + "} " + fmtFloat(r.sum) + "\n")
		b.WriteString("traefik_router_request_duration_seconds_count{" + l + "} " + fmtFloat(r.n) + "\n")
	}
	return b.String()
}

func fast(code string, n float64) series {
	return series{code: code, n: n, buckets: [4]float64{n, n, n, n}, sum: n * 0.01}
}

type clock struct{ t time.Time }

func (c *clock) now() time.Time          { return c.t }
func (c *clock) advance(d time.Duration) { c.t = c.t.Add(d) }

func clockedCollector() (*traefikCollector, *clock) {
	c := &clock{t: time.Unix(1_700_000_000, 0)}
	tc := newTestCollector()
	tc.now = c.now
	return tc, c
}

func one(t *testing.T) func([]EntrypointMetricSet, error) EntrypointMetricSet {
	t.Helper()
	return func(sets []EntrypointMetricSet, err error) EntrypointMetricSet {
		t.Helper()
		if err != nil || len(sets) != 1 {
			t.Fatalf("want one set, got %d (%v)", len(sets), err)
		}
		return sets[0]
	}
}

func TestTheFirstScrapeHasCountersButNoWindow(t *testing.T) {
	tc, _ := clockedCollector()
	m := one(t)(tc.aggregate(epScrape("https", fast("200", 90), fast("500", 10)))).Metrics

	if m.RequestsTotal != 100 || m.Requests5xx != 10 {
		t.Fatalf("counters are still the running totals: %+v", m)
	}
	if m.ErrorRate != nil || m.AvgResponseTimeMs != nil || m.P95ResponseTimeMs != nil || m.WindowSeconds != nil {
		t.Fatalf("no baseline yet, so no window figures: %+v", m)
	}
	out, _ := json.Marshal(m)
	for _, want := range []string{`"error_rate":null`, `"avg_response_time_ms":null`, `"window_seconds":null`} {
		if !strings.Contains(string(out), want) {
			t.Fatalf("JSON lacks %s: %s", want, out)
		}
	}
}

func TestErrorRateIsTheShareOf5xxInTheWindowLeaving499Out(t *testing.T) {
	tc, c := clockedCollector()
	one(t)(tc.aggregate(epScrape("https", fast("200", 100), fast("404", 50), fast("500", 50), fast("499", 0))))
	c.advance(20 * time.Second)
	m := one(t)(tc.aggregate(epScrape("https", fast("200", 170), fast("404", 70), fast("500", 60), fast("499", 10)))).Metrics

	near(t, "error_rate", m.ErrorRate, 10.0) // 10 new 5xx out of 100 new requests that got an answer (70+20+10)
	near(t, "window_seconds", m.WindowSeconds, 20)
	if m.RequestsPerSecond != 5.5 { // 110 new requests over 20 s
		t.Fatalf("requests_per_second: got %v", m.RequestsPerSecond)
	}
}

func TestOldErrorsDoNotStayInTheErrorRate(t *testing.T) {
	tc, c := clockedCollector()
	one(t)(tc.aggregate(epScrape("https", fast("200", 100), fast("503", 400))))
	c.advance(20 * time.Second)
	m := one(t)(tc.aggregate(epScrape("https", fast("200", 1100), fast("503", 400)))).Metrics

	near(t, "error_rate", m.ErrorRate, 0)
}

func TestAWindowWithoutRequestsHasNoRateOrLatency(t *testing.T) {
	tc, c := clockedCollector()
	scrape := epScrape("https", fast("200", 10))
	one(t)(tc.aggregate(scrape))
	c.advance(20 * time.Second)
	m := one(t)(tc.aggregate(scrape)).Metrics

	if m.ErrorRate != nil || m.AvgResponseTimeMs != nil || m.P50ResponseTimeMs != nil {
		t.Fatalf("an empty window has no error rate or latency: %+v", m)
	}
	near(t, "window_seconds", m.WindowSeconds, 20)
}

func TestLatencyCoversOnlyTheWindow(t *testing.T) {
	tc, c := clockedCollector()
	slow := series{code: "200", n: 100, buckets: [4]float64{0, 0, 0, 0}, sum: 100 * 6}
	one(t)(tc.aggregate(epScrape("https", slow)))
	c.advance(20 * time.Second)
	// 100 more requests, all between 100 and 300 ms (200 ms each); the 6 s ones are history.
	after := series{code: "200", n: 200, buckets: [4]float64{0, 100, 100, 100}, sum: 100*6 + 100*0.2}
	m := one(t)(tc.aggregate(epScrape("https", after))).Metrics

	near(t, "avg", m.AvgResponseTimeMs, 200)
	near(t, "p50", m.P50ResponseTimeMs, 200) // 100 + 0.5 * 200
	if m.ResponseTimeCeilingMs != 5000 {
		t.Fatalf("response_time_ceiling_ms: got %v", m.ResponseTimeCeilingMs)
	}
}

func TestAPercentilePastTheTopBucketEqualsTheCeiling(t *testing.T) {
	tc, c := clockedCollector()
	one(t)(tc.aggregate(epScrape("https", fast("200", 0))))
	c.advance(20 * time.Second)
	slow := series{code: "200", n: 10, buckets: [4]float64{0, 0, 0, 0}, sum: 60}
	m := one(t)(tc.aggregate(epScrape("https", slow))).Metrics

	near(t, "p95", m.P95ResponseTimeMs, 5000)
	if *m.P95ResponseTimeMs != m.ResponseTimeCeilingMs {
		t.Fatalf("a percentile past the top bucket must equal the ceiling (%v), got %v", m.ResponseTimeCeilingMs, *m.P95ResponseTimeMs)
	}
	near(t, "avg", m.AvgResponseTimeMs, 6000)
}

func TestATraefikRestartGivesNoWindowThenAFreshOne(t *testing.T) {
	tc, c := clockedCollector()
	one(t)(tc.aggregate(epScrape("https", fast("200", 1000), fast("500", 10))))
	c.advance(20 * time.Second)
	m := one(t)(tc.aggregate(epScrape("https", fast("200", 5)))).Metrics
	if m.ErrorRate != nil || m.WindowSeconds != nil || m.RequestsPerSecond != 0 {
		t.Fatalf("a counter that went down is a restart: no window, got %+v", m)
	}
	c.advance(20 * time.Second)
	m = one(t)(tc.aggregate(epScrape("https", fast("200", 15), fast("500", 10)))).Metrics
	near(t, "error_rate after the restart", m.ErrorRate, 50)
}

func TestWebSocketsAndCodeZeroAreLeftOutOfCountsAndLatency(t *testing.T) {
	tc, c := clockedCollector()
	ws := func(n float64) series {
		return series{code: "0", protocol: "websocket", n: n, buckets: [4]float64{0, 0, 0, 0}, sum: n * 60}
	}
	one(t)(tc.aggregate(epScrape("https", fast("200", 10), ws(0))))
	c.advance(20 * time.Second)
	m := one(t)(tc.aggregate(epScrape("https", fast("200", 20), ws(3), series{code: "0", n: 2, sum: 1}))).Metrics

	if m.RequestsTotal != 20 || m.Requests2xx != 20 {
		t.Fatalf("WebSockets and code 0 are not requests: %+v", m)
	}
	if m.Requests2xx+m.Requests3xx+m.Requests4xx+m.Requests5xx != m.RequestsTotal {
		t.Fatalf("classes must add up to the total: %+v", m)
	}
	near(t, "avg", m.AvgResponseTimeMs, 10)
}

func TestCatchAllRoutersAreNotSent(t *testing.T) {
	tc, _ := clockedCollector()
	sets, err := tc.aggregateRouters(routerScrape("catchall@file", fast("503", 100)) +
		routerScrape("catchall@internal", fast("404", 5)) +
		routerScrape("https-0-abc@docker", fast("200", 4)))
	if err != nil || len(sets) != 1 || sets[0].Attributes.RouterName != "https-0-abc" {
		t.Fatalf("only the app router is sent, got %+v (%v)", sets, err)
	}
}

func TestRoutersGetTheSameWindowAndARequestRate(t *testing.T) {
	tc, c := clockedCollector()
	if _, err := tc.aggregateRouters(routerScrape("https-0-abc@docker", fast("200", 10), fast("404", 5))); err != nil {
		t.Fatal(err)
	}
	c.advance(10 * time.Second)
	sets, _ := tc.aggregateRouters(routerScrape("https-0-abc@docker", fast("200", 28), fast("404", 15), fast("502", 2)))
	m := sets[0].Metrics

	near(t, "router error_rate", m.ErrorRate, 2.0/30*100)
	near(t, "router window", m.WindowSeconds, 10)
	if m.RequestsPerSecond != 3 {
		t.Fatalf("router requests_per_second: got %v", m.RequestsPerSecond)
	}
}

func TestAnUnreachableTraefikSendsTheLastEntrypointsAsDownAfterTwoFailures(t *testing.T) {
	status := http.StatusOK
	body := epScrape("https", fast("200", 40), fast("500", 2))
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(status)
		_, _ = w.Write([]byte(body))
	}))
	defer srv.Close()
	tc := NewWithEndpoint(srv.URL).(*traefikCollector)

	if _, err := tc.Collect(context.Background()); err != nil {
		t.Fatal(err)
	}
	status = http.StatusNotFound
	if sets, err := tc.Collect(context.Background()); err == nil || len(sets) != 0 {
		t.Fatalf("one failed scrape is not an outage yet: want the error, got %+v", sets)
	}
	m := one(t)(tc.Collect(context.Background())).Metrics
	if m.Up || m.RequestsTotal != 42 || m.RequestsPerSecond != 0 || m.ErrorRate != nil || m.WindowSeconds != nil {
		t.Fatalf("the second failure sends the last entrypoint as down, counters unchanged: %+v", m)
	}

	status = http.StatusOK
	if m := one(t)(tc.Collect(context.Background())).Metrics; !m.Up {
		t.Fatalf("a scrape that works again is up: %+v", m)
	}
	status = http.StatusNotFound
	if _, err := tc.Collect(context.Background()); err == nil {
		t.Fatal("the failure count restarts after a scrape that worked")
	}
}

func TestRoutersReuseTheBodyCollectFetchedInTheSamePush(t *testing.T) {
	hits := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		hits++
		_, _ = w.Write([]byte(epScrape("https", fast("200", 1)) + routerScrape("https-0-abc@docker", fast("200", 1))))
	}))
	defer srv.Close()
	tc := NewWithEndpoint(srv.URL).(*traefikCollector)
	c := &clock{t: time.Unix(1_700_000_000, 0)}
	tc.now = c.now

	_, _ = tc.Collect(context.Background())
	if sets, err := tc.CollectRouters(context.Background()); err != nil || len(sets) != 1 {
		t.Fatalf("routers from the shared body: %+v (%v)", sets, err)
	}
	if hits != 1 {
		t.Fatalf("one push scrapes Traefik once, got %d fetches", hits)
	}
	c.advance(20 * time.Second)
	_, _ = tc.CollectRouters(context.Background())
	if hits != 2 {
		t.Fatalf("a stale body is fetched again, got %d fetches", hits)
	}
}

func TestATraefikRestartWhoseTotalsAlreadyPassedTheOldOnesIsStillAReset(t *testing.T) {
	tc, c := clockedCollector()
	started := func(at float64) string { return "process_start_time_seconds " + fmtFloat(at) + "\n" }
	if _, err := tc.aggregateRouters(started(1_699_990_000) + routerScrape("https-0-abc@docker", fast("200", 40))); err != nil {
		t.Fatal(err)
	}
	c.advance(20 * time.Second)
	// Restarted 5 s before this scrape, then served 45 OK and 3 errors: every total is above the old one.
	sets, _ := tc.aggregateRouters(started(1_700_000_015) + routerScrape("https-0-abc@docker", fast("200", 45), fast("500", 3)))
	m := sets[0].Metrics

	near(t, "error_rate since the restart", m.ErrorRate, 3.0/48*100)
	near(t, "window since the restart", m.WindowSeconds, 5)
}

func TestOnlyCoolifysExactCatchAllIsLeftOut(t *testing.T) {
	tc, _ := clockedCollector()
	sets, _ := tc.aggregateRouters(routerScrape("catchall-api@docker", fast("200", 3)) + routerScrape("catchall@file", fast("503", 9)))
	if len(sets) != 1 || sets[0].Attributes.RouterName != "catchall-api" {
		t.Fatalf("a customer's router named catchall-api stays: %+v", sets)
	}
}

func TestOpenConnectionsAreSummedAcrossProtocols(t *testing.T) {
	tc, _ := clockedCollector()
	scrape := epScrape("https", fast("200", 1)) +
		`traefik_open_connections{entrypoint="https",protocol="TCP"} 4` + "\n" +
		`traefik_open_connections{entrypoint="https",protocol="UDP"} 2` + "\n"
	if m := one(t)(tc.aggregate(scrape)).Metrics; m.ConnectionsCurrent != 6 {
		t.Fatalf("connections_current: got %d, want 6", m.ConnectionsCurrent)
	}
}

func TestBaselinesOfRoutersThatAreGoneAreForgotten(t *testing.T) {
	tc, c := clockedCollector()
	_, _ = tc.aggregateRouters(routerScrape("https-0-a@docker", fast("200", 1)) + routerScrape("https-0-b@docker", fast("200", 1)))
	c.advance(20 * time.Second)
	_, _ = tc.aggregateRouters(routerScrape("https-0-a@docker", fast("200", 2)))
	if len(tc.routers) != 1 {
		t.Fatalf("a router gone from Traefik must be forgotten, %d baselines kept", len(tc.routers))
	}
}

func TestATraefikNeverScrapedStillReportsTheError(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusServiceUnavailable)
	}))
	defer srv.Close()
	if sets, err := NewWithEndpoint(srv.URL).Collect(context.Background()); err == nil || len(sets) != 0 {
		t.Fatalf("no last entrypoints to report: want an error, got %+v", sets)
	}
	if _, err := NewWithEndpoint(srv.URL).CollectRouters(context.Background()); err == nil {
		t.Fatal("a non-200 metrics page is an error for routers too")
	}
}

func TestARouterThatAppearsBetweenScrapesStartedFromZero(t *testing.T) {
	tc, c := clockedCollector()
	if _, err := tc.aggregateRouters(routerScrape("https-0-old@docker", fast("200", 5))); err != nil {
		t.Fatal(err)
	}
	c.advance(20 * time.Second)
	sets, _ := tc.aggregateRouters(routerScrape("https-0-old@docker", fast("200", 5)) +
		routerScrape("https-0-new@docker", fast("200", 30), fast("500", 10)))

	for _, s := range sets {
		if s.Attributes.RouterName != "https-0-new" {
			continue
		}
		near(t, "new router error_rate", s.Metrics.ErrorRate, 25)
		near(t, "new router window", s.Metrics.WindowSeconds, 20)
		return
	}
	t.Fatal("the new router is missing")
}

func TestTheAgentsFirstScrapeStillHasNoWindowForAnyRouter(t *testing.T) {
	tc, _ := clockedCollector()
	sets, _ := tc.aggregateRouters(routerScrape("https-0-abc@docker", fast("200", 30)))
	if sets[0].Metrics.WindowSeconds != nil || sets[0].Metrics.ErrorRate != nil {
		t.Fatalf("without an earlier scrape the counts are Traefik's lifetime, not a window: %+v", sets[0].Metrics)
	}
}

func startedScrape(at float64, rows string) string {
	return "process_start_time_seconds " + fmtFloat(at) + "\n" + rows
}

func TestAStartTimeThatShiftsBySecondsIsNotARestart(t *testing.T) {
	for _, shift := range []float64{1, -1, -30} {
		tc, c := clockedCollector()
		_, _ = tc.aggregateRouters(startedScrape(1_600_000_000, routerScrape("https-0-abc@docker", fast("200", 1_000_000))))
		c.advance(20 * time.Second)
		sets, _ := tc.aggregateRouters(startedScrape(1_600_000_000+shift, routerScrape("https-0-abc@docker", fast("200", 1_000_010))))

		if rps := sets[0].Metrics.RequestsPerSecond; rps != 0.5 {
			t.Fatalf("start time moved %v s: the window is the 10 new requests (0.5 rps), not the lifetime; got %v", shift, rps)
		}
	}
}

func TestAMissingStartTimeDoesNotHideTheNextRestart(t *testing.T) {
	tc, c := clockedCollector()
	_, _ = tc.aggregateRouters(startedScrape(1_699_990_000, routerScrape("https-0-abc@docker", fast("200", 40))))
	c.advance(20 * time.Second)
	_, _ = tc.aggregateRouters(routerScrape("https-0-abc@docker", fast("200", 41)))
	c.advance(20 * time.Second)
	sets, _ := tc.aggregateRouters(startedScrape(1_700_000_035, routerScrape("https-0-abc@docker", fast("200", 45), fast("500", 3))))

	near(t, "window since the restart", sets[0].Metrics.WindowSeconds, 5)
}

func TestARestartAMomentBeforeTheScrapeGivesNoWindow(t *testing.T) {
	tc, c := clockedCollector()
	_, _ = tc.aggregateRouters(startedScrape(1_699_990_000, routerScrape("https-0-abc@docker", fast("200", 40))))
	c.advance(20 * time.Second)
	sets, _ := tc.aggregateRouters(startedScrape(1_700_000_019.98, routerScrape("https-0-abc@docker", fast("200", 50))))

	if m := sets[0].Metrics; m.WindowSeconds != nil || m.RequestsPerSecond != 0 {
		t.Fatalf("a 20 ms window would read 2,500 rps; want none, got %+v", m)
	}
}

func TestAFailedCollectIsNotScrapedAgainForRouters(t *testing.T) {
	hits := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		hits++
		w.WriteHeader(http.StatusBadGateway)
	}))
	defer srv.Close()
	tc := NewWithEndpoint(srv.URL).(*traefikCollector)

	_, _ = tc.Collect(context.Background())
	if _, err := tc.CollectRouters(context.Background()); err == nil {
		t.Fatal("routers report the push's failed scrape")
	}
	if hits != 1 {
		t.Fatalf("a hung or failing Traefik is asked once per push, got %d fetches", hits)
	}
	if tc.body != "" || !tc.bodyAt.IsZero() {
		t.Fatal("the push's body is released once the routers used it")
	}
}
