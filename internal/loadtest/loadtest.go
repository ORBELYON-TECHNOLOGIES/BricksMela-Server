// Package loadtest drives the API with a realistic mix of reads at a fixed
// arrival rate and checks the result against the SRS load and speed targets
// (PERF-01, PERF-03, PERF-04; section 22). It is used by cmd/loadtest on a
// test server and by the backend's own speed test on this machine.
//
// Requests leave on schedule whether or not earlier ones have answered (an
// open loop), and each latency counts from the moment its request was due,
// so a slow server cannot hide its queue ("coordinated omission").
package loadtest

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math/rand/v2"
	"net/http"
	"net/url"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

// Config is one run.
type Config struct {
	BaseURL  string        // e.g. https://staging-api.bricksmela.com/v1
	Rate     int           // requests per second
	Duration time.Duration // measured period
	Warmup   time.Duration // run before measuring (fills caches)
	// MaxInFlight caps requests open at once; a request due while the cap
	// is reached is counted as dropped (the client, not the server, is full).
	MaxInFlight int
	Devices     int // distinct app installs to present (X-Device-Id)
	// SpreadNetworks gives each device its own network address through the
	// CF-Connecting-IP header. Only a server that trusts that header from
	// this client uses it (the backend's own tests); behind Cloudflare the
	// header is replaced, so run the generator from several machines there.
	SpreadNetworks bool
	Client         *http.Client
	Seed           uint64
	// Places are the places and listings to ask for. Left empty, Run finds
	// them itself; a caller that makes several runs finds them once with
	// Discover and passes them to each.
	Places *Places
}

// Kind is one type of request in the mix.
type Kind string

const (
	SearchLocality Kind = "search: locality, Best Match"
	SearchSorted   Kind = "search: locality, other sorts"
	SearchCity     Kind = "search: whole city"
	SearchState    Kind = "search: whole state"
	SearchNext     Kind = "search: next page"
	Details        Kind = "listing details (free preview)"
	Suggest        Kind = "place suggestions"
	Count          Kind = "live count"
	Helpers        Kind = "search helpers"
	AppConfig      Kind = "app config"
)

// mix is the realistic share of each request (section 18 journeys: most
// traffic is searching, scrolling, opening listings and typing places).
var mix = []struct {
	kind   Kind
	weight int
}{
	{SearchLocality, 26}, {SearchSorted, 8}, {SearchCity, 6}, {SearchState, 2}, {SearchNext, 10}, {Details, 22},
	{Suggest, 14}, {Count, 7}, {Helpers, 3}, {AppConfig, 2},
}

// Targets are the server-time p95 limits of section 22 where the SRS states
// one; other kinds are reported without a limit.
var Targets = map[Kind]time.Duration{
	Suggest: 3 * time.Millisecond, Count: 50 * time.Millisecond, Helpers: 25 * time.Millisecond, SearchNext: 5 * time.Millisecond,
}

// MaxErrorRate is PERF-04: server errors under 0.1% of requests.
const MaxErrorRate = 0.001

// Stats is the outcome for one kind of request.
type Stats struct {
	Kind        Kind
	Requests    int
	Errors      int // 5xx and network failures
	Refused     int // 503, counted in Errors too: the server said it is full
	Unanswered  int // no answer at all, counted in Errors too: refused connection, reset, timeout
	RateLimited int // 429: raise rate.scrapePer5Minutes on a test server
	Latency     []time.Duration
	ServerTime  []time.Duration
}

// Report is a whole run.
type Report struct {
	Config   Config
	Kinds    []*Stats
	Sent     int
	Dropped  int
	Elapsed  time.Duration
	Failures []string
}

// Places is the data a run needs: real places and listings of the server.
type Places struct {
	localities []string
	cities     []string
	states     []string
	listings   []string
	cursors    []string
	words      []string
}

