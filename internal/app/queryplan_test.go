package app_test

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"sort"
	"strings"
	"testing"

	"bricksmela/backend/internal/apptest"
)

// smallTables are configuration and reference tables read whole by design
// (a few hundred rows at most, loaded into memory or edited by staff), and
// tables that only daily or hourly jobs scan. A full read of any other
// table is a missing index.
var smallTables = map[string]string{
	"admin.settings": "settings, loaded whole", "admin.staff": "staff list (tens)", "admin.monthly_costs": "one row per month and item",
	"billing.plans": "plan list", "billing.invoice_counters": "one row per financial year", "catalog.items": "amenity lists",
	"catalog.cities": "place dictionary, loaded whole", "catalog.localities": "place dictionary, loaded whole",
	"catalog.locality_aliases": "place dictionary, loaded whole", "catalog.pincodes": "India Post directory, loaded whole",
	"content.reason_codes": "staff-edited list", "content.ticket_categories": "staff-edited list", "content.word_lists": "staff-edited list",
	"content.faq": "help articles", "content.legal_documents": "legal versions", "search.quick_chips": "staff-edited list",
	"content.legal_versions": "legal versions", "content.faq_articles": "help articles", "admin.staff_permissions": "staff (tens)",
}

// TestQueryPlans checks every statement the application ran in the test
// suite (recorded with BM_SQL_CAPTURE) for an index path: each is planned
// generically with sequential scans switched off, so any table that still
// needs a full read has no index able to serve that statement.
//
//	BM_SQL_AUDIT=../.tools/sql_capture.jsonl go test ./internal/app -run TestQueryPlans -v
func TestQueryPlans(t *testing.T) {
	path := os.Getenv("BM_SQL_AUDIT")
	if path == "" {
		t.Skip("BM_SQL_AUDIT not set: query plan audit skipped")
	}
	e := apptest.New(t)
	ctx := context.Background()
	f, err := os.Open(path) // #nosec G304 -- a test input named by the developer
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	var statements []string
	seen := map[string]bool{}
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 1<<20), 1<<24)
	for sc.Scan() {
		var s string
		if json.Unmarshal(sc.Bytes(), &s) == nil && !seen[s] {
			seen[s] = true
			statements = append(statements, s)
		}
	}
	type finding struct{ table, sql string }
	var full []finding
	planned, skipped, failed := 0, 0, 0
	var failures []string
	for _, sql := range statements {
		head := strings.ToUpper(strings.Fields(sql + " x")[0])
		if head != "SELECT" && head != "WITH" && head != "UPDATE" && head != "DELETE" && head != "INSERT" {
			skipped++
			continue
		}
		var plan []byte
		err := func() error {
			tx, err := e.App.D.Pool.Begin(ctx)
			if err != nil {
				return err
			}
			defer func() { _ = tx.Rollback(ctx) }()
			if _, err := tx.Exec(ctx, `SET LOCAL enable_seqscan = off`); err != nil {
				return err
			}
			// Sent as written: the placeholders stay for the generic plan.
			res, err := tx.Conn().PgConn().Exec(ctx, "EXPLAIN (GENERIC_PLAN, VERBOSE, FORMAT JSON) "+sql).ReadAll()
			if err != nil {
				return err
			}
			if len(res) == 0 || len(res[0].Rows) == 0 || len(res[0].Rows[0]) == 0 {
				return fmt.Errorf("no plan")
			}
			plan = res[0].Rows[0][0]
			return nil
		}()
		if err != nil {
			failed++
			if len(failures) < 15 {
				failures = append(failures, fmt.Sprintf("%v :: %.140s", err, sql))
			}
			continue
		}
		planned++
		var nodes []map[string]any
		if json.Unmarshal(plan, &nodes) != nil {
			continue
		}
		var walk func(n map[string]any)
		walk = func(n map[string]any) {
			if n["Node Type"] == "Seq Scan" {
				full = append(full, finding{fmt.Sprintf("%v.%v", n["Schema"], n["Relation Name"]), sql})
			}
			if kids, ok := n["Plans"].([]any); ok {
				for _, k := range kids {
					if m, ok := k.(map[string]any); ok {
						walk(m)
					}
				}
			}
		}
		for _, n := range nodes {
			if p, ok := n["Plan"].(map[string]any); ok {
				walk(p)
			}
		}
	}
	byTable := map[string][]string{}
	for _, f := range full {
		byTable[f.table] = append(byTable[f.table], f.sql)
	}
	tables := make([]string, 0, len(byTable))
	for k := range byTable {
		tables = append(tables, k)
	}
	sort.Strings(tables)
	t.Logf("%d statements: %d planned, %d not plannable alone, %d not queries", len(statements), planned, failed, skipped)
	for _, fl := range failures {
		t.Logf("NOT PLANNED: %s", fl)
	}
	if out := os.Getenv("BM_SQL_AUDIT_OUT"); out != "" {
		var lines []string
		for _, f := range full {
			b, _ := json.Marshal(map[string]string{"table": f.table, "sql": f.sql})
			lines = append(lines, string(b))
		}
		if err := os.WriteFile(out, []byte(strings.Join(lines, "\n")+"\n"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	for _, table := range tables {
		why, small := smallTables[table]
		mark := "FULL READ"
		if small {
			mark = "ok (" + why + ")"
		}
		t.Logf("%s  %s  in %d statement(s), e.g. %.220s", mark, table, len(byTable[table]), strings.Join(strings.Fields(byTable[table][0]), " "))
	}
}
