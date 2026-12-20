package app_test

import (
	"net/http"
	"os"
	"regexp"
	"sort"
	"strings"
	"testing"

	"github.com/go-chi/chi/v5"

	"bricksmela/backend/internal/apptest"
)

var (
	dartCall  = regexp.MustCompile(`_c\.(get|post|patch|put|delete)\(\s*'([^']+)'`)
	dartParam = regexp.MustCompile(`\$\{[^}]+\}|\$[A-Za-z_][A-Za-z0-9_.]*`)
	chiParam  = regexp.MustCompile(`\{[^}]+\}`)
)

// TestAppAPIContract (MAINT-01): every endpoint the public app and the admin
// app call exists on the server with that method, so the clients and the
// API cannot drift apart unnoticed.
func TestAppAPIContract(t *testing.T) {
	clients := []struct{ file, prefix string }{
		{publicAppFile(t, "packages/bm_api/lib/src/http/http_apis.dart"), "/v1"},
		{adminAppFile(t, "apps/bricksmela_admin/lib/api.dart"), "/admin/v1"},
	}
	e := apptest.New(t)
	routes, ok := e.App.Handler().(chi.Routes)
	if !ok {
		t.Fatal("the handler is not a chi router")
	}
	served := map[string]bool{}
	err := chi.Walk(routes, func(method, route string, _ http.Handler, _ ...func(http.Handler) http.Handler) error {
		served[method+" "+chiParam.ReplaceAllString(strings.TrimSuffix(route, "/"), "{}")] = true
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	var missing []string
	checked := 0
	for _, c := range clients {
		src, err := os.ReadFile(c.file)
		if err != nil {
			t.Fatalf("%s: %v", c.file, err)
		}
		for _, m := range dartCall.FindAllStringSubmatch(string(src), -1) {
			path, _, _ := strings.Cut(m[2], "?")
			path = c.prefix + dartParam.ReplaceAllString(path, "{}")
			key := strings.ToUpper(m[1]) + " " + strings.TrimSuffix(path, "/")
			checked++
			if !served[key] {
				missing = append(missing, key)
			}
		}
	}
	if checked < 80 {
		t.Fatalf("only %d client calls found: the parser no longer matches the clients", checked)
	}
	sort.Strings(missing)
	if len(missing) > 0 {
		t.Fatalf("the apps call endpoints the server does not serve:\n%s", strings.Join(missing, "\n"))
	}
	t.Logf("%d client calls match served routes", checked)
}
