package check

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

// Live is a server in service, as the checks reach it. They send what any
// visitor could send: requests without a sign-in, a few of each kind, at a
// pace far under the rate limits. No account is made and nothing is
// created, changed or deleted; like any visitor's, the searches and the
// listing pages opened are counted in the server's statistics.
type Live struct {
	// Public is the address visitors use, e.g. https://api.bricksmela.com.
	Public string
	// Instances are the API instances asked directly on the private
	// network, e.g. http://api1:8080. With none, those checks are skipped.
	Instances []string
	// Samples is how often each address is timed by Speed.
	Samples int
	// Run names the run; it sets the install IDs the parts present.
	Run string
	// Client sends the requests; nil means a client that follows no
	// redirect and gives up after 15 seconds.
	Client *http.Client

	// sent and limited count the requests of the part and the ones the
	// server turned away with 429.
	sent, limited atomic.Int64
}

// device is the install ID a part presents. The API counts listing reads
// per install: 60 searches and 60 listings in 5 minutes by default (20 is
// the lowest value the setting takes), and an install that goes over is
// blocked and reported to the staff as a scraper. Each part of each run is
// an install of its own and sends under the lowest value, so a check never
// blocks the next one and never raises that report.
func (l *Live) device(part string) string {
	sum := sha256.Sum256([]byte("bricksmela-check:" + l.Run + ":" + part))
	return hex.EncodeToString(sum[:16])
}

// guardedSamples is the most timing requests sent to an address the
// scraping limit counts; with the two that warm the connection it stays
// under the lowest value that limit can be set to.
const guardedSamples = 15

// featureOff reports the answer of a route whose feature is switched off in
// Settings. That is a setting, not a fault: such a route is left out.
func (a answer) featureOff() bool {
	return a.status == http.StatusForbidden && a.code() == "FEATURE_OFF"
}

// answered fails the part when the server turned more than a tenth of its
// requests away with 429. Each check leaves such answers out, so a part
// that was mostly rate limited has checked little, and must say so
// instead of passing on what was left.
func (l *Live) answered(r *Report, category string) {
	sent, limited := l.sent.Load(), l.limited.Load()
	if limited*10 > sent {
		r.Check(category, "limited", "The server answered the checks instead of rate limiting them", false,
			fmt.Sprintf("%d of %d requests answered 429", limited, sent), "at most a tenth: run this part again in a few minutes")
	}
}

