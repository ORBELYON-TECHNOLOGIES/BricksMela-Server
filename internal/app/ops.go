package app

import (
	"bufio"
	"context"
	"encoding/csv"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"
	"unicode"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"bricksmela/backend/internal/admin"
	"bricksmela/backend/internal/platform/config"
	"bricksmela/backend/internal/platform/db"
	"bricksmela/backend/internal/platform/kv"
	"bricksmela/backend/internal/platform/text"
	"bricksmela/backend/internal/providers/messaging"
)

// CreateSuperAdmin creates one of the two Super Admin accounts (section 3.4)
// and prints its temporary password and TOTP key once, for the owner to put
// in an authenticator app and seal offline.
func CreateSuperAdmin(ctx context.Context, cfg *config.Config, pool *pgxpool.Pool, email, name string, _ io.Reader, out io.Writer) error {
	store, err := kv.Open(ctx, cfg.RedisURL)
	if err != nil {
		return err
	}
	defer store.Close()
	d, err := Deps(ctx, cfg, pool, store, time.Now)
	if err != nil {
		return err
	}
	var password, secret string
	err = db.Tx(ctx, pool, func(tx pgx.Tx) error {
		var e error
		password, secret, _, e = admin.CreateStaff(ctx, d, tx, email, name, true, nil)
		return e
	})
	if err != nil {
		return err
	}
	fmt.Fprintf(out, "Super Admin created for %s.\n", strings.ToLower(strings.TrimSpace(email)))
	fmt.Fprintf(out, "Temporary password: %s\n", password)
	fmt.Fprintf(out, "Authenticator key:  %s\n", secret)
	fmt.Fprintf(out, "otpauth://totp/BricksMela:%s?secret=%s&issuer=BricksMela\n", strings.TrimSpace(email), secret)
	fmt.Fprintln(out, "Shown once. Add the key to an authenticator app now and keep both values sealed offline.")
	return nil
}

// SendTestEmail sends one email through the mail provider with the stored
// token and sender, the way the API sends a sign-in code, so the provider's
// account, host, token and sender are proved before the first release. It
// prints where the email went and never the token.
func SendTestEmail(ctx context.Context, m config.MailSettings, to string, out io.Writer) error {
	address, ok := text.Email(to)
	if !ok {
		return fmt.Errorf("%q is not an email address", to)
	}
	mail := &messaging.ZeptoMail{Token: m.Token, From: m.From, FromName: m.FromName, Endpoint: m.APIURL}
	body := "This is a test email from the BricksMela server.\n\nIt was sent with the token and the sender address stored on the server. Nothing needs to be done."
	err := mail.Send(ctx, messaging.Email{To: address, Subject: "BricksMela test email", Text: body,
		HTML: "<p>" + strings.ReplaceAll(body, "\n\n", "</p><p>") + "</p>"})
	switch {
	case errors.Is(err, messaging.ErrNotConfigured):
		return errors.New("the token or the sender address is empty")
	case errors.Is(err, messaging.ErrInvalidRecipient):
		return fmt.Errorf("the provider refused the address %s", address)
	case err != nil:
		return err
	}
	fmt.Fprintf(out, "The provider accepted the email: from %s to %s.\n", m.From, address)
	fmt.Fprintln(out, "Look for it in the inbox, and in the spam folder if it is not there within a minute.")
	return nil
}

// ImportPincodes loads the India Post All India PIN code directory (Open
// Government Data Licence - India) from its CSV. Columns are found by name,
// so the file's column order does not matter. The file replaces the
// directory in one transaction: offices are updated, added, and removed when
// they are no longer listed; a failed import changes nothing. A file with
// fewer than half the current offices is refused unless force is set, so a
// truncated download can never wipe the directory.
func ImportPincodes(ctx context.Context, pool *pgxpool.Pool, path string, force bool) error {
	if path == "" {
		return errors.New("import-pincodes: -file is required")
	}
	f, err := os.Open(filepath.Clean(path)) // #nosec G304 -- file named by the operator on the command line
	if err != nil {
		return err
	}
	defer f.Close()
	rows, err := readPincodeCSV(f)
	if err != nil {
		return err
	}
	tx, err := pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback(context.WithoutCancel(ctx)) }()
	var current int
	if err := tx.QueryRow(ctx, `SELECT count(*) FROM catalog.pincodes WHERE active`).Scan(&current); err != nil {
		return err
	}
	if !force && len(rows) < current/2 {
		return fmt.Errorf("import-pincodes: the file has %d offices but the directory has %d; use -force if this is intended", len(rows), current)
	}
	if _, err := tx.Exec(ctx, `CREATE TEMP TABLE pin_import (pincode text, office_name text, district text, state text,
		lat float8, lng float8, delivery boolean) ON COMMIT DROP`); err != nil {
		return err
	}
	if _, err := tx.CopyFrom(ctx, pgx.Identifier{"pin_import"},
		[]string{"pincode", "office_name", "district", "state", "lat", "lng", "delivery"}, pgx.CopyFromRows(rows)); err != nil {
		return err
	}
	tag, err := tx.Exec(ctx, `INSERT INTO catalog.pincodes (pincode, office_name, district, state, location, delivery, active)
		SELECT DISTINCT ON (pincode, office_name) pincode, office_name, district, state,
			CASE WHEN lat IS NULL THEN NULL ELSE ST_SetSRID(ST_MakePoint(lng, lat), 4326)::geography END, delivery, true
		FROM pin_import ORDER BY pincode, office_name, lat NULLS LAST
		ON CONFLICT (pincode, office_name) DO UPDATE SET district = excluded.district, state = excluded.state,
			location = coalesce(excluded.location, catalog.pincodes.location), delivery = excluded.delivery, active = true`)
	if err != nil {
		return err
	}
	removed, err := tx.Exec(ctx, `DELETE FROM catalog.pincodes p
		WHERE NOT EXISTS (SELECT 1 FROM pin_import i WHERE i.pincode = p.pincode AND i.office_name = p.office_name)`)
	if err != nil {
		return err
	}
	if err := tx.Commit(ctx); err != nil {
		return err
	}
	fmt.Printf("imported %d post offices (%d rows read), removed %d no longer listed\n", tag.RowsAffected(), len(rows), removed.RowsAffected())
	return nil
}

