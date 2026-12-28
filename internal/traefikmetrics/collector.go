// Package traefikmetrics scrapes Traefik's Prometheus metrics endpoint and
// reports per-entrypoint and per-router HTTP signals: request counts, request rate,
// error rate and response time. The counts are Traefik's running totals; the rate,
// error rate and response times cover the window since the previous scrape.
//
// Prerequisites: Traefik must have metrics enabled.
// In Coolify → Proxy settings → add: --metrics.prometheus=true
// The endpoint defaults to http://localhost:8080/metrics.
package traefikmetrics

import (
	"context"
	"fmt"
	"io"
	"math"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/labstack/gommon/log"

	"hostlink/config/appconf"
	domainmetrics "hostlink/domain/metrics"
)

type Collector interface {
	Collect(ctx context.Context) ([]EntrypointMetricSet, error)
	CollectRouters(ctx context.Context) ([]RouterMetricSet, error)
}

type EntrypointMetricSet struct {
	Attributes domainmetrics.TraefikEntrypointAttributes
	Metrics    domainmetrics.TraefikEntrypointMetrics
}

type RouterMetricSet struct {
	Attributes domainmetrics.TraefikRouterAttributes
	Metrics    domainmetrics.TraefikRouterMetrics
}

// snapshot is one scrape's running totals for an entrypoint or router, kept so the
// next scrape can report the window between the two instead of Traefik's lifetime.
type snapshot struct {
	agg *httpAgg
	at  time.Time
}

type traefikCollector struct {
	endpoint string
	client   *http.Client
	now      func() time.Time

	mu                sync.Mutex
	entrypoints       map[string]snapshot
	routers           map[string]snapshot
	lastEntrypointsAt time.Time
	lastRoutersAt     time.Time
	entrypointsStart  float64
	routersStart      float64
	lastEntrypoints   []EntrypointMetricSet
	failures          int

	// What Collect fetched (the body or the error), handed to CollectRouters in the
	// same push so both read one moment of Traefik and a hung proxy is waited on once.
	body    string
	bodyErr error
	bodyAt  time.Time
}

// downAfter is how many scrapes in a row must fail before the entrypoints are sent
// as down: one timeout while Traefik is busy is not an outage.
const downAfter = 2

// bodyReuse is how long CollectRouters reuses Collect's body; a push calls them a
// moment apart and pushes are 20 s or more apart.
const bodyReuse = 10 * time.Second

func New() Collector {
	return NewWithEndpoint(appconf.TraefikEndpoint())
}

func NewWithEndpoint(endpoint string) Collector {
	return newCollector(endpoint)
}

func newCollector(endpoint string) *traefikCollector {
	return &traefikCollector{
		endpoint:    endpoint,
		client:      &http.Client{Timeout: 5 * time.Second},
		now:         time.Now,
		entrypoints: make(map[string]snapshot),
		routers:     make(map[string]snapshot),
	}
}

// Collect scrapes the per-entrypoint metrics. When downAfter scrapes in a row fail
// (connection refused, timeout, a non-200 page) after an earlier one worked, it
// reports the last entrypoints it saw with Up false, so a dead proxy reads as down
// rather than as missing data. Until then, and for a proxy never scraped
// successfully, it returns the error.
func (tc *traefikCollector) Collect(ctx context.Context) ([]EntrypointMetricSet, error) {
	body, err := tc.scrape(ctx)
	tc.mu.Lock()
	tc.body, tc.bodyErr, tc.bodyAt = body, err, tc.now()
	if err != nil {
		tc.failures++
	} else {
		tc.failures = 0
	}
	failures := tc.failures
	tc.mu.Unlock()

	if err != nil {
		if failures >= downAfter {
			if down := tc.downEntrypoints(); len(down) > 0 {
				log.Warnf("traefik metrics: %d scrapes in a row failed, sending the entrypoints as down: %v", failures, err)
				return down, nil
			}
		}
		return nil, err
	}
	return tc.aggregate(body)
}

