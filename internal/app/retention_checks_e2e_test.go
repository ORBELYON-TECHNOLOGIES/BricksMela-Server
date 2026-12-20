package app_test

import (
	"context"
	"errors"
	"net/http"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgconn"

	"bricksmela/backend/internal/app"
	"bricksmela/backend/internal/apptest"
	"bricksmela/backend/internal/platform/ids"
)

// The daily purge removes sessions that ended more than 30 days ago, with
// their refresh tokens and the device's push token, and the refresh tokens a
// live session used more than 30 days ago; staff sessions go after 90 days.
// A session still in use is untouched and keeps working.
func TestEndedSessionsArePurged(t *testing.T) {
	e := apptest.New(t)
	ctx := context.Background()
	day := 24 * time.Hour
	count := func(query string, args ...any) int {
		t.Helper()
		var n int
		if err := e.App.D.Pool.QueryRow(ctx, query, args...).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}
	userID := func(email string) string {
		t.Helper()
		var id string
		if err := e.App.D.Pool.QueryRow(ctx, `SELECT id::text FROM identity.users WHERE email = $1`, email).Scan(&id); err != nil {
			t.Fatal(err)
		}
		return id
	}
	refresh := func(c *apptest.Client) {
		t.Helper()
		r := c.Do(http.MethodPost, "/auth/refresh", map[string]string{"refreshToken": c.Refresh}, "").Must(t, http.StatusOK)
		c.Access, c.Refresh = r.Body["accessToken"].(string), r.Body["refreshToken"].(string)
	}
	const sessions = `SELECT count(*) FROM identity.sessions WHERE user_id = $1`
	const devices = `SELECT count(*) FROM profile.devices WHERE user_id = $1`
	const tokens = `SELECT count(*) FROM identity.refresh_tokens t JOIN identity.sessions s ON s.id = t.session_id WHERE s.user_id = $1`

	// Day 0: three people sign in on a phone. One never comes back, one
	// signs out, one keeps using the app.
	gone := signUp(t, e, "tenant", "gone@example.com", "Gita Rao")
	out := signUp(t, e, "tenant", "out@example.com", "Omar Khan")
	stay := signUp(t, e, "owner", "stay@example.com", "Sunil Ghosh")
	for _, c := range []*apptest.Client{gone, out, stay} {
		c.Do(http.MethodPost, "/me/devices", map[string]any{"pushToken": "push-token-" + ids.New(), "platform": "android"}, "").
			Must(t, http.StatusNoContent)
	}
	out.Do(http.MethodPost, "/auth/logout", nil, "").Must(t, http.StatusNoContent)
	firstToken := stay.Refresh
	refresh(stay) // day 0
	_ = staff(t, e, "staff@example.com", "Staff One", true, nil)
	if n := count(`SELECT count(*) FROM admin.staff_sessions`); n != 1 {
		t.Fatalf("%d staff sessions, want 1", n)
	}
	e.Advance(20 * day)
	refresh(stay) // day 20
	e.Advance(20 * day)
	refresh(stay) // day 40: the session now lasts until day 70

	// Day 40: the session signed out on day 0 ended 40 days ago and goes;
	// the one that expired on day 30 ended 10 days ago and is still kept.
	e.Periodic(app.PurgeArgs{})
	if n := count(sessions, userID("out@example.com")); n != 0 {
		t.Fatalf("day 40: the signed-out session is still there (%d)", n)
	}
	for _, email := range []string{"gone@example.com", "stay@example.com"} {
		if n := count(sessions, userID(email)); n != 1 {
			t.Fatalf("day 40: %s has %d sessions, want 1", email, n)
		}
	}

	e.Advance(22 * day) // day 62
	e.Periodic(app.PurgeArgs{})
	for _, email := range []string{"gone@example.com", "out@example.com"} {
		id := userID(email)
		if s, d, k := count(sessions, id), count(devices, id), count(tokens, id); s != 0 || d != 0 || k != 0 {
			t.Fatalf("day 62: %s still has %d sessions, %d devices, %d refresh tokens", email, s, d, k)
		}
	}
	id := userID("stay@example.com")
	if s, d := count(sessions, id), count(devices, id); s != 1 || d != 1 {
		t.Fatalf("day 62: the session in use has %d sessions, %d devices, want 1 and 1", s, d)
	}
	// Used on day 0 and day 20: gone. Used on day 40, and the unused one: kept.
	if k := count(tokens, id); k != 2 {
		t.Fatalf("day 62: the session in use keeps %d refresh tokens, want 2", k)
	}
	// It still works, and a token old enough to be forgotten is simply
	// refused: it does not sign the device out.
	refresh(stay)
	stay.Do(http.MethodPost, "/auth/refresh", map[string]string{"refreshToken": firstToken}, "").Must(t, http.StatusUnauthorized)
	refresh(stay)
	stay.Do(http.MethodGet, "/me", nil, "").Must(t, http.StatusOK)

	// Staff sessions (8 hours long) are kept 90 days after they end.
	if n := count(`SELECT count(*) FROM admin.staff_sessions`); n != 1 {
		t.Fatalf("day 62: %d staff sessions, want 1 (kept 90 days)", n)
	}
	e.Advance(30 * day) // day 92
	e.Periodic(app.PurgeArgs{})
	if n := count(`SELECT count(*) FROM admin.staff_sessions`); n != 0 {
		t.Fatalf("day 92: %d staff sessions, want 0", n)
	}
}

