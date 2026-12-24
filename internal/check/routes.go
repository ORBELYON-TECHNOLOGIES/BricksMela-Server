package check

import (
	_ "embed"
	"net/http"
	"regexp"
	"strings"
)

// routes.tsv lists every route of the API: method, path and what a request
// without a sign-in must be answered with. The test of this package walks
// the real router and fails when the file and the router differ, so a new
// route cannot ship without being checked on the live server:
//
//	BM_UPDATE_ROUTES=1 go test ./internal/check -run RouteList
//
//go:embed routes.tsv
var routesFile string

// How a route answers a request that carries no sign-in.
const (
	// Open answers anyone: 200 or 204.
	Open = "open"
	// Lookup answers anyone, and needs an ID or a filter the bare request
	// does not give: 404 or a validation error.
	Lookup = "lookup"
	// SignIn refuses whoever is not signed in: 401.
	SignIn = "signin"
	// Entry is where the signed-out start (sign-in, codes, webhooks): an
	// empty request is refused, by validation, by the device check or
	// because the provider behind it is not connected.
	Entry = "entry"
	// Internal is for the server's own use: Nginx hides it from the public.
	Internal = "internal"
)

// Route is one line of routes.tsv.
type Route struct {
	Method string
	Path   string
	Class  string
}

// Routes is the route list.
func Routes() []Route {
	var out []Route
	for _, line := range strings.Split(routesFile, "\n") {
		f := strings.Split(strings.TrimRight(line, "\r"), "\t")
		if len(f) == 3 {
			out = append(out, Route{Method: f[0], Path: f[1], Class: f[2]})
		}
	}
	return out
}

// Classify is the class of a route, from what the API answers a request
// without a sign-in and with an empty JSON body.
func Classify(method, path string, status int) string {
	switch {
	case path == "/readyz":
		return Internal
	case status == http.StatusUnauthorized:
		return SignIn
	case method == http.MethodGet && status < 300:
		return Open
	case method == http.MethodGet:
		return Lookup
	default:
		return Entry
	}
}

// placeholder stands in for every {id} of a path: a well-formed ID that
// names nothing.
const placeholder = "01936b2f-0000-7000-8000-000000000001"

var pathParam = regexp.MustCompile(`\{[^}]+\}`)

// Target is the path to request: the route with its IDs filled in.
func (r Route) Target() string { return pathParam.ReplaceAllString(r.Path, placeholder) }

// Accepts reports whether status is a right answer to a request without a
// sign-in. Through the public address the internal routes are hidden; asked
// directly, an instance answers them.
func (r Route) Accepts(status int, public bool) bool {
	switch r.Class {
	case Open:
		return status == http.StatusOK || status == http.StatusNoContent
	case Internal:
		if public {
			return status == http.StatusNotFound
		}
		return status == http.StatusNoContent
	case Lookup:
		return status == http.StatusBadRequest || status == http.StatusNotFound || status == http.StatusUnprocessableEntity
	case SignIn:
		// A request that changes something may be stopped by the device
		// check before the sign-in is looked at.
		return status == http.StatusUnauthorized || (r.Method != http.MethodGet && status == http.StatusForbidden)
	case Entry:
		switch status {
		case http.StatusBadRequest, http.StatusUnauthorized, http.StatusForbidden, http.StatusNotFound,
			http.StatusUnprocessableEntity, http.StatusServiceUnavailable:
			return true
		}
	}
	return false
}

// Wanted says what Accepts accepts, for a report.
func (r Route) Wanted(public bool) string {
	switch r.Class {
	case Open:
		return "200 or 204"
	case Internal:
		if public {
			return "404 (hidden from the public)"
		}
		return "204"
	case Lookup:
		return "400, 404 or 422"
	case SignIn:
		if r.Method != http.MethodGet {
			return "401 or 403"
		}
		return "401"
	default:
		return "refused: 400, 401, 403, 404, 422 or 503"
	}
}

// Group is the part of the API a route belongs to: the staff console, or
// the first word of an app route.
func (r Route) Group() string {
	switch {
	case strings.HasPrefix(r.Path, "/admin/v1"):
		return "staff console"
	case strings.HasPrefix(r.Path, "/v1/"):
		word, _, _ := strings.Cut(strings.TrimPrefix(r.Path, "/v1/"), "/")
		return word
	default:
		return "server"
	}
}