func (tc *traefikCollector) scrape(ctx context.Context) (string, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, tc.endpoint, nil)
	if err != nil {
		return "", fmt.Errorf("build request: %w", err)
	}
	resp, err := tc.client.Do(req)
	if err != nil {
		return "", fmt.Errorf("fetch %s: %w", tc.endpoint, err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("fetch %s: HTTP %d", tc.endpoint, resp.StatusCode)
	}
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return "", fmt.Errorf("read body: %w", err)
	}
	return string(body), nil
}

func (tc *traefikCollector) downEntrypoints() []EntrypointMetricSet {
	tc.mu.Lock()
	defer tc.mu.Unlock()
	down := make([]EntrypointMetricSet, 0, len(tc.lastEntrypoints))
	for _, set := range tc.lastEntrypoints {
		m := set.Metrics
		m.Up = false
		m.ConnectionsCurrent = 0
		m.RequestsPerSecond = 0
		m.ErrorRate, m.AvgResponseTimeMs, m.WindowSeconds = nil, nil, nil
		m.P50ResponseTimeMs, m.P95ResponseTimeMs, m.P99ResponseTimeMs = nil, nil, nil
		down = append(down, EntrypointMetricSet{Attributes: set.Attributes, Metrics: m})
	}
	return down
}

// ── Prometheus text format parser ────────────────────────────────────────────

type promSample struct {
	name   string
	labels map[string]string
	value  float64
}

func parseSamples(text string) []promSample {
	var out []promSample
	for _, line := range strings.Split(text, "\n") {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		s, err := parseSample(line)
		if err == nil {
			out = append(out, s)
		}
	}
	return out
}

func parseSample(line string) (promSample, error) {
	var s promSample
	braceOpen := strings.IndexByte(line, '{')

	if braceOpen == -1 {
		parts := strings.Fields(line)
		if len(parts) < 2 {
			return s, fmt.Errorf("short line")
		}
		s.name = parts[0]
		s.labels = make(map[string]string)
		v, err := strconv.ParseFloat(parts[1], 64)
		if err != nil {
			return s, err
		}
		s.value = v
		return s, nil
	}

	braceClose := strings.LastIndexByte(line, '}')
	if braceClose <= braceOpen {
		return s, fmt.Errorf("bad braces")
	}

	s.name = line[:braceOpen]
	s.labels = parseLabels(line[braceOpen+1 : braceClose])

	rest := strings.TrimSpace(line[braceClose+1:])
	parts := strings.Fields(rest)
	if len(parts) == 0 {
		return s, fmt.Errorf("no value")
	}
	v, err := strconv.ParseFloat(parts[0], 64)
	if err != nil {
		return s, err
	}
	s.value = v
	return s, nil
}

// parseLabels converts `key1="v1",key2="v2"` into a map.
func parseLabels(s string) map[string]string {
	labels := make(map[string]string)
	for s != "" {
		eq := strings.IndexByte(s, '=')
		if eq < 0 {
			break
		}
		key := strings.TrimSpace(s[:eq])
		s = s[eq+1:]
		if len(s) == 0 || s[0] != '"' {
			break
		}
		s = s[1:]
		end := strings.IndexByte(s, '"')
		if end < 0 {
			break
		}
		labels[key] = s[:end]
		s = s[end+1:]
		if len(s) > 0 && s[0] == ',' {
			s = s[1:]
		}
	}
	return labels
}

// ── Request aggregation shared by entrypoints and routers ───────────────────

// httpAgg is the running totals of one entrypoint or router, summed over every
// label combination Traefik splits it by (code, method, protocol).
type httpAgg struct {
	total     int64
	byClass   [6]int64 // [1]..[5]: 1xx..5xx
	cancelled int64    // 499: the client gave up before the answer
	buckets   map[float64]float64
	sum       float64 // seconds
	count     float64
}

