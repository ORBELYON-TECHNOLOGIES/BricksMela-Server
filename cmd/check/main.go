// Command check measures a BricksMela server and grades the result. The
// scripts in deploy/check start it ("bm check"); each part writes its
// findings into the folder of the run, and "certificate" grades them.
//
//	check features    -dir DIR -public https://api.bricksmela.com [-instances http://api1:8080,http://api2:8080]
//	check security    -dir DIR -public https://api.bricksmela.com
//	check speed       -dir DIR -public https://api.bricksmela.com [-instances ...] [-samples 30]
//	check tests       -dir DIR < the output of "go test -json"
//	check seed        -listings 100000      (the load bench's database only)
//	check load STAGE  -dir DIR -base http://nginx:8080/v1 -metrics http://api1:6060/metrics,http://api2:6060/metrics
//	                  STAGE is ramp, soak, spike, failover, recovered, limiter or k6
//	                  (k6 grades the summary of a k6 run: -summary FILE,
//	                  a file in the folder of the run)
//	check certificate -dir DIR -server NAME -version 1.0.0 -commit abc123 -run ID -profile standard
//
// It exits with 0 when every check of the part passed, 1 when a check
// failed and 2 when the part could not run.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"bricksmela/backend/internal/check"
	"bricksmela/backend/internal/loadtest"
	"bricksmela/backend/internal/platform/config"
)

func main() {
	if len(os.Args) < 2 {
		usage()
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
	defer stop()
	var err error
	failed := false
	switch part, args := os.Args[1], os.Args[2:]; part {
	case "features", "security", "speed":
		failed, err = live(ctx, part, args)
	case "tests":
		failed, err = tests(args)
	case "seed":
		err = seed(ctx, args)
	case "load":
		failed, err = load(ctx, args)
	case "certificate":
		failed, err = certificate(args)
	default:
		usage()
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, "check:", err)
		os.Exit(2)
	}
	if failed {
		os.Exit(1)
	}
}

func usage() {
	fmt.Fprintln(os.Stderr, "usage: check features|security|speed|tests|seed|load|certificate [flags]   (see deploy/check)")
	os.Exit(2)
}

func list(s string) []string {
	var out []string
	for _, v := range strings.Split(s, ",") {
		if v = strings.TrimSpace(v); v != "" {
			out = append(out, strings.TrimRight(v, "/"))
		}
	}
	return out
}

func live(ctx context.Context, part string, args []string) (bool, error) {
	fs := flag.NewFlagSet(part, flag.ExitOnError)
	dir := fs.String("dir", "", "folder of the run")
	public := fs.String("public", "", "the public address, e.g. https://api.bricksmela.com")
	instances := fs.String("instances", "", "API instances on the private network, comma separated")
	samples := fs.Int("samples", 30, "how often each address is timed")
	run := fs.String("run", "", "name of the run")
	_ = fs.Parse(args)
	if *dir == "" || *public == "" {
		return false, errors.New("-dir and -public are required")
	}
	l := &check.Live{Public: strings.TrimRight(*public, "/"), Instances: list(*instances), Samples: *samples, Run: *run}
	var r *check.Report
	switch part {
	case "features":
		r = l.Features(ctx)
	case "security":
		r = l.Security(ctx)
	default:
		r = l.Speed(ctx)
	}
	r.Print(os.Stdout, 0)
	return r.Failed() > 0, r.Save(*dir)
}

func tests(args []string) (bool, error) {
	fs := flag.NewFlagSet("tests", flag.ExitOnError)
	dir := fs.String("dir", "", "folder of the run")
	exit := fs.Int("exit", 0, "the status \"go test\" ended with")
	_ = fs.Parse(args)
	if *dir == "" {
		return false, errors.New("-dir is required")
	}
	r, err := check.OpenReport(*dir, "code")
	if err != nil {
		return false, err
	}
	from := len(r.Results)
	if err := check.Tests(r, os.Stdin, *exit); err != nil {
		return false, err
	}
	r.Print(os.Stdout, from)
	return r.Failed() > 0, r.Save(*dir)
}

// benchDatabase is the only database test data is loaded into.
const benchDatabase = "bricksmela_check"

func seed(ctx context.Context, args []string) error {
	fs := flag.NewFlagSet("seed", flag.ExitOnError)
	listings := fs.Int("listings", 100000, "live listings to load")
	_ = fs.Parse(args)
	url, err := config.DatabaseURL()
	if err != nil {
		return err
	}
	cfg, err := pgxpool.ParseConfig(url)
	if err != nil {
		return errors.New("the database URL cannot be read")
	}
	if cfg.ConnConfig.Database != benchDatabase {
		return fmt.Errorf("test data is loaded into the database %q of the load bench only, and this URL names %q", benchDatabase, cfg.ConnConfig.Database)
	}
	pool, err := pgxpool.NewWithConfig(ctx, cfg)
	if err != nil {
		return err
	}
	defer pool.Close()
	start := time.Now()
	if err := loadtest.Seed(ctx, pool, *listings); err != nil {
		return err
	}
	// The limits are per install and per network address. The load run
	// presents 20,000 of each from one machine, so the limits are set to
	// their highest allowed values here.
	for key, value := range map[string]int{"rate.scrapePer5Minutes": 1000, "rate.searchPerMinute": 10000,
		"rate.suggestionsPerMinute": 10000, "rate.detailsPerMinute": 10000} {
		if _, err := pool.Exec(ctx, `INSERT INTO admin.settings (key, value, updated_at) VALUES ($1, to_jsonb($2::int), now())
			ON CONFLICT (key) DO UPDATE SET value = excluded.value, updated_at = excluded.updated_at`, key, value); err != nil {
			return err
		}
	}
	// What autovacuum keeps current on a live server: planner statistics
	// and the visibility map that index-only scans depend on.
	for try := 0; ; try++ {
		if _, err := pool.Exec(ctx, `VACUUM ANALYZE`); err != nil {
			return err
		}
		var pages, visible int
		if err := pool.QueryRow(ctx, `SELECT relpages, relallvisible FROM pg_class WHERE oid = 'search.listing_search'::regclass`).
			Scan(&pages, &visible); err != nil {
			return err
		}
		if visible*100 >= pages*95 || try == 20 {
			break
		}
		time.Sleep(250 * time.Millisecond)
	}
	fmt.Printf("    ok  %d listings in 20 cities and 1,000 localities loaded in %s\n", *listings, time.Since(start).Round(time.Second))
	return nil
}

