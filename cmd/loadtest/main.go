// Command loadtest checks a running API against the SRS load target
// (PERF-03: 2,000 requests per second for an hour, 5,000 for 5 minutes) and
// the section 22 speed and error-rate targets. Run it against a test server
// seeded with realistic data, never against production, and raise the
// scraping limit there first (rate.scrapePer5Minutes), since every request
// comes from this one machine:
//
//	go run ./cmd/loadtest -base https://staging-api.bricksmela.com/v1 -rate 2000 -duration 1h
//	go run ./cmd/loadtest -base https://staging-api.bricksmela.com/v1 -rate 5000 -duration 5m
//
// It exits with status 1 when any target is missed.
package main

import (
	"context"
	"flag"
	"fmt"
	"os"
	"os/signal"
	"time"

	"bricksmela/backend/internal/loadtest"
)

func main() {
	base := flag.String("base", "", "API base URL ending in /v1")
	rate := flag.Int("rate", 2000, "requests per second")
	duration := flag.Duration("duration", time.Minute, "measured period")
	warmup := flag.Duration("warmup", 30*time.Second, "warm-up before measuring")
	inflight := flag.Int("inflight", 0, "most requests open at once (default: the rate)")
	devices := flag.Int("devices", 5000, "app installs to present")
	flag.Parse()
	if *base == "" {
		fmt.Fprintln(os.Stderr, "loadtest: -base is required, e.g. -base https://staging-api.bricksmela.com/v1")
		os.Exit(2)
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
	defer stop()
	report, err := loadtest.Run(ctx, loadtest.Config{BaseURL: *base, Rate: *rate, Duration: *duration, Warmup: *warmup,
		MaxInFlight: *inflight, Devices: *devices, Seed: uint64(time.Now().UnixNano())}) // #nosec G115 -- a random seed
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(2)
	}
	fmt.Print(report)
	if len(report.Failures) > 0 {
		os.Exit(1)
	}
}
