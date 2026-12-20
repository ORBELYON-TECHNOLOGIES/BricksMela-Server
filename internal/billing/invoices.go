package billing

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/go-pdf/fpdf"
	"github.com/jackc/pgx/v5"

	"bricksmela/backend/internal/platform/apperr"
	"bricksmela/backend/internal/platform/auth"
	"bricksmela/backend/internal/platform/ist"
	"bricksmela/backend/internal/platform/settings"
)

// Invoice is a tax invoice or credit note (bm_api invoiceFromJson).
type Invoice struct {
	Number        string    `json:"number"`
	IssuedAt      time.Time `json:"issuedAt"`
	Description   string    `json:"description"`
	BuyerName     string    `json:"buyerName"`
	BuyerGSTIN    *string   `json:"buyerGstin"`
	PlaceOfSupply string    `json:"placeOfSupply"`
	SACCode       string    `json:"sacCode"`
	TaxablePaise  int64     `json:"taxablePaise"`
	CGSTPaise     int64     `json:"cgstPaise"`
	SGSTPaise     int64     `json:"sgstPaise"`
	IGSTPaise     int64     `json:"igstPaise"`
	IsCreditNote  bool      `json:"isCreditNote"`

	sellerGSTIN string
	totalPaise  int64
	refersTo    *string
	pdfKey      *string
}

func planDescription(audience string, days int) string {
	switch audience {
	case "tenant":
		return fmt.Sprintf("BricksMela tenant plan - %d days", days)
	case "publisher":
		return fmt.Sprintf("BricksMela publisher plan - %d days", days)
	}
	return fmt.Sprintf("BricksMela Boost - %d days", days)
}

// GST state codes by state name (for the place of supply).
var stateCodes = map[string]string{
	"jammu and kashmir": "01", "himachal pradesh": "02", "punjab": "03", "chandigarh": "04", "uttarakhand": "05",
	"haryana": "06", "delhi": "07", "rajasthan": "08", "uttar pradesh": "09", "bihar": "10", "sikkim": "11",
	"arunachal pradesh": "12", "nagaland": "13", "manipur": "14", "mizoram": "15", "tripura": "16", "meghalaya": "17",
	"assam": "18", "west bengal": "19", "jharkhand": "20", "odisha": "21", "chhattisgarh": "22", "madhya pradesh": "23",
	"gujarat": "24", "dadra and nagar haveli and daman and diu": "26", "maharashtra": "27", "karnataka": "29", "goa": "30",
	"lakshadweep": "31", "kerala": "32", "tamil nadu": "33", "puducherry": "34", "andaman and nicobar islands": "35",
	"telangana": "36", "andhra pradesh": "37", "ladakh": "38",
}