func newHTTPAgg() *httpAgg {
	return &httpAgg{buckets: make(map[float64]float64)}
}

// answeredClass is the status class (1–5) of a series that is an answered HTTP
// request, and false for anything else: WebSocket and SSE streams (Traefik records
// one when it closes, with its whole lifetime as the duration and code 0) and any
// code that is not 1xx–5xx. Those would otherwise sit in the total without a class
// and push the average and the top percentiles to the connection lifetime.
func answeredClass(labels map[string]string) (int, bool) {
	switch labels["protocol"] {
	case "websocket", "sse":
		return 0, false
	}
	code := labels["code"]
	if len(code) != 3 || code[0] < '1' || code[0] > '5' {
		return 0, false
	}
	return int(code[0] - '0'), true
}

// add folds one sample into the totals; metric is the sample name without its
// traefik_entrypoint_ / traefik_router_ prefix.
func (a *httpAgg) add(metric string, labels map[string]string, value float64) {
	class, ok := answeredClass(labels)
	if !ok {
		return
	}
	switch metric {
	case "requests_total":
		n := int64(value)
		a.total += n
		a.byClass[class] += n
		if labels["code"] == "499" {
			a.cancelled += n
		}
	case "request_duration_seconds_bucket":
		le, err := strconv.ParseFloat(labels["le"], 64)
		if err == nil && !math.IsInf(le, 0) {
			a.buckets[le] += value
		}
	case "request_duration_seconds_sum":
		a.sum += value
	case "request_duration_seconds_count":
		a.count += value
	}
}

// wentDown reports whether any running total is lower than in prev: Traefik
// restarted, or the router was removed and added again.
func (a *httpAgg) wentDown(prev *httpAgg) bool {
	if a.total < prev.total || a.count < prev.count || a.cancelled < prev.cancelled {
		return true
	}
	for i := range a.byClass {
		if a.byClass[i] < prev.byClass[i] {
			return true
		}
	}
	for le, c := range prev.buckets {
		if a.buckets[le] < c {
			return true
		}
	}
	return false
}

// window is what happened between two scrapes.
type window struct {
	seconds  float64
	requests int64
	answered int64 // requests minus 499s: the error rate's denominator
	failed   int64 // 5xx
	buckets  map[float64]float64
	sum      float64
	count    float64
}

// advance records cur as key's latest totals and returns the window since the
// previous scrape, or nil when there is none: the agent's first scrape, a counter
// that went down (the baseline restarts from cur), or no time elapsed.
//
// Traefik creates a router's (or entrypoint's) series on its first request, so a
// key first seen after an earlier scrape (previousScrape) started from zero at that
// scrape. After a Traefik restart (restartedAt set) every key started from zero at
// the restart: its totals may already be past the old ones, which a counter that
// went down would not reveal.
func advance(store map[string]snapshot, key string, cur *httpAgg, now, previousScrape, restartedAt time.Time) *window {
	prev, ok := store[key]
	store[key] = snapshot{agg: cur, at: now}
	switch {
	case previousScrape.IsZero():
		if !ok {
			return nil
		}
	case !restartedAt.IsZero():
		from := restartedAt
		if previousScrape.After(from) {
			from = previousScrape
		}
		prev = snapshot{agg: newHTTPAgg(), at: from}
	case !ok:
		prev = snapshot{agg: newHTTPAgg(), at: previousScrape}
	}
	elapsed := now.Sub(prev.at).Seconds()
	if elapsed < minWindowSeconds || cur.wentDown(prev.agg) {
		return nil
	}
	w := &window{
		seconds:  elapsed,
		requests: cur.total - prev.agg.total,
		failed:   cur.byClass[5] - prev.agg.byClass[5],
		buckets:  make(map[float64]float64, len(cur.buckets)),
		sum:      cur.sum - prev.agg.sum,
		count:    cur.count - prev.agg.count,
	}
	w.answered = w.requests - (cur.cancelled - prev.agg.cancelled)
	for le, c := range cur.buckets {
		w.buckets[le] = c - prev.agg.buckets[le]
	}
	return w
}

