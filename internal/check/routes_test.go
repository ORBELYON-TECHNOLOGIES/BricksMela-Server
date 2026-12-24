package check_test

import (
	"io"
	"net/http"
	"os"
	"sort"
	"strings"
	"testing"

	"github.com/go-chi/chi/v5"

	"bricksmela/backend/internal/apptest"
	"bricksmela/backend/internal/check"
)

// anonymous sends the request the live check sends: no sign-in, an empty
// JSON body where a body is expected.
func anonymous(t *testing.T, base string, r check.Route) int {
	t.Helper()
	var body io.Reader
	if r.Method != http.MethodGet && r.Method != http.MethodDelete {
		body = strings.NewReader("{}")
	}
	req, err := http.NewRequest(r.Method, base+r.Target(), body)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Device-Id", "0123456789abcdef0123456789abcdef")
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	_, _ = io.Copy(io.Discard, res.Body)
	_ = res.Body.Close()
	return res.StatusCode
}

// TestRouteList holds routes.tsv to the router: every route is listed with
// the class the API itself shows, and nothing is listed that is gone.
func TestRouteList(t *testing.T) {
	e := apptest.New(t)
	routes, ok := e.App.Handler().(chi.Routes)
	if !ok {
		t.Fatal("the handler does not list its routes")
	}
	var lines []string
	err := chi.Walk(routes, func(method, path string, _ http.Handler, _ ...func(http.Handler) http.Handler) error {
		r := check.Route{Method: method, Path: strings.TrimSuffix(path, "/")}
		status := anonymous(t, e.Server.URL, r)
		if status >= 500 && status != http.StatusServiceUnavailable {
			t.Errorf("%s %s answers %d to a request without a sign-in", method, r.Path, status)
		}
		r.Class = check.Classify(method, r.Path, status)
		if !r.Accepts(status, false) {
			t.Errorf("%s %s is %s and answers %d, which that class does not accept", method, r.Path, r.Class, status)
		}
		lines = append(lines, r.Method+"\t"+r.Path+"\t"+r.Class)
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	sort.Strings(lines)
	want := strings.Join(lines, "\n") + "\n"
	if os.Getenv("BM_UPDATE_ROUTES") != "" {
		if err := os.WriteFile("routes.tsv", []byte(want), 0o600); err != nil {
			t.Fatal(err)
		}
		return
	}
	var have []string
	for _, r := range check.Routes() {
		have = append(have, r.Method+"\t"+r.Path+"\t"+r.Class)
	}
	sort.Strings(have)
	if got := strings.Join(have, "\n") + "\n"; got != want {
		t.Fatalf("routes.tsv does not match the router (%d listed, %d routed): BM_UPDATE_ROUTES=1 go test ./internal/check -run RouteList",
			len(have), len(lines))
	}
}