func (l *Live) client() *http.Client {
	if l.Client != nil {
		return l.Client
	}
	return &http.Client{Timeout: 15 * time.Second,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
}

// answer is what came back for one request.
type answer struct {
	status int
	header http.Header
	body   []byte
	proto  string
	took   time.Duration
	server time.Duration
	err    error
}

// said is the answer in a few words, for a report.
func (a answer) said() string {
	if a.err != nil {
		return "no answer: " + brief(a.err.Error())
	}
	if code := a.code(); code != "" {
		return fmt.Sprintf("%d %s", a.status, code)
	}
	return strconv.Itoa(a.status)
}

// code is the API's error code, when the body is one of its errors.
func (a answer) code() string {
	var e struct {
		Error struct {
			Code string `json:"code"`
		} `json:"error"`
	}
	if json.Unmarshal(a.body, &e) != nil {
		return ""
	}
	return e.Error.Code
}

// apiError reports whether the body is an error in the API's own shape: a
// code, a message for the user and the request's ID.
func (a answer) apiError() bool {
	var e struct {
		Error struct {
			Code      string `json:"code"`
			Message   string `json:"message"`
			RequestID string `json:"requestId"`
		} `json:"error"`
	}
	return json.Unmarshal(a.body, &e) == nil && e.Error.Code != "" && e.Error.Message != "" && e.Error.RequestID != ""
}

func (a answer) json() bool {
	return strings.Contains(a.header.Get("Content-Type"), "application/json")
}

// challenged reports an answer Cloudflare gave in place of the server: it
// took the request for a robot's.
func (a answer) challenged() bool { return a.header.Get("Cf-Mitigated") != "" }

func brief(s string) string {
	if len(s) > 120 {
		return s[:120]
	}
	return s
}

// request describes one request to send.
type request struct {
	method  string
	url     string
	body    []byte
	device  string
	headers map[string]string
}

func (l *Live) send(ctx context.Context, rq request) answer {
	if rq.method == "" {
		rq.method = http.MethodGet
	}
	var body io.Reader
	if rq.body != nil {
		body = bytes.NewReader(rq.body)
	}
	req, err := http.NewRequestWithContext(ctx, rq.method, rq.url, body)
	if err != nil {
		return answer{err: err}
	}
	if rq.body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if rq.device != "" {
		req.Header.Set("X-Device-Id", rq.device)
	}
	req.Header.Set("X-Client-Version", "check")
	req.Header.Set("User-Agent", "bricksmela-check")
	for name, value := range rq.headers {
		req.Header.Set(name, value)
	}
	start := time.Now()
	l.sent.Add(1)
	res, err := l.client().Do(req)
	if err != nil {
		return answer{err: err, took: time.Since(start)}
	}
	b, _ := io.ReadAll(io.LimitReader(res.Body, 1<<20))
	_ = res.Body.Close()
	if res.StatusCode == http.StatusTooManyRequests {
		l.limited.Add(1)
	}
	return answer{status: res.StatusCode, header: res.Header, body: b, proto: res.Proto, took: time.Since(start),
		server: serverTime(res.Header.Get("Server-Timing"))}
}

// serverTime reads the API's own time for the request (Server-Timing).
func serverTime(h string) time.Duration {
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

// found is real data of the server, so that the checks ask for places and
// listings that exist and do not time empty answers.
type found struct {
	place   string // a place ID a search accepts
	word    string // the start of a place's name
	city    string // a city's ID, without its "city:" prefix
	listing string
	// listings are up to guardedSamples+2 listings of the sitemap, the
	// first one included: timing spreads its reads over them, so that no
	// single listing collects the views of a whole run.
	listings []string
}

// suggestion is one place the API suggests.
type suggestion struct {
	ID, Name, Kind string
}

func (l *Live) suggest(ctx context.Context, device, text string) []suggestion {
	a := l.send(ctx, request{url: l.Public + "/v1/locations/suggest?q=" + url.QueryEscape(text), device: device})
	var res struct {
		Items []suggestion `json:"items"`
	}
	if a.status != http.StatusOK || json.Unmarshal(a.body, &res) != nil {
		return nil
	}
	return res.Items
}

// discover finds a listing and the place it is in: the first listing of the
// public sitemap, its city from its details, and that city's ID through the
// suggestions, so that the search it leads to has results. On a server
// without listings it settles for any place the API suggests, and on one
// without places the fields stay empty.
func (l *Live) discover(ctx context.Context, device string) found {
	var f found
	sitemap := l.send(ctx, request{url: l.Public + "/v1/public/sitemap/1", device: device})
	var page struct {
		Items []struct {
			ID string `json:"id"`
		} `json:"items"`
	}
	if sitemap.status == http.StatusOK && json.Unmarshal(sitemap.body, &page) == nil && len(page.Items) > 0 {
		details := l.send(ctx, request{url: l.Public + "/v1/listings/" + page.Items[0].ID, device: device})
		var listing struct {
			Preview struct {
				City string `json:"city"`
			} `json:"preview"`
		}
		if details.status == http.StatusOK && json.Unmarshal(details.body, &listing) == nil {
			f.listing = page.Items[0].ID
			for _, item := range page.Items[:min(len(page.Items), guardedSamples+2)] {
				f.listings = append(f.listings, item.ID)
			}
			for _, p := range l.suggest(ctx, device, listing.Preview.City) {
				if p.Kind == "city" && strings.EqualFold(p.Name, listing.Preview.City) {
					f.place, f.city, f.word = p.ID, strings.TrimPrefix(p.ID, "city:"), strings.ToLower(p.Name)
					break
				}
			}
		}
	}
	for _, q := range []string{"ko", "mu", "de", "ba"} {
		if f.place != "" && f.city != "" {
			break
		}
		for _, p := range l.suggest(ctx, device, q) {
			if f.place == "" && p.ID != "" {
				f.place, f.word = p.ID, strings.ToLower(p.Name)
			}
			if f.city == "" && p.Kind == "city" {
				f.city = strings.TrimPrefix(p.ID, "city:")
			}
		}
	}
	if len(f.word) > 3 {
		f.word = f.word[:3]
	}
	return f
}

// Features checks that every route of the API answers as specified, with
// right, wrong and unusual requests.
func (l *Live) Features(ctx context.Context) *Report {
	r := NewReport("features")
	first := l.send(ctx, request{url: l.Public + "/healthz", device: l.device("features")})
	if first.challenged() {
		r.Skipped(Correctness, "reach", "The public address answers", "Cloudflare challenged the request as a robot's; allow this server's address in Cloudflare")
		return r
	}
	if !r.Check(Correctness, "reach", "The public address answers", first.status == http.StatusNoContent, first.said(), "204 from /healthz").ok() {
		return r
	}
	l.routes(ctx, r)
	l.data(ctx, r)
	l.unusual(ctx, r)
	l.instances(ctx, r)
	l.answered(r, Correctness)
	return r
}

func (res Result) ok() bool { return res.Status == Pass }

// routes sends every route of the list a request without a sign-in.
func (l *Live) routes(ctx context.Context, r *Report) {
	list := Routes()
	answers := make([]answer, len(list))
	var wg sync.WaitGroup
	jobs := make(chan int)
	for range 4 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := range jobs {
				rq := request{method: list[i].Method, url: l.Public + list[i].Target(), device: l.device("features")}
				if rq.method != http.MethodGet && rq.method != http.MethodDelete {
					rq.body = []byte("{}")
				}
				answers[i] = l.send(ctx, rq)
			}
		}()
	}
	for i := range list {
		jobs <- i
	}
	close(jobs)
	wg.Wait()

	type tally struct {
		total, ok int
		wrong     []string
	}
	groups := map[string]*tally{}
	var names []string
	var serverErrors, limited, errorsSeen, errorsShaped, openJSON, openValid int
	var unshaped, off []string
	for i, route := range list {
		a := answers[i]
		g := groups[route.Group()]
		if g == nil {
			g = &tally{}
			groups[route.Group()] = g
			names = append(names, route.Group())
		}
		if a.status == http.StatusTooManyRequests {
			limited++
			continue
		}
		if a.featureOff() {
			off = append(off, route.Method+" "+route.Path)
			continue
		}
		g.total++
		if a.err == nil && route.Accepts(a.status, true) {
			g.ok++
		} else {
			g.wrong = append(g.wrong, fmt.Sprintf("%s %s answered %s, wanted %s", route.Method, route.Path, a.said(), route.Wanted(true)))
		}
		if a.err != nil || (a.status >= 500 && a.status != http.StatusServiceUnavailable) {
			serverErrors++
		}
		if a.status >= 400 && route.Class != Internal {
			errorsSeen++
			if a.apiError() {
				errorsShaped++
			} else if len(unshaped) < 3 {
				unshaped = append(unshaped, route.Method+" "+route.Path)
			}
		}
		if route.Class == Open && a.json() {
			openJSON++
			if json.Valid(a.body) {
				openValid++
			}
		}
	}
	sort.Strings(names)
	total, ok := 0, 0
	for _, name := range names {
		g := groups[name]
		total, ok = total+g.total, ok+g.ok
		measured := fmt.Sprintf("%d of %d", g.ok, g.total)
		if len(g.wrong) > 0 {
			measured += ": " + strings.Join(g.wrong[:min(3, len(g.wrong))], "; ")
		}
		r.Share(Correctness, "routes."+strings.ReplaceAll(name, " ", "-"),
			fmt.Sprintf("Routes of %s answer a request without a sign-in as specified", name), g.ok, g.total, measured, "every route")
	}
	r.Set("features.routes_total", float64(total))
	r.Set("features.routes_ok", float64(ok))
	if total == 0 {
		r.Skipped(Correctness, "routes.errors", "No route answers a visitor with a server error", "no route gave an answer to check")
	} else {
		r.Check(Correctness, "routes.errors", "No route answers a visitor with a server error", serverErrors == 0,
			fmt.Sprintf("%d of %d", serverErrors, total), "none")
	}
	if len(off) > 0 {
		r.Note("%d route(s) belong to a feature that is switched off in Settings and were left out: %s", len(off), strings.Join(off[:min(5, len(off))], ", "))
	}
	measured := fmt.Sprintf("%d of %d", errorsShaped, errorsSeen)
	if len(unshaped) > 0 {
		measured += ": not " + strings.Join(unshaped, ", ")
	}
	r.Share(Correctness, "routes.error-shape", "Every refusal carries a code, a message and the request's ID", errorsShaped, errorsSeen, measured, "every refusal")
	r.Share(Correctness, "routes.json", "Open routes answer with well-formed JSON", openValid, openJSON, fmt.Sprintf("%d of %d", openValid, openJSON), "every answer")
	if limited > 0 {
		r.Note("%d route(s) answered 429 and were left out: the rate limit was reached, run this part again in a few minutes", limited)
	}
}