func load(ctx context.Context, args []string) (bool, error) {
	if len(args) == 0 {
		return false, errors.New("load needs a stage: ramp, soak, spike, failover, recovered, limiter or k6")
	}
	stage := args[0]
	fs := flag.NewFlagSet("load "+stage, flag.ExitOnError)
	dir := fs.String("dir", "", "folder of the run")
	base := fs.String("base", "", "the bench's Nginx, e.g. http://nginx:8080/v1")
	metrics := fs.String("metrics", "", "the instances' metrics pages, comma separated")
	step := fs.Int("step-seconds", 20, "measured length of each step of the ramp")
	rate := fs.Int("rate", 1000, "requests per second of the stage")
	seconds := fs.Int("seconds", 180, "length of the stage")
	listings := fs.Int("listings", 0, "listings in the bench, for the report")
	users := fs.Int("users", 10000, "for the stage crowd: users online at the same time")
	summary := fs.String("summary", "", "for the stage k6: the summary k6 wrote, a file in the folder of the run")
	_ = fs.Parse(args[1:])
	if *dir == "" || *base == "" {
		return false, errors.New("-dir and -base are required")
	}
	r, err := check.OpenReport(*dir, "load")
	if err != nil {
		return false, err
	}
	from := len(r.Results)
	b := &check.Bench{Base: strings.TrimRight(*base, "/"), Metrics: list(*metrics), StepSeconds: *step}
	switch stage {
	case "ramp":
		if *listings > 0 {
			r.Set("load.listings", float64(*listings))
		}
		err = b.Ramp(ctx, r, os.Stdout)
	case "soak":
		err = b.Soak(ctx, r, *rate, *seconds, os.Stdout)
	case "spike":
		err = b.Spike(ctx, r, *rate, *seconds, os.Stdout)
	case "crowd":
		err = b.Crowd(ctx, r, *users, *seconds, os.Stdout)
	case "failover":
		err = b.Failover(ctx, r, *rate, *seconds, os.Stdout)
	case "k6":
		// The summary is a file of the run folder, and of nowhere else.
		var root *os.Root
		if root, err = os.OpenRoot(*dir); err != nil {
			return false, fmt.Errorf("the folder of the run cannot be opened: %w", err)
		}
		defer func() { _ = root.Close() }()
		var f *os.File
		if f, err = root.Open(*summary); err != nil {
			return false, fmt.Errorf("the summary of the k6 run cannot be opened: %w", err)
		}
		err = b.K6(ctx, r, f, *rate, *seconds, os.Stdout)
		_ = f.Close()
	case "recovered":
		err = b.Recovered(ctx, r, *rate, os.Stdout)
	case "limiter":
		err = b.Limiter(ctx, r, os.Stdout)
	default:
		return false, fmt.Errorf("load has no stage %q", stage)
	}
	if err != nil {
		return false, err
	}
	r.Print(os.Stdout, from)
	failed := false
	for _, res := range r.Results[from:] {
		failed = failed || res.Status == check.Fail
	}
	return failed, r.Save(*dir)
}

func certificate(args []string) (bool, error) {
	fs := flag.NewFlagSet("certificate", flag.ExitOnError)
	dir := fs.String("dir", "", "folder of the run")
	previous := fs.String("previous", "", "folder of the run before, to show what changed")
	info := check.Info{At: time.Now()}
	fs.StringVar(&info.Server, "server", "", "the server's name")
	fs.StringVar(&info.Address, "address", "", "the public address that was measured")
	fs.StringVar(&info.Version, "version", "", "version in service")
	fs.StringVar(&info.Commit, "commit", "", "commit it was built from")
	fs.StringVar(&info.RunID, "run", "", "name of the run")
	fs.StringVar(&info.Profile, "profile", "standard", "quick, standard or full")
	_ = fs.Parse(args)
	if *dir == "" {
		return false, errors.New("-dir is required")
	}
	c, err := check.Build(*dir, info, check.PreviousScores(*previous))
	if err != nil {
		return false, err
	}
	if err := os.WriteFile(filepath.Join(*dir, "certificate.md"), []byte(c.Markdown()), 0o640); err != nil { // #nosec G306 -- a report, read by the operator's group
		return false, err
	}
	if err := c.SaveScores(*dir); err != nil {
		return false, err
	}
	fmt.Print(c.Summary())
	return c.Score.Verdict == check.NotCertified, nil
}
