package db_test

import (
	"context"
	"testing"
	"time"

	"bricksmela/backend/internal/platform/ids"
	"bricksmela/backend/internal/testsupport"
)

// The schema's own guarantees hold even if application code is wrong.
func TestSchemaGuarantees(t *testing.T) {
	pool := testsupport.DB(t)
	ctx := context.Background()
	now := time.Now()

	var plans int
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM billing.prices`).Scan(&plans); err != nil || plans != 4 {
		t.Fatalf("launch prices: %d %v", plans, err)
	}

	// Signed declarations can never be changed or removed.
	if _, err := pool.Exec(ctx, `INSERT INTO declaration.signatures
		(id, listing_id, publisher_id, role, version, typed_name, signature_key, email, phone_masked, ip, device, signed_at, sha256)
		VALUES ($1, $2, $3, 'owner', 1, 'A B', 'k', 'a@b.in', '******1234', '1.2.3.4', 'd', $4, 'x')`,
		ids.New(), ids.New(), ids.New(), now); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `UPDATE declaration.signatures SET typed_name = 'C D'`); err == nil {
		t.Fatal("declaration update must be refused")
	}
	if _, err := pool.Exec(ctx, `DELETE FROM declaration.signatures`); err == nil {
		t.Fatal("declaration delete must be refused")
	}

	// Exactly two Super Admins; a third cannot be created.
	for i := range 3 {
		_, err := pool.Exec(ctx, `INSERT INTO admin.staff (id, email, name, password_hash, totp_enc, is_super_admin, created_at, updated_at)
			VALUES ($1, $2, 'S', 'h', '\x00', true, $3, $3)`, ids.New(), "s"+string(rune('a'+i))+"@x.in", now)
		if i < 2 && err != nil {
			t.Fatalf("super admin %d: %v", i+1, err)
		}
		if i == 2 && err == nil {
			t.Fatal("a third Super Admin must be refused")
		}
	}

	// The audit log is insert-only.
	if _, err := pool.Exec(ctx, `INSERT INTO admin.audit_log (id, action, target, at) VALUES ($1, 'x', 'y', $2)`, ids.New(), now); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `DELETE FROM admin.audit_log`); err == nil {
		t.Fatal("audit delete must be refused")
	}

	// Photos over 100 KB are refused by the database itself.
	if _, err := pool.Exec(ctx, `INSERT INTO media.photos (id, listing_id, owner_id, label, upload_key, bytes, created_at, updated_at)
		VALUES ($1, $2, $3, 'mainRoom', 'k', 102401, $4, $4)`, ids.New(), ids.New(), ids.New(), now); err == nil {
		t.Fatal("photo over 100 KB must be refused")
	}
}