// Run discovers places and listings on the server, then drives the mix.
func Run(ctx context.Context, cfg Config) (*Report, error) {
	if cfg.Rate <= 0 || cfg.Duration <= 0 {
		return nil, errors.New("loadtest: rate and duration must be positive")
	}
	if cfg.MaxInFlight <= 0 {
		cfg.MaxInFlight = max(64, cfg.Rate)
	}
	if cfg.Devices <= 0 {
		cfg.Devices = 5000
	}
	if cfg.Client == nil {
		cfg.Client = &http.Client{Timeout: 10 * time.Second, Transport: &http.Transport{
			MaxIdleConns: cfg.MaxInFlight, MaxIdleConnsPerHost: cfg.MaxInFlight, IdleConnTimeout: 90 * time.Second}}
	}
	base := strings.TrimRight(cfg.BaseURL, "/")
	t := cfg.Places
	if t == nil {
		var err error
		if t, err = Discover(ctx, cfg.Client, base); err != nil {
			return nil, err
		}
	}
	// #nosec G404 -- a seeded generator for the traffic mix, not for secrets
	rng := rand.New(rand.NewPCG(cfg.Seed, cfg.Seed^0x9e3779b97f4a7c15))
	devices := make([]string, cfg.Devices)
	networks := make([]string, cfg.Devices)
	for i := range devices {
		devices[i] = fmt.Sprintf("%032x", rng.Uint64()^uint64(i)<<20)
		if cfg.SpreadNetworks {
			networks[i] = fmt.Sprintf("10.%d.%d.%d", i>>16&255, i>>8&255, i&255)
		}
	}
	stats := map[Kind]*Stats{}
	for _, m := range mix {
		stats[m.kind] = &Stats{Kind: m.kind}
	}
	var mu sync.Mutex
	var sent, dropped atomic.Int64
	sem := make(chan struct{}, cfg.MaxInFlight)
	var wg sync.WaitGroup
	var pickMu sync.Mutex

	fire := func(due time.Time, measure bool) {
		pickMu.Lock()
		kind := pick(rng)
		path := t.path(kind, rng)
		d := rng.IntN(len(devices))
		device, network := devices[d], networks[d]
		pickMu.Unlock()
		select {
		case sem <- struct{}{}:
		default:
			if measure {
				dropped.Add(1)
			}
			return
		}
		wg.Add(1)
		go func() {
			defer wg.Done()
			defer func() { <-sem }()
			status, server := get(ctx, cfg.Client, base+path, device, network)
			if !measure {
				return
			}
			sent.Add(1)
			latency := time.Since(due)
			mu.Lock()
			defer mu.Unlock()
			stats[kind].add(status, latency, server)
		}()
	}

	interval := time.Second / time.Duration(cfg.Rate)
	start := time.Now()
	end := start.Add(cfg.Warmup + cfg.Duration)
	measureFrom := start.Add(cfg.Warmup)
	for n := 0; ; n++ {
		due := start.Add(time.Duration(n) * interval)
		if !due.Before(end) || ctx.Err() != nil {
			break
		}
		if wait := time.Until(due); wait > 0 {
			time.Sleep(wait)
		}
		fire(due, !due.Before(measureFrom))
	}
	wg.Wait()
	r := &Report{Config: cfg, Sent: int(sent.Load()), Dropped: int(dropped.Load()), Elapsed: cfg.Duration}
	for _, m := range mix {
		r.Kinds = append(r.Kinds, stats[m.kind])
	}
	r.judge()
	return r, nil
}

// add counts one request: its status (0 when no answer came), the time it
// took and the server's own time.
func (s *Stats) add(status int, latency, server time.Duration) {
	s.Requests++
	switch {
	case status == http.StatusTooManyRequests:
		s.RateLimited++
	case status == 0 || status >= 500:
		s.Errors++
		switch status {
		case http.StatusServiceUnavailable:
			s.Refused++
		case 0:
			s.Unanswered++
		}
	default:
		s.Latency = append(s.Latency, latency)
		if server > 0 {
			s.ServerTime = append(s.ServerTime, server)
		}
	}
}

// Listing is one listing of the server, for a check that needs any.
func (t *Places) Listing() string {
	if t == nil || len(t.listings) == 0 {
		return ""
	}
	return t.listings[0]
}

