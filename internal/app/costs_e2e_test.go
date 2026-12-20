package app_test

import (
	"context"
	"net/http"
	"testing"

	"bricksmela/backend/internal/apptest"
)

// TestMonthlyCostDashboard covers COST-01: provider usage counted where it
// is sent, photo storage, payments by provider, and costs entered by staff.
func TestMonthlyCostDashboard(t *testing.T) {
	e := apptest.New(t)
	seedPlace(t, e)
	owner := signUp(t, e, "owner", "owner@example.com", "Sunil Ghosh") // one email code
	publishListing(t, e, owner, "Sunil Ghosh")                         // a WhatsApp code, a payment, a photo
	e.RunJobs()
	e.App.D.Recorder.Flush(context.Background())

	finance := staff(t, e, "finance@bricksmela.com", "Finance", false, map[string][]string{
		"dashboard": {"view"}, "settings": {"view", "edit"}})
	viewer := staff(t, e, "viewer@bricksmela.com", "Viewer", false, map[string][]string{"dashboard": {"view"}})

	month := e.Clock.Now().Format("2006-01")
	d := viewer.c.Do(http.MethodGet, "/costs?month="+month, nil, "").Must(t, http.StatusOK)
	usage := d.Body["usage"].(map[string]any)
	if usage["email"].(float64) < 1 || usage["whatsappOtp"].(float64) != 1 || usage["smsOtp"].(float64) != 0 {
		t.Fatalf("usage: %v", usage)
	}
	storage := d.Body["storage"].(map[string]any)
	if storage["photos"].(float64) != 1 || storage["privateBytes"].(float64) <= 0 || storage["publicBytes"].(float64) <= 0 {
		t.Fatalf("storage: %v", storage)
	}
	pay := d.Body["payments"].(map[string]any)
	if len(pay) != 1 {
		t.Fatalf("payments: %v", pay)
	}
	for _, p := range pay {
		if p.(map[string]any)["count"].(float64) != 1 || p.(map[string]any)["amountPaise"].(float64) <= 0 {
			t.Fatalf("payments: %v", pay)
		}
	}
	// Every cost line is listed, Cashfree fees included, with nothing entered.
	if d.Body["totalPaise"].(float64) != 0 || len(d.Body["items"].([]any)) != 11 {
		t.Fatalf("nothing entered yet: %s", d.Raw)
	}

	// Entering costs needs the settings permission.
	if r := viewer.c.Do(http.MethodPut, "/costs/"+month+"/vps", map[string]any{"amountPaise": 150000}, ""); r.Status != http.StatusForbidden {
		t.Fatalf("viewer entered a cost: %s", r.Raw)
	}
	finance.c.Do(http.MethodPut, "/costs/"+month+"/vps", map[string]any{"amountPaise": 150000, "note": "Invoice 4411"}, "").Must(t, http.StatusOK)
	saved := finance.c.Do(http.MethodPut, "/costs/"+month+"/zeptomail", map[string]any{"amountPaise": 25000}, "").Must(t, http.StatusOK)
	if saved.Body["totalPaise"].(float64) != 175000 {
		t.Fatalf("total: %s", saved.Raw)
	}
	for _, bad := range []struct {
		path string
		body map[string]any
		want int
	}{
		{"/costs/" + month + "/coffee", map[string]any{"amountPaise": 1}, http.StatusNotFound},
		{"/costs/" + month + "/vps", map[string]any{"amountPaise": -5}, http.StatusUnprocessableEntity},
		{"/costs/26-11/vps", map[string]any{"amountPaise": 5}, http.StatusUnprocessableEntity},
	} {
		if r := finance.c.Do(http.MethodPut, bad.path, bad.body, ""); r.Status != bad.want {
			t.Errorf("%s: %d %s", bad.path, r.Status, r.Raw)
		}
	}
	// Clearing a line removes it from the total; the change is audited.
	cleared := finance.c.Do(http.MethodPut, "/costs/"+month+"/zeptomail", map[string]any{"amountPaise": nil}, "").Must(t, http.StatusOK)
	if cleared.Body["totalPaise"].(float64) != 150000 {
		t.Fatalf("after clearing: %s", cleared.Raw)
	}
	var audits int
	if err := e.App.D.Pool.QueryRow(context.Background(), `SELECT count(*) FROM admin.audit_log WHERE action = 'cost.save'`).Scan(&audits); err != nil {
		t.Fatal(err)
	}
	if audits != 3 {
		t.Fatalf("audit entries: %d", audits)
	}
}
