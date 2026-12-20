package main

import (
	"context"
	"fmt"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"bricksmela/backend/internal/testsupport"
)

// TestStartupTime measures how long the API program takes to start: it
// builds the real binary, starts it as its own process against a migrated
// PostgreSQL database and a Redis server, and waits for the first
// "ready" from /readyz. It runs only when asked, with the number of starts:
//
//	BM_STARTUP=30 go test ./cmd/api -run StartupTime -v
//
// Two figures per start: the wall-clock time from creating the process to
// the first 204 (what a deploy waits for), and the program's own
// "startup_ms" log field (from its first line of Go to listening).
//
// What it does not include: the place dictionary is empty here (production
// loads the whole directory at start), the program runs in development
// mode, which also checks the migrations at start (production does not),
// and Redis is an in-process stand-in on the same machine.
func TestStartupTime(t *testing.T) {
	runs, _ := strconv.Atoi(os.Getenv("BM_STARTUP"))
	if runs <= 0 {
		t.Skip("set BM_STARTUP=<number of starts> to measure start-up time")
	}
	pool := testsupport.DB(t)
	_, redis := testsupport.Redis(t, time.Now)
	bin := filepath.Join(t.TempDir(), "api")
	if runtime.GOOS == "windows" {
		bin += ".exe"
	}
	if out, err := exec.Command("go", "build", "-trimpath", "-ldflags=-s -w", "-o", bin, ".").CombinedOutput(); err != nil {
		t.Fatalf("build: %v\n%s", err, out)
	}
	own := regexp.MustCompile(`"startup_ms":(\d+)`)
	client := &http.Client{Timeout: 500 * time.Millisecond, Transport: &http.Transport{DisableKeepAlives: true}}

	start := func() (wall, inside time.Duration) {
		t.Helper()
		ln, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		addr := ln.Addr().String()
		ln.Close()
		// The program writes its log straight to a file: nothing of this
		// test stands between it and its output.
		logFile, err := os.Create(filepath.Join(t.TempDir(), "api.log"))
		if err != nil {
			t.Fatal(err)
		}
		defer logFile.Close()
		logs := func() string {
			b, _ := os.ReadFile(logFile.Name())
			return string(b)
		}
		cmd := exec.CommandContext(context.Background(), bin)
		cmd.Stdout, cmd.Stderr = logFile, logFile
		cmd.Env = append(os.Environ(), "BM_ENV=development", "BM_HTTP_ADDR="+addr, "BM_PPROF_ADDR=",
			"BM_DATABASE_URL="+pool.Config().ConnString(), "BM_REDIS_URL=redis://"+redis.Addr()+"/0",
			"BM_TOKEN_SEED="+strings.Repeat("ab", 32), "BM_FIELD_KEY=MDEyMzQ1Njc4OWFiY2RlZjAxMjM0NTY3ODlhYmNkZWY=",
			"BM_INDEX_KEY=ZmVkY2JhOTg3NjU0MzIxMGZlZGNiYTk4NzY1NDMyMTA=")
		began := time.Now()
		if err := cmd.Start(); err != nil {
			t.Fatal(err)
		}
		defer func() {
			_ = cmd.Process.Kill()
			_ = cmd.Wait()
		}()
		for {
			res, err := client.Get("http://" + addr + "/readyz")
			if err == nil {
				res.Body.Close()
				if res.StatusCode == http.StatusNoContent {
					wall = time.Since(began)
					break
				}
			}
			if time.Since(began) > 30*time.Second {
				t.Fatalf("not ready after 30 s:\n%s", logs())
			}
			time.Sleep(time.Millisecond)
		}
		// The log line is written just before the listener serves; it is
		// there by the time /readyz has answered.
		m := own.FindStringSubmatch(logs())
		if m == nil {
			t.Fatalf("no startup_ms in the program's log:\n%s", logs())
		}
		ms, _ := strconv.Atoi(m[1])
		inside = time.Duration(ms) * time.Millisecond
		return wall, inside
	}

	// The first start of a new file pays for what the system does once
	// (reading it from disk, a virus scan): reported, not counted.
	firstWall, firstInside := start()
	var walls, insides []time.Duration
	for range runs {
		w, in := start()
		walls, insides = append(walls, w), append(insides, in)
	}
	summary := func(d []time.Duration) string {
		slices.Sort(d)
		at := func(p float64) time.Duration { return d[min(len(d)-1, int(float64(len(d))*p))].Round(time.Millisecond) }
		return fmt.Sprintf("min %v, median %v, p95 %v, max %v", d[0].Round(time.Millisecond), at(0.50), at(0.95), d[len(d)-1].Round(time.Millisecond))
	}
	t.Logf("first start of the new binary: %v to ready (%v inside the program)", firstWall.Round(time.Millisecond), firstInside)
	t.Logf("%d starts, process created to first ready: %s", runs, summary(walls))
	t.Logf("%d starts, inside the program (first line to listening): %s", runs, summary(insides))
}