// CrowdConfig describes users who are online at the same time. Run sends
// requests at a fixed rate whatever the server does. Here each user keeps a
// connection of their own, asks, waits for the answer, looks at it for a few
// seconds and asks again, as a person using the app does: the server holds
// as many open connections as there are users.
type CrowdConfig struct {
	BaseURL string
	Users   int
	// Arrive is the time over which the users come online, one after the
	// other. Nothing is measured before the last of them has.
	Arrive time.Duration
	// Duration is the measured time.
	Duration time.Duration
	// ThinkMin and ThinkMax bound the pause of a user between an answer
	// and their next request.
	ThinkMin, ThinkMax time.Duration
	// Timeout is how long a user waits for one answer; 10 seconds when 0.
	Timeout time.Duration
	Seed    uint64
	Places  *Places
}

// CrowdReport is what a crowd measured.
type CrowdReport struct {
	Kinds []*Stats
	Users int
	// Silent is the number of users who never got an answer to anything.
	Silent  int
	Elapsed time.Duration
}

// Crowd holds cfg.Users users online at the same time and measures the
// answers they get.
func Crowd(ctx context.Context, cfg CrowdConfig) (*CrowdReport, error) {
	if cfg.Users <= 0 || cfg.Duration <= 0 {
		return nil, errors.New("loadtest: users and duration must be positive")
	}
	if cfg.ThinkMin < 0 || cfg.ThinkMax < cfg.ThinkMin {
		return nil, errors.New("loadtest: the pause between requests must be a range")
	}
	if cfg.Timeout <= 0 {
		cfg.Timeout = 10 * time.Second
	}
	base := strings.TrimRight(cfg.BaseURL, "/")
	places := cfg.Places
	if places == nil {
		var err error
		if places, err = Discover(ctx, &http.Client{Timeout: cfg.Timeout}, base); err != nil {
			return nil, err
		}
	}
	stats := map[Kind]*Stats{}
	for _, m := range mix {
		stats[m.kind] = &Stats{Kind: m.kind}
	}
	var mu sync.Mutex
	var silent atomic.Int64
	var wg sync.WaitGroup
	start := time.Now()
	measureFrom := start.Add(cfg.Arrive)
	end := measureFrom.Add(cfg.Duration)
	for i := range cfg.Users {
		wg.Add(1)
		go func() {
			defer wg.Done()
			n := uint64(i) // #nosec G115 -- the number of a user, never negative
			// #nosec G404 -- a seeded generator for the traffic mix, not for secrets
			rng := rand.New(rand.NewPCG(cfg.Seed, n+1))
			device := fmt.Sprintf("%032x", rng.Uint64()^n<<20)
			network := fmt.Sprintf("10.%d.%d.%d", i>>16&255, i>>8&255, i&255)
			// One connection per user, kept open between their requests.
			transport := &http.Transport{MaxConnsPerHost: 1, MaxIdleConnsPerHost: 1, IdleConnTimeout: cfg.ThinkMax + time.Minute}
			defer transport.CloseIdleConnections()
			client := &http.Client{Timeout: cfg.Timeout, Transport: transport}
			if !pause(ctx, time.Until(start.Add(cfg.Arrive*time.Duration(i)/time.Duration(cfg.Users)))) {
				return
			}
			asked, answered := false, false
			for time.Now().Before(end) {
				kind := pick(rng)
				sent := time.Now()
				status, server := get(ctx, client, base+places.path(kind, rng), device, network)
				latency := time.Since(sent)
				if ctx.Err() != nil {
					break
				}
				asked = true
				answered = answered || status != 0
				if !sent.Before(measureFrom) {
					mu.Lock()
					stats[kind].add(status, latency, server)
					mu.Unlock()
				}
				think := cfg.ThinkMin
				if spread := cfg.ThinkMax - cfg.ThinkMin; spread > 0 {
					think += time.Duration(rng.Int64N(int64(spread)))
				}
				if !pause(ctx, think) {
					break
				}
			}
			if asked && !answered {
				silent.Add(1)
			}
		}()
	}
	wg.Wait()
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	r := &CrowdReport{Users: cfg.Users, Silent: int(silent.Load()), Elapsed: cfg.Duration}
	for _, m := range mix {
		r.Kinds = append(r.Kinds, stats[m.kind])
	}
	return r, nil
}