// processStart is Traefik's process_start_time_seconds (Unix seconds), 0 when the
// scrape has none.
func processStart(samples []promSample) float64 {
	for _, s := range samples {
		if s.name == "process_start_time_seconds" {
			return s.value
		}
	}
	return 0
}

// restartTime is when Traefik restarted, if its start time moved forward by at
// least two seconds to a moment after the previous scrape (a second of slack); else
// the zero time. The start time is derived from the kernel's boot time in whole
// seconds, so a clock step or a VM resume can move it a second either way for the
// same process: taking that for a restart would report Traefik's lifetime as one
// window. A real restart the start time misses is still caught by a counter that
// went down.
func restartTime(previous, current float64, previousScrape time.Time) time.Time {
	if previous == 0 || current == 0 || current-previous < 2 {
		return time.Time{}
	}
	at := time.Unix(0, int64(current*float64(time.Second)))
	if at.Before(previousScrape.Add(-time.Second)) {
		return time.Time{}
	}
	return at
}

// knownStart keeps the last start time seen when a scrape lacks one.
func knownStart(previous, current float64) float64 {
	if current == 0 {
		return previous
	}
	return current
}

// minWindowSeconds is the shortest window reported: a restart a moment before a
// scrape would otherwise turn a handful of requests into a huge rate.
const minWindowSeconds = 1.0

// prune forgets keys not seen in the latest scrape, so a removed router's baseline
// does not linger.
func prune(store map[string]snapshot, seen map[string]bool) {
	for key := range store {
		if !seen[key] {
			delete(store, key)
		}
	}
}

// figures are the windowed values one set reports.
type figures struct {
	errorRate     *float64
	avg           *float64
	p50, p95, p99 *float64
	windowSeconds *float64
	perSecond     float64
	floor         float64
	ceiling       float64
}

func figuresOf(cur *httpAgg, w *window) figures {
	f := figures{floor: lowestBucket(cur.buckets) * 1000, ceiling: highestBucket(cur.buckets) * 1000}
	if w == nil {
		return f
	}
	seconds := w.seconds
	f.windowSeconds = &seconds
	f.perSecond = float64(w.requests) / w.seconds
	if w.answered > 0 {
		rate := float64(w.failed) / float64(w.answered) * 100
		f.errorRate = &rate
	}
	if w.count > 0 {
		avg := w.sum / w.count * 1000
		f.avg = &avg
		if len(w.buckets) > 0 {
			f.p50 = percentileMs(w.buckets, w.count, 0.50)
			f.p95 = percentileMs(w.buckets, w.count, 0.95)
			f.p99 = percentileMs(w.buckets, w.count, 0.99)
		}
	}
	return f
}

// ── Per-entrypoint aggregation ───────────────────────────────────────────────

