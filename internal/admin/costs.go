package admin

import (
	"context"
	"errors"
	"net/http"
	"slices"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/jackc/pgx/v5"

	"bricksmela/backend/internal/analytics"
	"bricksmela/backend/internal/platform/apperr"
	"bricksmela/backend/internal/platform/httpx"
	"bricksmela/backend/internal/platform/ist"
	"bricksmela/backend/internal/platform/text"
)

// Monthly cost dashboard (COST-01): what each provider cost, entered by a
// Super Admin from its invoice, next to what the system measured using it.
// Nothing is estimated: a cost not entered shows as not entered.

// CostItems are the cost lines of COST-01.
var CostItems = []string{"vps", "r2", "zeptomail", "firebase", "metaWhatsapp", "razorpayFees", "cashfreeFees", "googleFees", "msg91", "setu", "other"}

// CostLine is one entered cost.
type CostLine struct {
	Item        string     `json:"item"`
	AmountPaise *int64     `json:"amountPaise"`
	Note        string     `json:"note"`
	UpdatedAt   *time.Time `json:"updatedAt"`
}

// CostMonth is the dashboard for one IST month.
type CostMonth struct {
	Month              string           `json:"month"` // 2026-11
	Items              []CostLine       `json:"items"`
	TotalPaise         int64            `json:"totalPaise"`
	PreviousTotalPaise int64            `json:"previousTotalPaise"`
	Usage              map[string]int64 `json:"usage"`
	Storage            struct {
		Photos       int64 `json:"photos"`
		PrivateBytes int64 `json:"privateBytes"` // main photos and thumbnails (R2 private bucket)
		PublicBytes  int64 `json:"publicBytes"`  // covers and their thumbnails (CDN bucket)
	} `json:"storage"`
	// Successful payments by provider (paise and count): the base of the
	// payment gateway and Google fees.
	Payments map[string]PaymentTotal `json:"payments"`
}

// PaymentTotal is the amount and the number of successful payments.
type PaymentTotal struct {
	AmountPaise int64 `json:"amountPaise"`
	Count       int64 `json:"count"`
}

func parseMonth(v string, now time.Time) (time.Time, error) {
	if v == "" {
		d := ist.Date(now)
		return time.Date(d.Year(), d.Month(), 1, 0, 0, 0, 0, d.Location()), nil
	}
	t, err := time.ParseInLocation("2006-01", v, ist.Zone)
	if err != nil || t.Year() < 2026 || t.Year() > 2100 {
		return time.Time{}, apperr.Field("month", "Use YYYY-MM.")
	}
	return t, nil
}

// Costs builds one month's dashboard.
func (h *Handlers) Costs(ctx context.Context, month time.Time) (*CostMonth, error) {
	next := month.AddDate(0, 1, 0)
	out := &CostMonth{Month: month.Format("2006-01"), Items: []CostLine{}, Usage: map[string]int64{},
		Payments: map[string]PaymentTotal{}}
	entered := map[string]CostLine{}
	rows, err := h.d.Pool.Query(ctx, `SELECT item, amount_paise, note, updated_at FROM admin.monthly_costs WHERE month = $1`, month)
	if err != nil {
		return nil, err
	}
	for rows.Next() {
		var c CostLine
		var amount int64
		var at time.Time
		if err := rows.Scan(&c.Item, &amount, &c.Note, &at); err != nil {
			rows.Close()
			return nil, err
		}
		c.AmountPaise, c.UpdatedAt = &amount, &at
		entered[c.Item] = c
		out.TotalPaise += amount
	}
	rows.Close()
	for _, item := range CostItems {
		c, ok := entered[item]
		if !ok {
			c = CostLine{Item: item}
		}
		out.Items = append(out.Items, c)
	}
	if err := h.d.Pool.QueryRow(ctx, `SELECT coalesce(sum(amount_paise), 0) FROM admin.monthly_costs WHERE month = $1`,
		month.AddDate(0, -1, 0)).Scan(&out.PreviousTotalPaise); err != nil {
		return nil, err
	}
	for _, item := range analytics.UsageItems {
		out.Usage[item] = 0
	}
	rows, err = h.d.Pool.Query(ctx, `SELECT item, sum(count) FROM analytics.provider_usage WHERE day >= $1 AND day < $2 GROUP BY item`,
		month, next)
	if err != nil {
		return nil, err
	}
	for rows.Next() {
		var item string
		var n int64
		if err := rows.Scan(&item, &n); err != nil {
			rows.Close()
			return nil, err
		}
		out.Usage[item] = n
	}
	rows.Close()
	// Storage now (R2 keeps only processed photos, their thumbnails and the
	// public copies of Live covers).
	if err := h.d.Pool.QueryRow(ctx, `SELECT count(*), coalesce(sum(p.bytes + p.thumb_bytes), 0),
			coalesce(sum(p.bytes + p.thumb_bytes) FILTER (WHERE l.public_cover_key LIKE '%' || p.id::text || '.webp'), 0)
		FROM media.photos p JOIN listing.listings l ON l.id = p.listing_id WHERE p.state = 'ready'`).
		Scan(&out.Storage.Photos, &out.Storage.PrivateBytes, &out.Storage.PublicBytes); err != nil {
		return nil, err
	}
	rows, err = h.d.Pool.Query(ctx, `SELECT provider, sum(amount_paise), count(*) FROM billing.payments
		WHERE status = 'success' AND created_at >= $1 AND created_at < $2 GROUP BY provider`, month, next)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var provider string
		var t PaymentTotal
		if err := rows.Scan(&provider, &t.AmountPaise, &t.Count); err != nil {
			return nil, err
		}
		out.Payments[provider] = t
	}
	return out, rows.Err()
}