// pause waits for d and reports whether the wait ran to its end.
func pause(ctx context.Context, d time.Duration) bool {
	if d <= 0 {
		return ctx.Err() == nil
	}
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-t.C:
		return true
	}
}

func pick(rng *rand.Rand) Kind {
	total := 0
	for _, m := range mix {
		total += m.weight
	}
	n := rng.IntN(total)
	for _, m := range mix {
		if n < m.weight {
			return m.kind
		}
		n -= m.weight
	}
	return mix[0].kind
}

var sorts = []string{"newest", "rentLowToHigh", "rentHighToLow", "nearest", "ratingHighToLow"}

func (t *Places) path(k Kind, rng *rand.Rand) string {
	// The rent limit as the app sends it: the filter's slider moves in
	// steps of 1,000 rupees, here from 8,000 to 48,000. An amount to the
	// paise would make every search a new one, which no app sends and no
	// cache can answer.
	rent := strconv.Itoa((8 + rng.IntN(41)) * 100_000)
	loc := func() string { return t.localities[rng.IntN(len(t.localities))] }
	switch k {
	case SearchLocality:
		return "/listings/search?placeId=" + url.QueryEscape(loc()) + "&radiusKm=5&rentMaxPaise=" + rent
	case SearchSorted:
		return "/listings/search?placeId=" + url.QueryEscape(loc()) + "&sort=" + sorts[rng.IntN(len(sorts))] + "&rentMaxPaise=" + rent
	case SearchCity:
		if len(t.cities) > 0 {
			return "/listings/search?placeId=" + url.QueryEscape(t.cities[rng.IntN(len(t.cities))]) + "&rentMaxPaise=" + rent
		}
		return "/listings/search?placeId=" + url.QueryEscape(loc())
	case SearchState:
		if len(t.states) > 0 {
			return "/listings/search?placeId=" + url.QueryEscape(t.states[rng.IntN(len(t.states))]) + "&rentMaxPaise=" + rent
		}
		return "/listings/search?placeId=" + url.QueryEscape(loc())
	case SearchNext:
		if len(t.cursors) > 0 {
			return t.cursors[rng.IntN(len(t.cursors))]
		}
		return "/listings/search?placeId=" + url.QueryEscape(loc())
	case Details:
		return "/listings/" + t.listings[rng.IntN(len(t.listings))]
	case Suggest:
		w := t.words[rng.IntN(len(t.words))]
		return "/locations/suggest?q=" + url.QueryEscape(w[:min(len(w), 2+rng.IntN(5))])
	case Count:
		return "/listings/search/count?placeId=" + url.QueryEscape(loc()) + "&bhk=bhk2&rentMaxPaise=" + rent
	case Helpers:
		if len(t.cities) > 0 {
			return "/search/helpers?city=" + strings.TrimPrefix(t.cities[rng.IntN(len(t.cities))], "city:")
		}
		return "/search/helpers"
	default:
		return "/config"
	}
}

// Limits of Discover: enough places to spread the load over the data, few
// enough requests to stay far below the limits a server sets for one client.
const (
	maxCityLookups   = 20
	maxFirstSearches = 20
	maxMoreSearches  = 20
	maxLocalities    = 400
)