func (tc *traefikCollector) aggregate(text string) ([]EntrypointMetricSet, error) {
	samples := parseSamples(text)

	eps := make(map[string]*httpAgg)
	connections := make(map[string]int64)
	start := processStart(samples)
	for _, s := range samples {
		entrypoint, ok := s.labels["entrypoint"]
		if !ok || entrypoint == "traefik" {
			continue
		}
		if eps[entrypoint] == nil {
			eps[entrypoint] = newHTTPAgg()
		}
		switch {
		case s.name == "traefik_open_connections":
			connections[entrypoint] += int64(s.value)
		case strings.HasPrefix(s.name, "traefik_entrypoint_"):
			eps[entrypoint].add(strings.TrimPrefix(s.name, "traefik_entrypoint_"), s.labels, s.value)
		}
	}

	now := tc.now()
	tc.mu.Lock()
	defer tc.mu.Unlock()

	restartedAt := restartTime(tc.entrypointsStart, start, tc.lastEntrypointsAt)
	tc.entrypointsStart = knownStart(tc.entrypointsStart, start)
	seen := make(map[string]bool, len(eps))
	var results []EntrypointMetricSet
	for name, agg := range eps {
		seen[name] = true
		f := figuresOf(agg, advance(tc.entrypoints, name, agg, now, tc.lastEntrypointsAt, restartedAt))
		results = append(results, EntrypointMetricSet{
			Attributes: domainmetrics.TraefikEntrypointAttributes{EntrypointName: name},
			Metrics: domainmetrics.TraefikEntrypointMetrics{
				Up:                    true,
				ConnectionsCurrent:    connections[name],
				RequestsTotal:         agg.total,
				RequestsPerSecond:     f.perSecond,
				ErrorRate:             f.errorRate,
				Requests2xx:           agg.byClass[2],
				Requests3xx:           agg.byClass[3],
				Requests4xx:           agg.byClass[4],
				Requests5xx:           agg.byClass[5],
				AvgResponseTimeMs:     f.avg,
				P50ResponseTimeMs:     f.p50,
				P95ResponseTimeMs:     f.p95,
				P99ResponseTimeMs:     f.p99,
				ResponseTimeFloorMs:   f.floor,
				ResponseTimeCeilingMs: f.ceiling,
				WindowSeconds:         f.windowSeconds,
			},
		})
	}
	prune(tc.entrypoints, seen)
	tc.lastEntrypointsAt = now
	tc.lastEntrypoints = results
	return results, nil
}

// CollectRouters scrapes per-router metrics from Traefik's Prometheus endpoint.
// Routers map 1:1 to deployed apps; internal and catch-all routers are left out
// (see isNonAppRouter).
func (tc *traefikCollector) CollectRouters(ctx context.Context) ([]RouterMetricSet, error) {
	tc.mu.Lock()
	body, err := tc.body, tc.bodyErr
	fresh := !tc.bodyAt.IsZero() && tc.now().Sub(tc.bodyAt) < bodyReuse
	tc.body, tc.bodyErr, tc.bodyAt = "", nil, time.Time{}
	tc.mu.Unlock()
	if !fresh {
		body, err = tc.scrape(ctx)
	}
	if err != nil {
		return nil, err
	}
	return tc.aggregateRouters(body)
}

// isNonAppRouter reports routers that are not an app: Traefik's own (@internal)
// and Coolify's catch-all (catchall@file), a router with no backend that answers
// 503 to every unknown host (scanners, a bare IP), which read as a 100%-failing
// app. Only the exact name: a customer's own router may be called catchall-api.
func isNonAppRouter(router string) bool {
	return strings.HasSuffix(router, "@internal") || strings.SplitN(router, "@", 2)[0] == "catchall"
}

type routerInfo struct {
	name       string
	entrypoint string
	service    string
}