func (h *Handlers) handleCosts(w http.ResponseWriter, r *http.Request) error {
	if _, err := h.require(r.Context(), "dashboard", "view"); err != nil {
		return err
	}
	month, err := parseMonth(r.URL.Query().Get("month"), h.d.Now())
	if err != nil {
		return err
	}
	out, err := h.Costs(r.Context(), month)
	if err != nil {
		return err
	}
	return httpx.OK(w, out)
}

// handleSaveCost enters (or clears, with a null amount) one month's cost of
// one item. Only staff who may edit settings enter costs; every change is
// audited.
func (h *Handlers) handleSaveCost(w http.ResponseWriter, r *http.Request) error {
	var in struct {
		AmountPaise *int64 `json:"amountPaise"`
		Note        string `json:"note"`
	}
	if err := httpx.Decode(r, &in, 0); err != nil {
		return err
	}
	month, err := parseMonth(chi.URLParam(r, "month"), h.d.Now())
	if err != nil {
		return err
	}
	item := chi.URLParam(r, "item")
	if !slices.Contains(CostItems, item) {
		return apperr.New(apperr.NotFound)
	}
	if in.AmountPaise != nil && (*in.AmountPaise < 0 || *in.AmountPaise > 1e12) {
		return apperr.Field("amountPaise", "Enter an amount from 0.")
	}
	note := text.Clean(in.Note)
	if text.Len(note) > 200 {
		return apperr.Field("note", "At most 200 characters.")
	}
	target := "cost:" + month.Format("2006-01") + ":" + item
	err = h.write(r.Context(), "settings", "edit", func(tx pgx.Tx, st *Staff) error {
		var before *int64
		err := tx.QueryRow(ctx(r), `SELECT amount_paise FROM admin.monthly_costs WHERE month = $1 AND item = $2`, month, item).Scan(&before)
		if err != nil && !errors.Is(err, pgx.ErrNoRows) {
			return err
		}
		if in.AmountPaise == nil {
			_, err = tx.Exec(ctx(r), `DELETE FROM admin.monthly_costs WHERE month = $1 AND item = $2`, month, item)
		} else {
			_, err = tx.Exec(ctx(r), `INSERT INTO admin.monthly_costs (month, item, amount_paise, note, updated_by, updated_at)
				VALUES ($1, $2, $3, $4, $5, $6) ON CONFLICT (month, item) DO UPDATE SET amount_paise = excluded.amount_paise,
					note = excluded.note, updated_by = excluded.updated_by, updated_at = excluded.updated_at`,
				month, item, *in.AmountPaise, note, st.ID, h.d.Now())
		}
		if err != nil {
			return err
		}
		return Audit(ctx(r), tx, h.d.Now(), st.ID, "cost.save", target, "", before, in.AmountPaise)
	})
	if err != nil {
		return err
	}
	out, err := h.Costs(r.Context(), month)
	if err != nil {
		return err
	}
	return httpx.OK(w, out)
}

func ctx(r *http.Request) context.Context { return r.Context() }
