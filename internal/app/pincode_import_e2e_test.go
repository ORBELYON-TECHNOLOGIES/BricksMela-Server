package app_test

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"bricksmela/backend/internal/app"
	"bricksmela/backend/internal/apptest"
)

// TestImportPincodes covers the monthly India Post directory import: columns
// found by name, bad rows skipped, office names tidied, coordinates outside
// India dropped, an atomic replacement that removes offices no longer listed,
// and the guard against a truncated file.
func TestImportPincodes(t *testing.T) {
	e := apptest.New(t)
	ctx := context.Background()
	dir := t.TempDir()
	write := func(name, body string) string {
		p := filepath.Join(dir, name)
		if err := os.WriteFile(p, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
		return p
	}
	// Columns in a different order from the published file, with a BOM.
	full := write("full.csv", "\ufeffstatename,officename,pincode,district,Latitude,Longitude,delivery\n"+
		"WEST BENGAL,SALT LAKE SECTOR-1 S.O,700091,NORTH 24 PARGANAS,22.5860,88.4100,Delivery\n"+
		"WEST BENGAL,KARUNAMOYEE B.O,700091,NORTH 24 PARGANAS,NA,NA,Delivery\n"+
		"WEST BENGAL,FAR AWAY BO,700091,NORTH 24 PARGANAS,22.9,88.9,Non Delivery\n"+
		"DELHI,BARODA HOUSE SO,110001,NEW DELHI,28.6200,77.2300,Delivery\n"+
		"DELHI,KOLKATA GPO,110001,NEW DELHI,51.5,-0.12,Delivery\n"+ // outside India: no position
		"DELHI,,110001,NEW DELHI,28.6,77.2,Delivery\n"+ // no office name: skipped
		"DELHI,BAD PIN SO,11000,NEW DELHI,28.6,77.2,Delivery\n"+ // not a PIN code: skipped
		"KARNATAKA,KORAMANGALA VI BK S.O,560095,BENGALURU URBAN,12.93,77.62,Delivery\n")
	if err := app.ImportPincodes(ctx, e.App.D.Pool, full, false); err != nil {
		t.Fatal(err)
	}
	type office struct {
		name, district, state string
		hasPos, delivery      bool
	}
	read := func() map[string]office {
		rows, err := e.App.D.Pool.Query(ctx, `SELECT pincode || '/' || office_name, office_name, district, state, location IS NOT NULL, delivery
			FROM catalog.pincodes WHERE active`)
		if err != nil {
			t.Fatal(err)
		}
		defer rows.Close()
		out := map[string]office{}
		for rows.Next() {
			var k string
			var o office
			if err := rows.Scan(&k, &o.name, &o.district, &o.state, &o.hasPos, &o.delivery); err != nil {
				t.Fatal(err)
			}
			out[k] = o
		}
		return out
	}
	got := read()
	if len(got) != 6 {
		t.Fatalf("want 6 offices, got %d: %v", len(got), got)
	}
	if o := got["700091/Salt Lake Sector-1 S.O"]; !o.hasPos || !o.delivery || o.district != "North 24 Parganas" || o.state != "West Bengal" {
		t.Fatalf("Salt Lake: %+v", o)
	}
	if o, ok := got["700091/Karunamoyee B.O"]; !ok || o.hasPos {
		t.Fatalf("NA coordinates: %+v %v", o, ok)
	}
	if o := got["700091/Far Away BO"]; o.delivery {
		t.Fatalf("non-delivery office: %+v", o)
	}
	if o, ok := got["110001/Kolkata GPO"]; !ok || o.hasPos {
		t.Fatalf("coordinates outside India kept: %+v %v", o, ok)
	}
	if _, ok := got["560095/Koramangala VI Bk S.O"]; !ok {
		t.Fatalf("Roman numeral office: %v", got)
	}

	// The next month: one office closes, one moves. Importing twice is the same.
	next := write("next.csv", "pincode,officename,district,statename,latitude,longitude\n"+
		"700091,SALT LAKE SECTOR-1 S.O,NORTH 24 PARGANAS,WEST BENGAL,22.5870,88.4110\n"+
		"700091,KARUNAMOYEE B.O,NORTH 24 PARGANAS,WEST BENGAL,22.58,88.42\n"+
		"700091,FAR AWAY BO,NORTH 24 PARGANAS,WEST BENGAL,22.9,88.9\n"+
		"110001,BARODA HOUSE SO,NEW DELHI,DELHI,28.62,77.23\n"+
		"560095,KORAMANGALA VI BK S.O,BENGALURU URBAN,KARNATAKA,12.93,77.62\n")
	for range 2 {
		if err := app.ImportPincodes(ctx, e.App.D.Pool, next, false); err != nil {
			t.Fatal(err)
		}
	}
	got = read()
	if len(got) != 5 {
		t.Fatalf("after the update want 5 offices, got %d: %v", len(got), got)
	}
	if _, ok := got["110001/Kolkata GPO"]; ok {
		t.Fatal("an office no longer listed was kept")
	}
	if o := got["700091/Karunamoyee B.O"]; !o.hasPos || !o.delivery {
		t.Fatalf("updated office: %+v (no delivery column means delivery)", o)
	}

	// A truncated download (fewer than half the offices) is refused unless forced.
	short := write("short.csv", "pincode,officename,district,statename\n700091,SALT LAKE SECTOR-1 S.O,NORTH 24 PARGANAS,WEST BENGAL\n")
	if err := app.ImportPincodes(ctx, e.App.D.Pool, short, false); err == nil || !strings.Contains(err.Error(), "-force") {
		t.Fatalf("truncated file: %v", err)
	}
	if n := len(read()); n != 5 {
		t.Fatalf("a refused import changed the directory: %d offices", n)
	}
	if err := app.ImportPincodes(ctx, e.App.D.Pool, short, true); err != nil {
		t.Fatal(err)
	}
	if n := len(read()); n != 1 {
		t.Fatalf("forced import: %d offices", n)
	}

	// Files that cannot be read change nothing.
	for name, path := range map[string]string{
		"no path":        "",
		"missing file":   filepath.Join(dir, "nope.csv"),
		"no PIN column":  write("nopin.csv", "officename,district,statename\nA,B,C\n"),
		"no name column": write("noname.csv", "pincode,district,statename\n700091,B,C\n"),
		"empty file":     write("empty.csv", ""),
	} {
		if err := app.ImportPincodes(ctx, e.App.D.Pool, path, true); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
	if n := len(read()); n != 1 {
		t.Fatalf("a failed import changed the directory: %d offices", n)
	}
}