// data asks for what the app shows before sign-in and checks its content.
func (l *Live) data(ctx context.Context, r *Report) {
	get := func(path string) answer {
		return l.send(ctx, request{url: l.Public + path, device: l.device("features")})
	}
	config := get("/v1/config")
	var cfg map[string]json.RawMessage
	_ = json.Unmarshal(config.body, &cfg)
	_, features := cfg["features"]
	_, fairUse := cfg["fairUse"]
	r.Check(Correctness, "data.config", "The app's settings hold the feature switches and the fair-use limits",
		config.status == http.StatusOK && features && fairUse, config.said(), "200 with features and fairUse")

	plans := 0
	for _, audience := range []string{"tenant", "publisher"} {
		a := get("/v1/plans?audience=" + audience)
		var res struct {
			Items []json.RawMessage `json:"items"`
		}
		if a.status == http.StatusOK && json.Unmarshal(a.body, &res) == nil && res.Items != nil {
			plans++
		}
	}
	r.Share(Correctness, "data.plans", "Plans are listed for tenants and for publishers", plans, 2, fmt.Sprintf("%d of 2", plans), "both")

	var missing []string
	for _, doc := range []string{"terms", "privacy", "refund"} {
		if a := get("/v1/legal/" + doc); a.status != http.StatusOK {
			missing = append(missing, doc)
		}
	}
	if len(missing) == 0 {
		r.Check(Correctness, "data.legal", "The legal texts are published", true, "terms, privacy, refund", "all three")
	} else {
		r.Warned(Correctness, "data.legal", "The legal texts are published", "not published: "+strings.Join(missing, ", "),
			"all three, published by a Super Admin before launch")
	}

	refusals := []struct {
		path string
		want int
	}{
		{"/v1/listings/" + placeholder, http.StatusNotFound},
		{"/v1/legal/no-such-text", http.StatusNotFound},
		{"/v1/plans?audience=nobody", http.StatusUnprocessableEntity},
		{"/v1/listings/search", http.StatusUnprocessableEntity},
		{"/v1/nothing-here", http.StatusNotFound},
	}
	refused := 0
	var wrong []string
	for _, c := range refusals {
		if a := get(c.path); a.status == c.want && a.apiError() {
			refused++
		} else {
			wrong = append(wrong, fmt.Sprintf("%s answered %s, wanted %d", c.path, a.said(), c.want))
		}
	}
	r.Share(Correctness, "data.refusals", "What does not exist or is not valid is refused with the right status",
		refused, len(refusals), strings.Join(append([]string{fmt.Sprintf("%d of %d", refused, len(refusals))}, wrong...), "; "), "every case")

	f := l.discover(ctx, l.device("features-discover"))
	if f.place == "" {
		r.Skipped(Correctness, "data.search", "A search of a real place answers with listings", "the server suggests no place yet: load the PIN code directory and the localities")
		r.Skipped(Correctness, "data.listing", "A real listing opens", "no place to search")
		return
	}
	search := get("/v1/listings/search?placeId=" + url.QueryEscape(f.place))
	var page struct {
		Items *[]json.RawMessage `json:"items"`
	}
	_ = json.Unmarshal(search.body, &page)
	r.Check(Correctness, "data.search", "A search of a real place answers with listings",
		search.status == http.StatusOK && page.Items != nil, search.said(), "200 with a list")
	count := get("/v1/listings/search/count?placeId=" + url.QueryEscape(f.place))
	r.Check(Correctness, "data.count", "The live count of a real place answers", count.status == http.StatusOK, count.said(), "200")
	if f.listing == "" {
		r.Skipped(Correctness, "data.listing", "A real listing opens", "no listing is live on this server yet")
		return
	}
	details := get("/v1/listings/" + f.listing)
	r.Check(Correctness, "data.listing", "A real listing opens", details.status == http.StatusOK && json.Valid(details.body), details.said(), "200")
}