// issueInvoice issues the next number of its series (invoices and credit
// notes are numbered separately) for the financial year, with no gaps (the
// counter row is locked in this transaction), and records CGST + SGST in the
// registered state or IGST elsewhere (section 4.5).
func (s *Service) issueInvoice(ctx context.Context, tx pgx.Tx, o *Order, creditNote bool, refersTo string) error {
	st := s.d.S()
	now := s.d.Now()
	fy := ist.FinancialYear(now)
	series := "invoice"
	if creditNote {
		series = "creditNote"
	}
	var n int
	err := tx.QueryRow(ctx, `INSERT INTO billing.invoice_counters (financial_year, series, last_number) VALUES ($1, $2, 1)
		ON CONFLICT (financial_year, series) DO UPDATE SET last_number = billing.invoice_counters.last_number + 1
		RETURNING last_number`, fy, series).Scan(&n)
	if err != nil {
		return err
	}
	prefix := st.String(settings.InvoicePrefix)
	number := fmt.Sprintf("%s/%s/%06d", prefix, fy, n)
	if creditNote {
		number = fmt.Sprintf("%s-CN/%s/%06d", prefix, fy, n)
	}
	var name string
	var gstin, pincode *string
	if err := tx.QueryRow(ctx, `SELECT u.full_name, o.buyer_gstin, o.billing_pincode FROM billing.orders o
		JOIN identity.users u ON u.id = o.user_id WHERE o.id = $1`, o.ID).Scan(&name, &gstin, &pincode); err != nil {
		return err
	}
	// Buyer state: from the GSTIN if given, otherwise the billing PIN code.
	buyerCode, place := "", ""
	if gstin != nil && len(*gstin) >= 2 {
		buyerCode = (*gstin)[:2]
		for st, code := range stateCodes {
			if code == buyerCode {
				place = titleCase(st)
			}
		}
	} else if pincode != nil {
		var state string
		if err := tx.QueryRow(ctx, `SELECT state FROM catalog.pincodes WHERE pincode = $1 LIMIT 1`, *pincode).Scan(&state); err == nil {
			place, buyerCode = state, stateCodes[strings.ToLower(state)]
		}
	}
	sellerCode := st.String(settings.GSTStateCode)
	if place == "" {
		place = st.String(settings.GSTState)
		buyerCode = sellerCode
	}
	same := buyerCode != "" && buyerCode == sellerCode
	taxable := o.Breakdown.BasePaise - o.Breakdown.DiscountPaise
	gst := o.Breakdown.GSTPaise
	cgst, sgst, igst := Split(gst, same)
	desc := planDescription(o.audience, o.Plan.Days+o.Breakdown.ExtraDays)
	if creditNote {
		desc = "Credit note for " + refersTo + ": " + desc
	}
	var ref *string
	if refersTo != "" {
		ref = &refersTo
	}
	_, err = tx.Exec(ctx, `INSERT INTO billing.invoices (number, order_id, user_id, is_credit_note, refers_to, description, buyer_name,
			buyer_gstin, place_of_supply, sac_code, seller_gstin, taxable_paise, cgst_paise, sgst_paise, igst_paise, total_paise, issued_at)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, $13, $14, $15, $16, $17)`,
		number, o.ID, o.userID, creditNote, ref, desc, name, gstin, place, st.String(settings.GSTSACCode), st.String(settings.GSTIN),
		taxable, cgst, sgst, igst, taxable+gst, now)
	if err != nil {
		return err
	}
	return s.queueInvoiceDelivery(ctx, tx, number)
}

func titleCase(s string) string {
	words := strings.Fields(s)
	for i, w := range words {
		if w == "and" {
			continue
		}
		words[i] = strings.ToUpper(w[:1]) + w[1:]
	}
	return strings.Join(words, " ")
}

const invoiceSelect = `SELECT number, issued_at, description, buyer_name, buyer_gstin, place_of_supply, sac_code, taxable_paise,
	cgst_paise, sgst_paise, igst_paise, is_credit_note, seller_gstin, total_paise, refers_to, pdf_key FROM billing.invoices`

func scanInvoice(row pgx.Row) (*Invoice, error) {
	inv := &Invoice{}
	err := row.Scan(&inv.Number, &inv.IssuedAt, &inv.Description, &inv.BuyerName, &inv.BuyerGSTIN, &inv.PlaceOfSupply, &inv.SACCode,
		&inv.TaxablePaise, &inv.CGSTPaise, &inv.SGSTPaise, &inv.IGSTPaise, &inv.IsCreditNote, &inv.sellerGSTIN, &inv.totalPaise,
		&inv.refersTo, &inv.pdfKey)
	return inv, err
}

