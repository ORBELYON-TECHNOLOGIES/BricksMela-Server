package app_test

import (
	"bytes"
	"context"
	"net/http"
	"sync"
	"testing"
	"time"

	"bricksmela/backend/internal/apptest"
)

// Ten rapid Tag taps, in parallel, create exactly one lead (TAG-02).
func TestParallelTagsMakeOneLead(t *testing.T) {
	e := apptest.New(t)
	seedPlace(t, e)
	owner := signUp(t, e, "owner", "owner@example.com", "Sunil Ghosh")
	id := publishListing(t, e, owner, "Sunil Ghosh")
	tenant := signUp(t, e, "tenant", "tara@example.com", "Tara Sen")
	buy(t, e, tenant, "tenant7")
	verifyWhatsApp(t, e, tenant, "9000000001")
	body := map[string]any{"shareCall": true, "shareWhatsApp": false, "consent": true}
	for _, sameKey := range []bool{true, false} {
		e.Advance(2 * time.Minute) // a fresh Tag rate-limit window (5 per minute)
		key := apptest.Key()
		var wg sync.WaitGroup
		codes := make([]int, 10)
		for i := range 10 {
			wg.Add(1)
			go func() {
				defer wg.Done()
				k := key
				if !sameKey {
					k = apptest.Key()
				}
				codes[i] = tenant.Do(http.MethodPost, "/listings/"+id+"/tag", body, k).Status
			}()
		}
		wg.Wait()
		var leads int
		_ = e.App.D.Pool.QueryRow(context.Background(), `SELECT count(*) FROM engagement.leads WHERE listing_id = $1 AND withdrawn_at IS NULL`, id).Scan(&leads)
		if leads != 1 {
			t.Fatalf("sameKey=%v: %d active leads (statuses %v)", sameKey, leads, codes)
		}
		ok := 0
		for _, c := range codes {
			switch c {
			case http.StatusOK:
				ok++
			case http.StatusConflict, http.StatusTooManyRequests:
			default:
				t.Fatalf("unexpected status %d in %v", c, codes)
			}
		}
		if ok == 0 {
			t.Fatalf("no tap succeeded: %v", codes)
		}
		tenant.Do(http.MethodDelete, "/listings/"+id+"/tag", nil, "").Must(t, http.StatusNoContent)
	}
}

// Webhooks carry the provider's own credentials and reach their handler.
func TestWebhookBypassesAppTokens(t *testing.T) {
	e := apptest.New(t)
	req, _ := http.NewRequest(http.MethodPost, e.Server.URL+"/v1/webhooks/google-play", bytes.NewReader([]byte(`{}`)))
	req.Header.Set("Authorization", "Bearer eyJ.google.oidc")
	res, err := e.Server.Client().Do(req)
	if err != nil {
		t.Fatal(err)
	}
	res.Body.Close()
	// Not configured in tests: the handler answers 503, not the token check's 401.
	if res.StatusCode != http.StatusServiceUnavailable {
		t.Fatalf("status %d", res.StatusCode)
	}
}

// An edit while waiting for review restarts the checks and the wait.
func TestEditDuringReviewIsCheckedAgain(t *testing.T) {
	e := apptest.New(t)
	seedPlace(t, e)
	owner := signUp(t, e, "broker", "b@example.com", "Bikash Roy")
	verifyWhatsApp(t, e, owner, "9831111112")
	buy(t, e, owner, "publisher7")
	id := publishPending(t, e, owner, "Bikash Roy")
	content := listingContent(e.Clock.Now().AddDate(0, 0, 2))
	content["rent"].(map[string]any)["brokeragePaise"] = 900000
	content["name"] = "Flat for sale near lake"
	var photo map[string]any
	got := owner.Do(http.MethodGet, "/me/listings/"+id, nil, "").Must(t, http.StatusOK)
	photo = got.Body["content"].(map[string]any)["photos"].([]any)[0].(map[string]any)
	content["photos"] = []map[string]any{{"id": photo["id"], "label": "mainRoom", "isCover": true}}
	owner.Do(http.MethodPatch, "/me/listings/"+id, content, "").Must(t, http.StatusOK)
	var flags []string
	_ = e.App.D.Pool.QueryRow(context.Background(), `SELECT flags FROM moderation.queue WHERE listing_id = $1`, id).Scan(&flags)
	if len(flags) == 0 {
		t.Fatal("a blocked phrase added during review was not flagged")
	}
	e.Advance(2 * 60 * 60e9)
	e.RunJobs()
	if s := owner.Do(http.MethodGet, "/me/listings/"+id, nil, "").Must(t, http.StatusOK).Body["status"]; s != "pendingReview" {
		t.Fatalf("flagged listing went live: %v", s)
	}
}

// publishPending submits a complete listing in auto-live mode without
// running the wait.
func publishPending(t *testing.T, e *apptest.Env, owner *apptest.Client, name string) string {
	t.Helper()
	content := listingContent(e.Clock.Now().AddDate(0, 0, 2))
	content["rent"].(map[string]any)["brokeragePaise"] = 900000
	id := owner.Do(http.MethodPost, "/me/listings", content, "").Must(t, http.StatusOK).Body["id"].(string)
	webp := mustRead(t, "../apptest/testdata/photo.webp")
	up := owner.Do(http.MethodPost, "/me/listings/"+id+"/photos/upload-urls",
		map[string]any{"photos": []map[string]any{{"bytes": len(webp), "contentType": "image/webp", "label": "mainRoom"}}}, "").Must(t, http.StatusOK)
	slot := up.Body["uploads"].([]any)[0].(map[string]any)
	e.Store.Upload(slot["uploadUrl"].(string), webp)
	e.Advance(10e9)
	e.RunJobs("photo.process")
	content["photos"] = []map[string]any{{"id": slot["photoId"], "label": "mainRoom", "isCover": true}}
	owner.Do(http.MethodPatch, "/me/listings/"+id, content, "").Must(t, http.StatusOK)
	decl := owner.Do(http.MethodGet, "/me/declaration", nil, "").Must(t, http.StatusOK)
	owner.Do(http.MethodPost, "/me/listings/"+id+"/declaration", map[string]any{"declarationVersion": decl.Body["version"],
		"typedName": name, "signaturePng": apptest.PNG(), "agreed": true}, apptest.Key()).Must(t, http.StatusOK)
	return id
}