// unusual sends requests a careless or curious client could send. None may
// be answered with a server error.
func (l *Live) unusual(ctx context.Context, r *Report) {
	long := strings.Repeat("a", 2000)
	type odd struct {
		name   string
		method string
		path   string
		body   string
	}
	cases := []odd{
		{name: "empty search text", path: "/v1/locations/suggest?q="},
		{name: "one letter", path: "/v1/locations/suggest?q=a"},
		{name: "2,000 letters", path: "/v1/locations/suggest?q=" + long},
		{name: "emoji and Bengali script", path: "/v1/locations/suggest?q=" + url.QueryEscape("\U0001F3E0 কলকাতা")},
		{name: "only spaces", path: "/v1/locations/suggest?q=%20%20%20"},
		{name: "a null byte", path: "/v1/locations/suggest?q=%00"},
		{name: "search of a place that does not exist", path: "/v1/listings/search?placeId=loc:" + placeholder},
		{name: "search of a malformed place", path: "/v1/listings/search?placeId=%27%22%3B--"},
		{name: "negative rent", path: "/v1/listings/search?placeId=loc:" + placeholder + "&rentMaxPaise=-1"},
		{name: "rent that is not a number", path: "/v1/listings/search?placeId=loc:" + placeholder + "&rentMaxPaise=cheap"},
		{name: "rent beyond 64 bits", path: "/v1/listings/search?placeId=loc:" + placeholder + "&rentMaxPaise=99999999999999999999999"},
		{name: "radius of a million km", path: "/v1/listings/search?placeId=loc:" + placeholder + "&radiusKm=1000000"},
		{name: "unknown sort", path: "/v1/listings/search?placeId=loc:" + placeholder + "&sort=byMagic"},
		{name: "cursor that was never issued", path: "/v1/listings/search?placeId=loc:" + placeholder + "&cursor=AAAA"},
		{name: "coordinates outside the earth", path: "/v1/listings/search?lat=999&lng=999"},
		{name: "count without a place", path: "/v1/listings/search/count"},
		{name: "listing with a malformed ID", path: "/v1/listings/not-an-id"},
		{name: "PIN code with letters", path: "/v1/locations/pincodes/ABCDEF"},
		{name: "PIN code of 20 digits", path: "/v1/locations/pincodes/12345678901234567890"},
		{name: "sitemap page far past the end", path: "/v1/public/sitemap/999999"},
		{name: "sitemap page that is not a number", path: "/v1/public/sitemap/abc"},
		{name: "parsing an empty search", path: "/v1/search/parse?q="},
		{name: "parsing 2,000 letters", path: "/v1/search/parse?q=" + long},
		{name: "helpers for a city that does not exist", path: "/v1/search/helpers?city=" + placeholder},
		{name: "helpers for a malformed city", path: "/v1/search/helpers?city=%3Cscript%3E"},
		{name: "the same parameter twice", path: "/v1/plans?audience=tenant&audience=publisher"},
		{name: "a path with a double slash", path: "/v1//config"},
		{name: "a trailing slash", path: "/v1/config/"},
		{name: "a body cut off in the middle", method: http.MethodPost, path: "/v1/auth/email/otp", body: `{"email":`},
		{name: "a body that is a list", method: http.MethodPost, path: "/v1/auth/email/otp", body: `[1,2,3]`},
		{name: "a body with the wrong types", method: http.MethodPost, path: "/v1/auth/email/otp", body: `{"email":{"a":[true,null,1e400]}}`},
		{name: "a body nested 200 levels deep", method: http.MethodPost, path: "/v1/auth/email/otp",
			body: strings.Repeat(`{"a":`, 200) + "1" + strings.Repeat("}", 200)},
		{name: "a field nobody defined", method: http.MethodPost, path: "/v1/auth/password/signup", body: `{"role":"superAdmin","isAdmin":true}`},
		{name: "a method the route does not have", method: http.MethodPut, path: "/v1/config", body: `{}`},
		{name: "a method the route does not have", method: http.MethodDelete, path: "/v1/catalog/categories"},
	}
	ok, limited := 0, 0
	var wrong []string
	for _, c := range cases {
		rq := request{method: c.method, url: l.Public + c.path, device: l.device("features")}
		if c.body != "" {
			rq.body = []byte(c.body)
		}
		a := l.send(ctx, rq)
		switch {
		case a.status == http.StatusTooManyRequests:
			limited++
		case a.err == nil && a.status >= 200 && a.status < 500 && a.took < 2*time.Second:
			ok++
		default:
			wrong = append(wrong, fmt.Sprintf("%s: %s in %s", c.name, a.said(), a.took.Round(time.Millisecond)))
		}
	}
	total := len(cases) - limited
	measured := fmt.Sprintf("%d of %d", ok, total)
	if len(wrong) > 0 {
		measured += ": " + strings.Join(wrong[:min(4, len(wrong))], "; ")
	}
	r.Share(Correctness, "unusual", "Unusual and malformed requests are answered within 2 s and never with a server error", ok, total, measured, "every case")
	if limited > 0 {
		r.Note("%d unusual request(s) answered 429 and were left out", limited)
	}
}