// Discover finds places and listings the way an app does: places through
// the suggestions, each place's city by its name, and listings, further
// pages and neighbouring localities through searches. It fails when the
// server shows no locality or no listing: a run without them would not be
// the mix of real use.
func Discover(ctx context.Context, c *http.Client, base string) (*Places, error) {
	if c == nil {
		c = &http.Client{Timeout: 10 * time.Second}
	}
	base = strings.TrimRight(base, "/")
	t := &Places{}
	type place struct {
		ID, Name, Kind, City, State string
	}
	seen := map[string]bool{}
	inStates := map[string]bool{}
	var cityNames []string
	knownCity := map[string]bool{}
	add := func(p place) {
		if p.ID == "" || seen[p.ID] {
			return
		}
		seen[p.ID] = true
		t.words = append(t.words, strings.ToLower(p.Name))
		if p.State != "" {
			inStates[strings.ToLower(p.State)] = true
		}
		if name := strings.ToLower(p.City); name != "" && !knownCity[name] {
			knownCity[name] = true
			cityNames = append(cityNames, p.City)
		}
		switch p.Kind {
		case "locality", "area", "landmark":
			if len(t.localities) < maxLocalities {
				t.localities = append(t.localities, p.ID)
			}
		case "city":
			t.cities = append(t.cities, p.ID)
		}
	}
	suggest := func(q string) error {
		var res struct {
			Items []place `json:"items"`
		}
		if err := getJSON(ctx, c, base+"/locations/suggest?q="+url.QueryEscape(q), &res); err != nil {
			return err
		}
		for _, p := range res.Items {
			add(p)
		}
		return nil
	}
	for _, q := range []string{"sa", "ko", "ma", "ra", "ba", "na", "ga", "pa", "de", "mu", "ch", "be", "hy", "pu", "ah", "ja", "lu", "ka"} {
		if err := suggest(q); err != nil {
			return nil, fmt.Errorf("loadtest: place suggestions: %w", err)
		}
	}
	// The cities of the places found, by name: a visitor who types a city.
	for i := 0; i < len(cityNames) && i < maxCityLookups; i++ {
		_ = suggest(cityNames[i])
	}
	if len(t.localities) == 0 {
		return nil, errors.New("loadtest: the server suggests no localities; is it seeded?")
	}
	// The states of the places found, among the search area picker's choices.
	var regions struct {
		States []struct {
			ID, Name string
		} `json:"states"`
	}
	if err := getJSON(ctx, c, base+"/locations/regions", &regions); err != nil {
		return nil, fmt.Errorf("loadtest: search areas: %w", err)
	}
	for _, s := range regions.States {
		if inStates[strings.ToLower(s.Name)] {
			t.states = append(t.states, s.ID)
		}
	}
	search := func(placeID string) {
		var page struct {
			Items []struct {
				ID string `json:"id"`
			} `json:"items"`
			NextCursor string  `json:"nextCursor"`
			Nearby     []place `json:"nearbyLocalities"`
		}
		if err := getJSON(ctx, c, base+"/listings/search?placeId="+url.QueryEscape(placeID), &page); err != nil {
			return
		}
		for _, it := range page.Items {
			t.listings = append(t.listings, it.ID)
		}
		if page.NextCursor != "" {
			t.cursors = append(t.cursors, "/listings/search?placeId="+url.QueryEscape(placeID)+"&cursor="+url.QueryEscape(page.NextCursor))
		}
		for _, p := range page.Nearby {
			add(p)
		}
	}
	first := append(slices.Clone(t.cities[:min(len(t.cities), maxCityLookups)]), t.localities[:min(len(t.localities), maxFirstSearches)]...)
	searched := len(t.localities)
	for _, placeID := range first {
		search(placeID)
	}
	// The neighbouring localities those searches named, spread evenly.
	if found := t.localities[min(searched, len(t.localities)):]; len(found) > 0 {
		step := max(len(found)/maxMoreSearches, 1)
		for i := 0; i < len(found) && i/step < maxMoreSearches; i += step {
			search(found[i])
		}
	}
	if len(t.listings) == 0 {
		return nil, errors.New("loadtest: the searches show no listing; is the server seeded?")
	}
	return t, nil
}

func getJSON(ctx context.Context, c *http.Client, u string, v any) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return err
	}
	req.Header.Set("X-Device-Id", "0123456789abcdef0123456789abcdef")
	res, err := c.Do(req)
	if err != nil {
		return err
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusOK {
		return fmt.Errorf("%s: status %d", u, res.StatusCode)
	}
	return json.NewDecoder(io.LimitReader(res.Body, 4<<20)).Decode(v)
}