func (tc *traefikCollector) aggregateRouters(text string) ([]RouterMetricSet, error) {
	samples := parseSamples(text)

	routers := make(map[string]*httpAgg)
	info := make(map[string]routerInfo)
	start := processStart(samples)
	for _, s := range samples {
		router := s.labels["router"]
		if router == "" || isNonAppRouter(router) || !strings.HasPrefix(s.name, "traefik_router_") {
			continue
		}
		key := router + "@" + s.labels["entrypoint"]
		if routers[key] == nil {
			routers[key] = newHTTPAgg()
			info[key] = routerInfo{
				name:       strings.SplitN(router, "@", 2)[0],
				entrypoint: s.labels["entrypoint"],
				service:    s.labels["service"],
			}
		}
		routers[key].add(strings.TrimPrefix(s.name, "traefik_router_"), s.labels, s.value)
	}

	now := tc.now()
	tc.mu.Lock()
	defer tc.mu.Unlock()

	restartedAt := restartTime(tc.routersStart, start, tc.lastRoutersAt)
	tc.routersStart = knownStart(tc.routersStart, start)
	seen := make(map[string]bool, len(routers))
	var results []RouterMetricSet
	for key, agg := range routers {
		seen[key] = true
		f := figuresOf(agg, advance(tc.routers, key, agg, now, tc.lastRoutersAt, restartedAt))
		ri := info[key]
		results = append(results, RouterMetricSet{
			Attributes: domainmetrics.TraefikRouterAttributes{
				RouterName:     ri.name,
				EntrypointName: ri.entrypoint,
				Service:        ri.service,
			},
			Metrics: domainmetrics.TraefikRouterMetrics{
				RequestsTotal:         agg.total,
				RequestsPerSecond:     f.perSecond,
				Requests2xx:           agg.byClass[2],
				Requests3xx:           agg.byClass[3],
				Requests4xx:           agg.byClass[4],
				Requests5xx:           agg.byClass[5],
				ErrorRate:             f.errorRate,
				AvgResponseTimeMs:     f.avg,
				P50ResponseTimeMs:     f.p50,
				P95ResponseTimeMs:     f.p95,
				P99ResponseTimeMs:     f.p99,
				ResponseTimeFloorMs:   f.floor,
				ResponseTimeCeilingMs: f.ceiling,
				WindowSeconds:         f.windowSeconds,
			},
		})
	}
	prune(tc.routers, seen)
	tc.lastRoutersAt = now
	return results, nil
}

// percentileMs is the p-th percentile (0–1) in milliseconds, or nil when it falls in
// the histogram's lowest bucket (hostlink#281).
func percentileMs(buckets map[float64]float64, total, p float64) *float64 {
	seconds, ok := pct(buckets, total, p)
	if !ok {
		return nil
	}
	ms := seconds * 1000
	return &ms
}

// lowestBucket is the histogram's lowest finite upper edge, in seconds: what a
// percentile reported as nil is known to be under.
func lowestBucket(buckets map[float64]float64) float64 {
	les := finiteBounds(buckets)
	if len(les) == 0 {
		return 0
	}
	return les[0]
}

// highestBucket is the histogram's top finite upper edge, in seconds: a percentile
// past it is reported as this edge, a lower bound.
func highestBucket(buckets map[float64]float64) float64 {
	les := finiteBounds(buckets)
	if len(les) == 0 {
		return 0
	}
	return les[len(les)-1]
}

func finiteBounds(buckets map[float64]float64) []float64 {
	les := make([]float64, 0, len(buckets))
	for le := range buckets {
		if !math.IsInf(le, 0) {
			les = append(les, le)
		}
	}
	sort.Float64s(les)
	return les
}

// pct returns the estimated p-th percentile (0–1) in seconds from a cumulative
// histogram (buckets maps upper-bound seconds → cumulative count; total is the
// overall count), interpolating linearly inside the bucket it falls in, as
// Prometheus' histogram_quantile does. ok is false when it falls in the lowest
// bucket: interpolating from 0 there only restates p (hostlink#281: Traefik's default
// 0.1 s first bucket read every fast site as p50/p95/p99 = 50/95/99 ms). Past the
// last finite bucket it is that bucket's edge, a lower bound.
func pct(buckets map[float64]float64, total, p float64) (float64, bool) {
	if total <= 0 || len(buckets) == 0 {
		return 0, false
	}
	target := p * total

	var prevCount, prevLe float64
	for i, le := range finiteBounds(buckets) {
		count := buckets[le]
		if count >= target {
			if i == 0 {
				return 0, false
			}
			if count == prevCount {
				return prevLe, true
			}
			fraction := (target - prevCount) / (count - prevCount)
			return prevLe + fraction*(le-prevLe), true
		}
		prevCount = count
		prevLe = le
	}
	return prevLe, true
}