// instances asks each API instance directly: both must serve, and say the
// same.
func (l *Live) instances(ctx context.Context, r *Report) {
	if len(l.Instances) == 0 {
		r.Skipped(Balance, "instances.ready", "Every API instance is ready", "no instance address was given")
		return
	}
	ready := 0
	var notReady, configs []string
	for _, base := range l.Instances {
		health := l.send(ctx, request{url: base + "/healthz"})
		readyz := l.send(ctx, request{url: base + "/readyz"})
		config := l.send(ctx, request{url: base + "/v1/config", device: l.device("features")})
		switch {
		case health.status != http.StatusNoContent || readyz.status != http.StatusNoContent || config.status != http.StatusOK:
			notReady = append(notReady, fmt.Sprintf("%s: healthz %s, readyz %s, config %s", base, health.said(), readyz.said(), config.said()))
		case readyz.header.Get("X-Degraded") != "":
			notReady = append(notReady, fmt.Sprintf("%s works without %s", base, readyz.header.Get("X-Degraded")))
		default:
			ready++
		}
		configs = append(configs, string(config.body))
	}
	measured := fmt.Sprintf("%d of %d", ready, len(l.Instances))
	if len(notReady) > 0 {
		measured += ": " + strings.Join(notReady, "; ")
	}
	r.Share(Balance, "instances.ready", "Every API instance is ready, with the database and Redis", ready, len(l.Instances), measured, "every instance")
	same := true
	for _, c := range configs[1:] {
		same = same && c == configs[0]
	}
	r.Check(Balance, "instances.agree", "The instances give the same answer", same && configs[0] != "",
		map[bool]string{true: "the same settings", false: "different settings"}[same], "the same")
}