// get sends one request and returns its status and the server's own time
// (Server-Timing app;dur=...), or 0 for a network failure.
func get(ctx context.Context, c *http.Client, u, device, network string) (int, time.Duration) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return 0, 0
	}
	req.Header.Set("X-Device-Id", device)
	if network != "" {
		req.Header.Set("CF-Connecting-IP", network)
	}
	req.Header.Set("X-Client-Version", "loadtest")
	res, err := c.Do(req)
	if err != nil {
		return 0, 0
	}
	_, _ = io.Copy(io.Discard, res.Body)
	_ = res.Body.Close()
	return res.StatusCode, serverTiming(res.Header.Get("Server-Timing"))
}

func serverTiming(h string) time.Duration {
	_, v, ok := strings.Cut(h, "dur=")
	if !ok {
		return 0
	}
	ms, err := strconv.ParseFloat(strings.TrimSpace(strings.Split(v, ",")[0]), 64)
	if err != nil || ms < 0 {
		return 0
	}
	return time.Duration(ms * float64(time.Millisecond))
}

// Percentile is the p-th percentile (0 to 100) of values, nearest rank.
func Percentile(values []time.Duration, p float64) time.Duration {
	if len(values) == 0 {
		return 0
	}
	s := slices.Clone(values)
	sort.Slice(s, func(i, j int) bool { return s[i] < s[j] })
	rank := int(p/100*float64(len(s))+0.999999) - 1
	return s[min(max(rank, 0), len(s)-1)]
}

// judge records every target the run missed.
func (r *Report) judge() {
	var requests, errs int
	for _, s := range r.Kinds {
		requests += s.Requests
		errs += s.Errors
		if limit, ok := Targets[s.Kind]; ok && len(s.ServerTime) > 0 {
			if p95 := Percentile(s.ServerTime, 95); p95 > limit {
				r.Failures = append(r.Failures, fmt.Sprintf("%s: server p95 %s, target %s", s.Kind, round(p95), limit))
			}
		}
		if s.RateLimited > 0 {
			r.Failures = append(r.Failures, fmt.Sprintf("%s: %d requests rate limited (raise rate.scrapePer5Minutes on a test server)", s.Kind, s.RateLimited))
		}
	}
	if requests > 0 && float64(errs)/float64(requests) >= MaxErrorRate {
		r.Failures = append(r.Failures, fmt.Sprintf("server errors %d of %d (%.3f%%), target under 0.1%%", errs, requests, 100*float64(errs)/float64(requests)))
	}
	if want := int(float64(r.Config.Rate) * r.Config.Duration.Seconds()); r.Sent < want*99/100 {
		r.Failures = append(r.Failures, fmt.Sprintf("sent %d of %d requests (%d dropped): the client could not keep the rate", r.Sent, want, r.Dropped))
	}
}

func round(d time.Duration) time.Duration { return d.Round(10 * time.Microsecond) }

// String is the report as a table.
func (r *Report) String() string {
	var b strings.Builder
	fmt.Fprintf(&b, "%d req/s for %s (after %s warm-up): %d sent, %d dropped\n", r.Config.Rate, r.Config.Duration, r.Config.Warmup, r.Sent, r.Dropped)
	fmt.Fprintf(&b, "%-32s %8s %6s %5s %10s %10s %10s %12s %10s\n", "request", "count", "5xx", "429", "p50", "p95", "p99", "server p95", "target")
	for _, s := range r.Kinds {
		target := "-"
		if t, ok := Targets[s.Kind]; ok {
			target = t.String()
		}
		fmt.Fprintf(&b, "%-32s %8d %6d %5d %10s %10s %10s %12s %10s\n", s.Kind, s.Requests, s.Errors, s.RateLimited,
			round(Percentile(s.Latency, 50)), round(Percentile(s.Latency, 95)), round(Percentile(s.Latency, 99)),
			round(Percentile(s.ServerTime, 95)), target)
	}
	if len(r.Failures) == 0 {
		b.WriteString("PASS: every target met\n")
	} else {
		b.WriteString("FAIL:\n")
		for _, f := range r.Failures {
			b.WriteString("  - " + f + "\n")
		}
	}
	return b.String()
}