// readPincodeCSV reads the directory: PIN code, office, district, state and,
// when present, coordinates (dropped when missing or outside India) and the
// delivery flag.
func readPincodeCSV(src io.Reader) ([][]any, error) {
	r := csv.NewReader(bufio.NewReaderSize(src, 1<<20))
	r.FieldsPerRecord = -1
	r.LazyQuotes = true
	header, err := r.Read()
	if err != nil {
		return nil, err
	}
	col := map[string]int{}
	for i, h := range header {
		col[strings.ToLower(strings.TrimSpace(strings.TrimPrefix(h, "\ufeff")))] = i
	}
	need := func(names ...string) (int, error) {
		for _, n := range names {
			if i, ok := col[n]; ok {
				return i, nil
			}
		}
		return -1, fmt.Errorf("import-pincodes: column %q not found", names[0])
	}
	cPin, err := need("pincode")
	if err != nil {
		return nil, err
	}
	cOffice, err := need("officename", "office_name", "office name")
	if err != nil {
		return nil, err
	}
	cDistrict, err := need("district", "districtname")
	if err != nil {
		return nil, err
	}
	cState, err := need("statename", "state", "state_name")
	if err != nil {
		return nil, err
	}
	cLat, _ := need("latitude")
	cLng, _ := need("longitude")
	cDelivery, _ := need("delivery", "deliverystatus")
	var out [][]any
	for {
		rec, err := r.Read()
		if errors.Is(err, io.EOF) {
			return out, nil
		}
		if err != nil {
			return nil, err
		}
		get := func(i int) string {
			if i >= 0 && i < len(rec) {
				return strings.TrimSpace(rec[i])
			}
			return ""
		}
		pin := get(cPin)
		office := titleWords(get(cOffice))
		if !text.Pincode(pin) || office == "" {
			continue
		}
		var lat, lng *float64
		if la, latErr := strconv.ParseFloat(get(cLat), 64); latErr == nil {
			if lo, lngErr := strconv.ParseFloat(get(cLng), 64); lngErr == nil && la >= 6 && la <= 37.5 && lo >= 68 && lo <= 97.5 {
				lat, lng = &la, &lo
			}
		}
		// Non-delivery offices are often placed far away in the directory;
		// without the column every office counts as delivery.
		delivery := cDelivery < 0 || !strings.EqualFold(strings.ReplaceAll(get(cDelivery), " ", ""), "nondelivery")
		out = append(out, []any{pin, office, titleWords(get(cDistrict)), titleWords(get(cState)), lat, lng, delivery})
	}
}

// titleWords turns India Post's capitals into readable names: "KOTHIMIR
// B.O" -> "Kothimir B.O", "SECTOR-II (WEST)" -> "Sector-II (West)". Dotted
// abbreviations (B.O, S.O, H.Q.) and Roman numerals stay in capitals.
func titleWords(s string) string {
	words := strings.Fields(strings.ToLower(s))
	for i, w := range words {
		switch {
		case i > 0 && (w == "and" || w == "of"):
		case dottedAbbrev.MatchString(w) || romanNumeral.MatchString(w) || officeTypes[w]:
			words[i] = strings.ToUpper(w)
		default:
			words[i] = capitalParts(w)
		}
	}
	return strings.Join(words, " ")
}

// officeTypes are India Post office types written without dots.
var officeTypes = map[string]bool{"so": true, "bo": true, "ho": true, "gpo": true, "edso": true, "edbo": true}

var (
	dottedAbbrev = regexp.MustCompile(`^(\pL\.)+\pL?\.?$`)
	romanNumeral = regexp.MustCompile(`^\(?(i|ii|iii|iv|v|vi|vii|viii|ix|x|xi|xii)\)?$`)
)

// capitalParts capitalises the first letter and every letter after a
// bracket, hyphen or slash; Roman numeral parts stay in capitals.
func capitalParts(w string) string {
	var b strings.Builder
	start := 0
	flushPart := func(end int) {
		part := w[start:end]
		if romanNumeral.MatchString(part) {
			b.WriteString(strings.ToUpper(part))
			return
		}
		up := true
		for _, r := range part {
			if up && unicode.IsLetter(r) {
				b.WriteRune(unicode.ToUpper(r))
				up = false
				continue
			}
			b.WriteRune(r)
		}
	}
	for i, r := range w {
		if r == '(' || r == '-' || r == '/' {
			flushPart(i)
			b.WriteRune(r)
			start = i + 1
		}
	}
	flushPart(len(w))
	return b.String()
}