// Migration 00019: the database refuses a status the code does not know, in
// every column the migration covers, on rows the API really made.
func TestStatusColumnsRefuseUnknownValues(t *testing.T) {
	e := apptest.New(t)
	ctx := context.Background()
	seedPlace(t, e)
	owner := signUp(t, e, "owner", "owner@example.com", "Sunil Ghosh")
	listing := publishListing(t, e, owner, "Sunil Ghosh")
	tenant := signUp(t, e, "tenant", "tara@example.com", "Tara Sen")
	buy(t, e, tenant, "tenant7")
	verifyWhatsApp(t, e, tenant, "9000000001")
	tenant.Do(http.MethodPost, "/listings/"+listing+"/tag", map[string]any{"shareCall": true, "shareWhatsApp": false, "consent": true},
		apptest.Key()).Must(t, http.StatusOK)
	tenant.Do(http.MethodPost, "/support/tickets", map[string]any{"category": "payment", "message": "I was charged twice."},
		apptest.Key()).Must(t, http.StatusOK)

	for _, c := range []struct{ constraint, statement string }{
		{"orders_state_check", `UPDATE billing.orders SET state = 'bogus'`},
		{"orders_audience_check", `UPDATE billing.orders SET audience = 'bogus'`},
		{"order_events_state_check", `UPDATE billing.order_events SET state = 'bogus'`},
		{"payments_status_check", `UPDATE billing.payments SET status = 'bogus'`},
		{"ledger_kind_check", `INSERT INTO billing.ledger (order_id, kind, amount_paise, reference, at)
			VALUES ('01936b2f-0000-7000-8000-00000000aaaa', 'bogus', 1, 'x', now())`},
		{"leads_status_check", `UPDATE engagement.leads SET status = 'bogus'`},
		{"lead_events_status_check", `UPDATE engagement.lead_events SET status = 'bogus'`},
		{"listings_status_check", `UPDATE listing.listings SET status = 'bogus'`},
		{"listings_previous_status_check", `UPDATE listing.listings SET previous_status = 'bogus'`},
		{"history_to_status_check", `UPDATE listing.history SET to_status = 'bogus'`},
		{"history_from_status_check", `UPDATE listing.history SET from_status = 'bogus'`},
		{"tickets_status_check", `UPDATE support.tickets SET status = 'bogus'`},
		{"decisions_decision_check", `UPDATE moderation.decisions SET decision = 'bogus'`},
		{"challenges_kind_check", `INSERT INTO admin.challenges (token_hash, staff_id, kind, expires_at)
			VALUES ('\x01', '01936b2f-0000-7000-8000-00000000aaaa', 'bogus', now())`},
		{"signatures_role_check", `INSERT INTO declaration.signatures (id, listing_id, publisher_id, role, version, typed_name,
				signature_key, email, phone_masked, ip, device, signed_at, sha256)
			VALUES ('01936b2f-0000-7000-8000-00000000aaaa', '01936b2f-0000-7000-8000-00000000aaab',
				'01936b2f-0000-7000-8000-00000000aaac', 'bogus', 1, 'x', 'x', 'x', 'x', 'x', 'x', now(), 'x')`},
	} {
		_, err := e.App.D.Pool.Exec(ctx, c.statement)
		var pg *pgconn.PgError
		if !errors.As(err, &pg) || pg.Code != "23514" || pg.ConstraintName != c.constraint {
			t.Errorf("%s: want it refused by %s, got %v", c.statement, c.constraint, err)
		}
	}
	// Nothing was changed by the refused statements.
	var status string
	if err := e.App.D.Pool.QueryRow(ctx, `SELECT status FROM listing.listings WHERE id = $1`, listing).Scan(&status); err != nil || status != "live" {
		t.Fatalf("listing status %q, %v", status, err)
	}
}
