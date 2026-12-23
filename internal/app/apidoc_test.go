package app_test

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"

	"bricksmela/backend/internal/apptest"
	"bricksmela/backend/internal/platform/apperr"
)

// apiDocFile is the API reference, kept beside the README.
const apiDocFile = "../../API.md"

type docRoute struct {
	method, path string
	access       string // who may call it, as the server answered
	key          bool   // refuses a request without an Idempotency-Key
}

// TestAPIReferenceIsCurrent builds the API reference from the running
// server and compares it with API.md, so the file cannot fall behind the
// code. Every route comes from the router itself; who may call it and
// whether it needs an Idempotency-Key come from real requests: one without
// a token, one as a signed-in user (or as a staff member with no
// permissions). To write the file again after a change:
//
//	BM_UPDATE_API_DOC=1 go test ./internal/app -run TestAPIReferenceIsCurrent
func TestAPIReferenceIsCurrent(t *testing.T) {
	e := apptest.New(t)
	seedPlace(t, e)
	router, ok := e.App.Handler().(chi.Routes)
	if !ok {
		t.Fatal("the handler is not a chi router")
	}
	var routes []*docRoute
	if err := chi.Walk(router, func(method, route string, _ http.Handler, _ ...func(http.Handler) http.Handler) error {
		if len(route) > 1 {
			route = strings.TrimSuffix(route, "/")
		}
		routes = append(routes, &docRoute{method: method, path: route})
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	order := map[string]int{"GET": 0, "POST": 1, "PUT": 2, "PATCH": 3, "DELETE": 4}
	sort.Slice(routes, func(i, j int) bool {
		if routes[i].path != routes[j].path {
			return routes[i].path < routes[j].path
		}
		return order[routes[i].method] < order[routes[j].method]
	})
	if len(routes) < 150 {
		t.Fatalf("only %d routes found", len(routes))
	}

	// One request, as the apps send it. Each comes from its own network
	// address and device, so the rate limits (not the subject here) never
	// answer instead of the route.
	sent := 0
	probe := func(method, path, token string) (status int, message string) {
		t.Helper()
		sent++
		var body io.Reader
		if method == http.MethodPost || method == http.MethodPut || method == http.MethodPatch {
			body = strings.NewReader("{}")
		}
		req, err := http.NewRequest(method, e.Server.URL+path, body)
		if err != nil {
			t.Fatal(err)
		}
		if body != nil {
			req.Header.Set("Content-Type", "application/json")
		}
		req.Header.Set("CF-Connecting-IP", fmt.Sprintf("10.%d.%d.%d", sent>>16&255, sent>>8&255, sent&255))
		req.Header.Set("X-Device-Id", fmt.Sprintf("doc-device-%06d", sent))
		if token != "" {
			req.Header.Set("Authorization", "Bearer "+token)
		}
		client := *e.Server.Client()
		client.Timeout = 20 * time.Second
		res, err := client.Do(req)
		if err != nil {
			t.Fatalf("%s %s: %v", method, path, err)
		}
		defer res.Body.Close()
		raw, _ := io.ReadAll(io.LimitReader(res.Body, 1<<20))
		var failure struct {
			Error struct{ Message string } `json:"error"`
		}
		_ = json.Unmarshal(raw, &failure)
		if res.StatusCode == http.StatusTooManyRequests {
			t.Fatalf("%s %s was rate limited: the answer says nothing about the route", method, path)
		}
		return res.StatusCode, failure.Error.Message
	}
	// A path with its parameters filled in: an ID that names nothing, a
	// real gateway, a PIN code.
	fill := func(path string) string {
		return chiParam.ReplaceAllStringFunc(path, func(p string) string {
			switch {
			case strings.Contains(p, "gateway"):
				return "cashfree"
			case strings.Contains(p, "pin"):
				return "700091"
			}
			return "01936b2f-0000-7000-8000-00000000d0c5"
		})
	}
	const keyNeeded = "An Idempotency-Key header is required."

	// The callers. A request may end its caller's session (sign-out,
	// account deletion): each is checked after a write and replaced.
	users := 0
	newUser := func(role string) *apptest.Client {
		users++
		return signUp(t, e, role, fmt.Sprintf("reference%d@example.com", users), "Reference Reader")
	}
	tenant, owner := newUser("tenant"), newUser("owner")
	staffCount := 0
	newStaff := func() *apptest.Client {
		staffCount++
		return staff(t, e, fmt.Sprintf("reference%d@bricksmela.com", staffCount), "Reference Staff", false, nil).c
	}
	clerk := newStaff() // a staff account with no permission at all
	alive := func(c *apptest.Client, me string) bool {
		status, _ := probe(http.MethodGet, me, c.Access)
		return status == http.StatusOK
	}

	for _, r := range routes {
		path := fill(r.path)
		write := r.method != http.MethodGet
		anonymous, _ := probe(r.method, path, "")
		switch {
		case anonymous != http.StatusUnauthorized:
			r.access = "open"
		case strings.HasPrefix(r.path, "/admin/v1"):
			status, _ := probe(r.method, path, clerk.Access)
			switch status {
			case http.StatusUnauthorized:
				r.access = "open, checks what is sent"
			case http.StatusForbidden:
				r.access = "staff with the permission"
			default:
				r.access = "staff"
			}
			if write && !alive(clerk, "/admin/v1/me") {
				clerk = newStaff()
			}
		default:
			status, message := probe(r.method, path, tenant.Access)
			if status == http.StatusForbidden {
				// Not for a tenant: an owner may be the one it is for.
				if s, m := probe(r.method, path, owner.Access); s != http.StatusForbidden {
					status, message = s, m
				}
				if write && !alive(owner, "/v1/me") {
					owner = newUser("owner")
				}
			}
			if status == http.StatusUnauthorized {
				r.access = "open, checks what is sent"
			} else {
				r.access = "signed-in user"
			}
			r.key = message == keyNeeded
			if write && !alive(tenant, "/v1/me") {
				tenant = newUser("tenant")
			}
		}
	}

	// Nothing of the staff API but signing in is answered without a staff
	// session: no validation message, no "not found", only 401.
	signIn := map[string]bool{"/admin/v1/auth/login": true, "/admin/v1/auth/totp": true, "/admin/v1/auth/refresh": true}
	for _, r := range routes {
		if strings.HasPrefix(r.path, "/admin/v1/") && !signIn[r.path] && (r.access == "open" || r.access == "open, checks what is sent") {
			t.Errorf("%s %s of the staff API is answered without a staff session", r.method, r.path)
		}
	}
	// The routes the fixed text names must exist and behave as it says.
	for _, named := range []string{"POST /v1/orders", "POST /v1/listings/{id}/tag", "POST /v1/support/tickets"} {
		found := false
		for _, r := range routes {
			if r.method+" "+r.path == named {
				found = r.key && r.access == "signed-in user"
			}
		}
		if !found {
			t.Fatalf("%s is named in the reference's text as a signed-in route that needs an Idempotency-Key; the server says otherwise", named)
		}
	}
	doc := renderAPIReference(routes)
	if os.Getenv("BM_UPDATE_API_DOC") != "" {
		if err := os.WriteFile(apiDocFile, doc, 0o600); err != nil {
			t.Fatal(err)
		}
		t.Logf("%s written: %d routes, %d requests sent", apiDocFile, len(routes), sent)
		return
	}
	have, err := os.ReadFile(apiDocFile)
	if err != nil {
		t.Fatalf("%v: write it with BM_UPDATE_API_DOC=1", err)
	}
	have = bytes.ReplaceAll(have, []byte("\r\n"), []byte("\n"))
	if !bytes.Equal(have, doc) {
		was, now := strings.Split(string(have), "\n"), strings.Split(string(doc), "\n")
		for i := 0; i < len(was) || i < len(now); i++ {
			var a, b string
			if i < len(was) {
				a = was[i]
			}
			if i < len(now) {
				b = now[i]
			}
			if a != b {
				t.Fatalf("API.md is not what the server serves (first difference at line %d).\n  file:   %s\n  server: %s\n"+
					"Write it again: BM_UPDATE_API_DOC=1 go test ./internal/app -run TestAPIReferenceIsCurrent", i+1, a, b)
			}
		}
	}
	t.Logf("API.md matches the server: %d routes, %d requests sent", len(routes), sent)
}

// renderAPIReference writes the reference: fixed text about the rules every
// route follows, the error codes from the code that sends them, and the
// routes.
func renderAPIReference(routes []*docRoute) []byte {
	var b bytes.Buffer
	w := func(format string, args ...any) { fmt.Fprintf(&b, format+"\n", args...) }
	w("# BricksMela API reference")
	w("")
	w("<!-- Generated from the running server by TestAPIReferenceIsCurrent (internal/app/apidoc_test.go).")
	w("     Do not edit by hand: the test fails when this file and the server differ.")
	w("     Write it again with: BM_UPDATE_API_DOC=1 go test ./internal/app -run TestAPIReferenceIsCurrent -->")
	w("")
	w("This file lists every route the API serves, who may call it and which routes need an")
	w("`Idempotency-Key`. The routes are read from the router itself. The \"Access\" and")
	w("\"Idempotency-Key\" columns are what the server answered to real requests in the test: one")
	w("without a token, one as a signed-in user (tenant, then owner), or one as a staff member who")
	w("has no permission. Request and response fields are not listed here: the apps' client")
	w("(`frontend/packages/bm_api`, `frontend/apps/bricksmela_admin/lib/api.dart`) and the")
	w("handlers are the source for those, and `TestAppAPIContract` checks that every call the")
	w("apps make is served.")
	w("")
	w("## Rules every route follows")
	w("")
	w("- **Base paths.** The apps use `/v1`, the admin app uses `/admin/v1`. `/healthz` and")
	w("  `/readyz` are for the load balancer and the deploy script.")
	w("- **Signing in.** `Authorization: Bearer <access token>`. App tokens are not accepted by the")
	w("  admin API and staff tokens are not accepted by the app API.")
	w("- **Request headers.** `X-Request-Id` (optional; one is made when it is missing),")
	w("  `X-Device-Id`, `X-Client-Version`, `X-Firebase-AppCheck`, and `Idempotency-Key` where the")
	w("  table says so.")
	w("- **Response headers.** `X-Request-Id` on every response; `Server-Timing: app;dur=<ms>`, the")
	w("  time the server spent; `Retry-After` (seconds) when the answer is \"wait and try again\".")
	w("- **Errors.** One format: `{\"error\":{\"code\":\"...\",\"message\":\"...\",\"requestId\":\"...\",\"fields\":{...}}}`.")
	w("  `fields` is present only for errors about named fields. Codes are listed below.")
	w("- **Idempotency-Key.** 16 to 128 visible ASCII characters. A route marked \"required\" answers")
	w("  400 `BAD_REQUEST` without it. Creating an order (`POST /v1/orders`), tagging a listing")
	w("  (`POST /v1/listings/{id}/tag`) and opening a support ticket (`POST /v1/support/tickets`)")
	w("  keep the key with a fingerprint of the request: the same key with the same request returns")
	w("  the first result again and does nothing twice; the same key with a different request is")
	w("  refused with 409 `CONFLICT`. Asking for an email code (`POST /v1/auth/email/otp`) takes")
	w("  the key optionally, with the same rule.")
	w("- **Overload.** When an instance already serves as many requests as it is allowed to, a new")
	w("  one waits 25 ms for a free place and is then answered 503 `UNAVAILABLE` with `Retry-After`.")
	w("- **Health.** `/healthz` answers 204 while the process runs. `/readyz` answers 204 when the")
	w("  database answers, with `X-Degraded: redis` when Redis does not; it answers 503")
	w("  `UNAVAILABLE` when the database does not answer and from the moment the instance starts")
	w("  to stop.")
	w("- **Unknown routes.** 404 `NOT_FOUND`; a known path with another method, 400 `BAD_REQUEST`.")
	w("- **Payment webhooks.** `POST /v1/webhooks/{gateway}` (`cashfree`, `razorpay`) checks the")
	w("  gateway's signature over the exact body; `POST /v1/webhooks/google-play` checks Google's")
	w("  signed token, and answers 503 `UNAVAILABLE` while Play notifications are not set up. A")
	w("  wrong signature is answered 401 and changes nothing.")
	w("")
	w("## Error codes")
	w("")
	w("| Code | HTTP status | Default message |")
	w("| --- | --- | --- |")
	for _, c := range apperr.Codes() {
		w("| `%s` | %d | %s |", c.Code, c.Status, c.Message)
	}
	w("")
	w("## Access, as the tables name it")
	w("")
	w("- **open**: answered without a token.")
	w("- **open, checks what is sent**: no session is needed, and the request must carry its own")
	w("  proof (a password, a code, a refresh token, or the sender's signature); without it the")
	w("  answer is 401.")
	w("- **signed-in user**: 401 without a user's token. What the user may do there (a plan, a")
	w("  verified number, the owner of the listing) is decided by the route.")
	w("- **staff with the permission**: 401 without a staff session; a staff member who lacks the")
	w("  route's permission is answered 403 before the request is validated. Where the permission")
	w("  depends on what is asked (creating or editing an entry, suspending or banning a user), a")
	w("  staff member with none of them is refused before the request is read, and the exact one")
	w("  is checked as soon as the request is parsed. Super Admins have every permission.")
	w("- **staff**: 401 without a staff session. The route is for every staff member: their own")
	w("  account and signing out.")
	sections := []struct{ title, prefix string }{
		{"Service", ""},
		{"App API (`/v1`)", "/v1"},
		{"Admin API (`/admin/v1`)", "/admin/v1"},
	}
	total := 0
	for _, s := range sections {
		var rows []*docRoute
		for _, r := range routes {
			app, admin := strings.HasPrefix(r.path, "/v1/"), strings.HasPrefix(r.path, "/admin/v1/")
			if (s.prefix == "" && !app && !admin) || (s.prefix == "/v1" && app) || (s.prefix == "/admin/v1" && admin) {
				rows = append(rows, r)
			}
		}
		total += len(rows)
		w("")
		w("## %s: %d routes", s.title, len(rows))
		w("")
		w("| Method | Path | Access | Idempotency-Key |")
		w("| --- | --- | --- | --- |")
		for _, r := range rows {
			key := ""
			if r.key {
				key = "required"
			}
			w("| %s | `%s` | %s | %s |", r.method, r.path, r.access, key)
		}
	}
	if total != len(routes) {
		panic(fmt.Sprintf("%d of %d routes placed in a section", total, len(routes)))
	}
	return b.Bytes()
}

// A caller without a staff session learns nothing from the staff API: not
// what a form expects, not which settings exist. Before the session check
// was moved in front of every handler, the first answered 422 and the
// second 404.
func TestStaffAPINeedsASessionFirst(t *testing.T) {
	e := apptest.New(t)
	anonymous := e.Client("/admin/v1")
	for _, c := range []struct {
		method, path string
		body         any
	}{
		{http.MethodPost, "/promo", map[string]any{}},
		{http.MethodPatch, "/settings/no.such.setting", map[string]any{"value": 1}},
		{http.MethodPatch, "/settings/rate.searchPerMinute", map[string]any{"value": 1}},
		{http.MethodPost, "/users/01936b2f-0000-7000-8000-00000000d0c5/sanction", map[string]any{}},
		{http.MethodPut, "/costs/2026-11/server", map[string]any{}},
		{http.MethodPost, "/content/legal", map[string]any{}},
		{http.MethodGet, "/dashboard", nil},
	} {
		res := anonymous.Do(c.method, c.path, c.body, "")
		if res.Status != http.StatusUnauthorized || res.Code() != string(apperr.Unauthorized) {
			t.Errorf("%s %s without a staff session: %d %s", c.method, c.path, res.Status, res.Raw)
		}
	}
	// An app user's token is not a staff session.
	user := signUp(t, e, "tenant", "tara@example.com", "Tara Sen")
	asUser := e.Client("/admin/v1")
	asUser.Access = user.Access
	if res := asUser.Do(http.MethodPost, "/promo", map[string]any{}, ""); res.Status != http.StatusUnauthorized {
		t.Errorf("an app user's token on the staff API: %d %s", res.Status, res.Raw)
	}
}