// Invoices lists the user's invoices and credit notes.
func (s *Service) Invoices(ctx context.Context, p auth.Principal) ([]*Invoice, error) {
	rows, err := s.d.Pool.Query(ctx, invoiceSelect+` WHERE user_id = $1 ORDER BY issued_at DESC LIMIT 500`, p.UserID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []*Invoice{}
	for rows.Next() {
		inv, err := scanInvoice(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, inv)
	}
	return out, rows.Err()
}

// InvoicePDF returns a 10-minute link to the invoice PDF, making it once.
func (s *Service) InvoicePDF(ctx context.Context, userID, number string) (string, error) {
	inv, err := scanInvoice(s.d.Pool.QueryRow(ctx, invoiceSelect+` WHERE number = $1 AND user_id = $2`, number, userID))
	if errors.Is(err, pgx.ErrNoRows) {
		return "", apperr.New(apperr.NotFound)
	}
	if err != nil {
		return "", err
	}
	key := ""
	if inv.pdfKey != nil {
		key = *inv.pdfKey
	} else if key, _, err = s.storeInvoicePDF(ctx, inv); err != nil {
		return "", err
	}
	return s.d.Objects.PresignGet(s.d.Cfg.R2PrivateBucket, key, s.d.Cfg.PhotoURLTTL)
}

// storeInvoicePDF makes the invoice's PDF and keeps it in private storage.
func (s *Service) storeInvoicePDF(ctx context.Context, inv *Invoice) (string, []byte, error) {
	pdf, err := s.renderInvoice(inv)
	if err != nil {
		return "", nil, err
	}
	key := "invoices/" + strings.NewReplacer("/", "-").Replace(inv.Number) + ".pdf"
	if err := s.d.Objects.Put(ctx, s.d.Cfg.R2PrivateBucket, key, "application/pdf", pdf); err != nil {
		return "", nil, err
	}
	if _, err := s.d.Pool.Exec(ctx, `UPDATE billing.invoices SET pdf_key = $2 WHERE number = $1`, inv.Number, key); err != nil {
		return "", nil, err
	}
	inv.pdfKey = &key
	return key, pdf, nil
}

func rupees(paise int64) string {
	sign := ""
	if paise < 0 {
		sign, paise = "-", -paise
	}
	return fmt.Sprintf("%sRs. %d.%02d", sign, paise/100, paise%100)
}

func (s *Service) renderInvoice(inv *Invoice) ([]byte, error) {
	st := s.d.S()
	title := "TAX INVOICE"
	if inv.IsCreditNote {
		title = "CREDIT NOTE"
	}
	pdf := fpdf.New("P", "mm", "A4", "")
	pdf.SetTitle(title+" "+inv.Number, false)
	pdf.AddPage()
	pdf.SetFont("Helvetica", "B", 16)
	pdf.Cell(0, 10, title)
	pdf.Ln(12)
	pdf.SetFont("Helvetica", "", 10)
	line := func(k, v string) {
		pdf.CellFormat(55, 7, k, "", 0, "", false, 0, "")
		pdf.CellFormat(0, 7, v, "", 1, "", false, 0, "")
	}
	line("Seller", st.String(settings.GSTLegalName))
	line("Seller GSTIN", orDash(inv.sellerGSTIN))
	line(title+" number", inv.Number)
	if inv.refersTo != nil {
		line("Against invoice", *inv.refersTo)
	}
	line("Date", inv.IssuedAt.In(ist.Zone).Format("02 Jan 2006"))
	line("Buyer", inv.BuyerName)
	if inv.BuyerGSTIN != nil {
		line("Buyer GSTIN", *inv.BuyerGSTIN)
	}
	line("Place of supply", orDash(inv.PlaceOfSupply))
	line("SAC", orDash(inv.SACCode))
	pdf.Ln(4)
	pdf.SetFont("Helvetica", "B", 10)
	pdf.CellFormat(120, 8, "Description", "1", 0, "", false, 0, "")
	pdf.CellFormat(0, 8, "Amount", "1", 1, "R", false, 0, "")
	pdf.SetFont("Helvetica", "", 10)
	row := func(k string, v int64) {
		pdf.CellFormat(120, 8, k, "1", 0, "", false, 0, "")
		pdf.CellFormat(0, 8, rupees(v), "1", 1, "R", false, 0, "")
	}
	row(inv.Description+" (taxable value)", inv.TaxablePaise)
	if inv.IGSTPaise > 0 {
		row("IGST", inv.IGSTPaise)
	} else {
		row("CGST", inv.CGSTPaise)
		row("SGST", inv.SGSTPaise)
	}
	pdf.SetFont("Helvetica", "B", 10)
	row("Total", inv.totalPaise)
	pdf.Ln(8)
	pdf.SetFont("Helvetica", "", 8)
	pdf.MultiCell(0, 5, "This is a computer-generated document. BricksMela - Powered by ORBELYON TECHNOLOGIES.", "", "", false)
	var buf bytes.Buffer
	if err := pdf.Output(&buf); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

func orDash(s string) string {
	if s == "" {
		return "-"
	}
	return s
}
