package app_test

import (
	"context"
	"net/http"
	"testing"
	"time"

	"bricksmela/backend/internal/app"
	"bricksmela/backend/internal/apptest"
	"bricksmela/backend/internal/listing"
	"bricksmela/backend/internal/platform/settings"
)

// TestHousekeepingAndRetention covers the scheduled rules: resolved tickets
// close 7 days after being resolved and cannot be reopened after that
// (SUP-01); a listing waiting past the red mark alerts the Super Admins once
// (MOD-03); a failed auto-renew charge tells the user once a day (BR-15);
// withdrawn and year-old leads, year-old Show number and viewer records are
// deleted (PRIV-06, PRIV-04); rejected listings become deleted and deleted
// listings are emptied after 30 days (PRIV-10).
func TestHousekeepingAndRetention(t *testing.T) {
	e := apptest.New(t)
	seedPlace(t, e)
	e.Set(settings.RateScrape, 1000)
	ctx := context.Background()
	count := func(sql string, args ...any) int {
		t.Helper()
		var n int
		if err := e.App.D.Pool.QueryRow(ctx, sql, args...).Scan(&n); err != nil {
			t.Fatalf("%v\n%s", err, sql)
		}
		return n
	}
	mails := e.Mail.Count

	// A live listing, a subscribed tenant, a Tag that is then withdrawn.
	owner := signUp(t, e, "owner", "owner@example.com", "Sunil Ghosh")
	id := publishListing(t, e, owner, "Sunil Ghosh")
	tenant := signUp(t, e, "tenant", "tina@example.com", "Tina Paul")
	buy(t, e, tenant, "tenant7")
	verifyWhatsApp(t, e, tenant, "9123456780")
	tenant.Do(http.MethodGet, "/listings/"+id, nil, "").Must(t, http.StatusOK)
	tenant.Do(http.MethodPost, "/listings/"+id+"/reveal-number", nil, "").Must(t, http.StatusOK)
	tag := map[string]any{"shareCall": true, "shareWhatsApp": true, "message": "Sunday visit?", "consent": true}
	tenant.Do(http.MethodPost, "/listings/"+id+"/tag", tag, apptest.Key()).Must(t, http.StatusOK)
	tenant.Do(http.MethodDelete, "/listings/"+id+"/tag", nil, "").Must(t, http.StatusNoContent)
	tenant.Do(http.MethodPost, "/listings/"+id+"/tag", tag, apptest.Key()).Must(t, http.StatusOK)
	e.App.D.Recorder.Flush(ctx)
	tenantID := userID(t, e, "tina@example.com")

	// PRIV-06: the withdrawn lead goes at the next purge; the active one stays.
	e.Periodic(app.PurgeArgs{})
	if n := count(`SELECT count(*) FROM engagement.leads WHERE tenant_id = $1 AND withdrawn_at IS NOT NULL`, tenantID); n != 0 {
		t.Fatalf("%d withdrawn leads kept", n)
	}
	if n := count(`SELECT count(*) FROM engagement.leads WHERE tenant_id = $1`, tenantID); n != 1 {
		t.Fatalf("active lead: %d rows", n)
	}

	// BR-15: a failed auto-renew charge; Razorpay retries and reports each.
	if _, err := e.App.D.Pool.Exec(ctx, `UPDATE billing.entitlements SET subscription_id = 'sub_RenewTest', auto_renew = true
		WHERE user_id = $1`, tenantID); err != nil {
		t.Fatal(err)
	}
	pending := func(eventID string) {
		t.Helper()
		body := map[string]any{"event": "subscription.pending", "created_at": e.Clock.Now().Unix(),
			"payload": map[string]any{"subscription": map[string]any{"entity": map[string]any{"id": "sub_RenewTest"}}}}
		if code := webhook(t, e, body, eventID, ""); code != http.StatusNoContent {
			t.Fatalf("subscription.pending: %d", code)
		}
		e.RunJobs()
	}
	pending("evt_pending_1")
	pending("evt_pending_2") // a second failed attempt the same day
	if n := mails("renewal payment failed"); n != 1 {
		t.Fatalf("%d renewal-failed emails on the first day, want 1", n)
	}
	e.Advance(25 * time.Hour)
	pending("evt_pending_3")
	if n := mails("renewal payment failed"); n != 2 {
		t.Fatalf("%d renewal-failed emails after the second day, want 2", n)
	}

	// SUP-01: a ticket resolved 6 days ago can be reopened; one resolved 8
	// days ago is closed, by the hourly job and on any reply before it runs.
	ticket := func(message string) string {
		t.Helper()
		r := tenant.Do(http.MethodPost, "/support/tickets", map[string]any{"category": "other", "message": message}, apptest.Key()).
			Must(t, http.StatusOK)
		return r.Body["id"].(string)
	}
	recent, old, unrun := ticket("Question one"), ticket("Question two"), ticket("Question three")
	resolve := func(id string, ago time.Duration) {
		t.Helper()
		if _, err := e.App.D.Pool.Exec(ctx, `UPDATE support.tickets SET status = 'resolved', resolved_at = $2 WHERE id = $1`,
			id, e.Clock.Now().Add(-ago)); err != nil {
			t.Fatal(err)
		}
	}
	resolve(recent, 6*24*time.Hour)
	resolve(unrun, 8*24*time.Hour)
	if r := tenant.Do(http.MethodPost, "/support/tickets/"+unrun+"/messages", map[string]any{"message": "Still broken"}, ""); r.Code() != "CONFLICT" {
		t.Fatalf("reply 8 days after resolution: %s", r.Raw)
	}
	resolve(old, 8*24*time.Hour)
	e.Periodic(app.HousekeepingArgs{})
	status := func(id string) string {
		var s string
		if err := e.App.D.Pool.QueryRow(ctx, `SELECT status FROM support.tickets WHERE id = $1`, id).Scan(&s); err != nil {
			t.Fatal(err)
		}
		return s
	}
	if status(old) != "closed" || status(recent) != "resolved" {
		t.Fatalf("after the job: old %s, recent %s", status(old), status(recent))
	}
	tenant.Do(http.MethodPost, "/support/tickets/"+recent+"/messages", map[string]any{"message": "One more thing"}, "").Must(t, http.StatusOK)
	if status(recent) != "open" {
		t.Fatalf("reopened within 7 days: %s", status(recent))
	}

	// MOD-03: manual go-live; a listing waits past 24 hours.
	staff(t, e, "owner@bricksmela.com", "Owner Account", true, nil)
	staff(t, e, "second@bricksmela.com", "Second Owner", true, nil)
	e.Set(settings.GoLiveMode, "manual")
	broker := signUp(t, e, "broker", "broker@example.com", "Bikash Roy")
	verifyWhatsApp(t, e, broker, "9831111111")
	buy(t, e, broker, "publisher7")
	waiting := publishManual(t, e, broker, "Bikash Roy")
	e.Periodic(app.HousekeepingArgs{})
	if n := mails("Moderation queue"); n != 0 {
		t.Fatalf("alerted before the red mark: %d", n)
	}
	e.Advance(23 * time.Hour)
	e.Periodic(app.HousekeepingArgs{})
	e.RunJobs("email")
	if n := mails("Moderation queue"); n != 2 {
		t.Fatalf("%d red-queue emails, want one to each Super Admin", n)
	}
	e.Advance(2 * time.Hour)
	e.Periodic(app.HousekeepingArgs{})
	e.RunJobs("email")
	if n := mails("Moderation queue"); n != 2 {
		t.Fatalf("the same listing alerted again: %d emails", n)
	}

	// PRIV-10: rejected, then 30 days later deleted and emptied 30 days after that.
	// Staff sessions last 8 hours (ADMIN-02): a moderator signs in now.
	mod := staff(t, e, "mod@bricksmela.com", "Mita Bose", false, map[string][]string{"moderation": {"view", "approve"}})
	mod.c.Do(http.MethodPost, "/moderation/queue/"+waiting+"/decision", map[string]any{"decision": "reject", "reasonCode": "saleOrRera",
		"message": "This is a resale."}, apptest.Key()).Must(t, http.StatusNoContent)
	listingStatus := func() (string, int, string) {
		var s, name string
		var size int
		if err := e.App.D.Pool.QueryRow(ctx, `SELECT status, length(content::text), name FROM listing.listings WHERE id = $1`, waiting).
			Scan(&s, &size, &name); err != nil {
			t.Fatal(err)
		}
		return s, size, name
	}
	e.Advance(29 * 24 * time.Hour)
	e.Periodic(listing.RetentionArgs{})
	if s, _, _ := listingStatus(); s != "rejected" {
		t.Fatalf("29 days after rejection: %s", s)
	}
	e.Advance(2 * 24 * time.Hour)
	e.Periodic(listing.RetentionArgs{})
	if s, size, name := listingStatus(); s != "deleted" || size < 100 || name == "" {
		t.Fatalf("31 days after rejection: %s (content %d bytes, name %q), want deleted, content kept for 30 more days", s, size, name)
	}
	if n := count(`SELECT count(*) FROM declaration.signatures WHERE listing_id = $1`, waiting); n == 0 {
		t.Fatal("the signed declaration (a legal record) was not kept")
	}
	e.Advance(31 * 24 * time.Hour)
	e.Periodic(listing.RetentionArgs{})
	if s, size, name := listingStatus(); s != "deleted" || size > 2 || name != "" {
		t.Fatalf("31 days after deletion: %s, content %d bytes, name %q", s, size, name)
	}
	if n := count(`SELECT count(*) FROM declaration.signatures WHERE listing_id = $1`, waiting); n == 0 {
		t.Fatal("the signed declaration was purged with the listing")
	}

	// PRIV-06 / PRIV-04: a year after the Tag and the views, all of it goes.
	if n := count(`SELECT count(*) FROM engagement.number_reveals WHERE tenant_id = $1`, tenantID); n != 1 {
		t.Fatalf("number reveals before a year: %d", n)
	}
	if n := count(`SELECT count(*) FROM analytics.daily_viewers WHERE listing_id = $1`, id); n == 0 {
		t.Fatal("no viewer records to purge")
	}
	e.Advance(366 * 24 * time.Hour)
	e.Periodic(app.PurgeArgs{})
	for _, q := range []string{
		`SELECT count(*) FROM engagement.leads WHERE tenant_id = $1`,
		`SELECT count(*) FROM engagement.number_reveals WHERE tenant_id = $1`,
	} {
		if n := count(q, tenantID); n != 0 {
			t.Fatalf("%d rows a year later: %s", n, q)
		}
	}
	if n := count(`SELECT count(*) FROM analytics.daily_viewers WHERE listing_id = $1`, id); n != 0 {
		t.Fatalf("%d viewer records a year later", n)
	}
	// Counts without any person stay for the owner's analytics.
	if n := count(`SELECT count(*) FROM analytics.daily_stats WHERE listing_id = $1`, id); n == 0 {
		t.Fatal("anonymous daily counts were deleted")
	}
}
