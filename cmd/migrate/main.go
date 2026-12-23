// Command migrate applies database migrations (BricksMela's and River's) and
// runs one-off operator tasks: creating the two Super Admin accounts and
// importing the India Post PIN code directory.
//
//	migrate up
//	migrate down-to -version 16
//	migrate create-super-admin -email owner@example.com -name "Full Name"
//	migrate import-pincodes -file all_india_pincode.csv
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"os"
	"os/signal"
	"syscall"

	"github.com/jackc/pgx/v5/pgxpool"

	"bricksmela/backend/internal/app"
	"bricksmela/backend/internal/platform/config"
	"bricksmela/backend/internal/platform/db"
)

func main() {
	if len(os.Args) < 2 {
		fmt.Fprintln(os.Stderr, "usage: migrate up | down-to | create-super-admin | import-pincodes | send-test-email")
		os.Exit(2)
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	if err := run(ctx, os.Args[1], os.Args[2:]); err != nil {
		slog.Error("command failed", "err", err)
		os.Exit(1)
	}
}

func run(ctx context.Context, cmd string, args []string) error {
	// Only creating a Super Admin needs the whole configuration (the keys
	// that protect the account and Redis). The schema commands need the
	// database alone, so they run before any provider account exists.
	if cmd == "send-test-email" {
		// No database: the email settings alone, so the sender can be tried
		// before the other providers' accounts exist.
		fs := flag.NewFlagSet(cmd, flag.ExitOnError)
		to := fs.String("to", "", "address the test email goes to")
		_ = fs.Parse(args)
		mail, err := config.Mail()
		if err != nil {
			return err
		}
		return app.SendTestEmail(ctx, mail, *to, os.Stdout)
	}
	var cfg *config.Config
	var databaseURL string
	var err error
	if cmd == "create-super-admin" {
		if cfg, err = config.Load(); err != nil {
			return err
		}
		databaseURL = cfg.DatabaseURL
	} else if databaseURL, err = config.DatabaseURL(); err != nil {
		return err
	}
	var options []func(*pgxpool.Config)
	if cmd == "up" || cmd == "down-to" {
		options = append(options, db.ForMigrations)
	}
	pool, err := db.Open(ctx, databaseURL, 4, options...)
	if err != nil {
		return err
	}
	defer pool.Close()

	switch cmd {
	case "up":
		if err := db.Migrate(ctx, pool); err != nil {
			return err
		}
		if err := app.MigrateJobs(ctx, pool); err != nil {
			return err
		}
		slog.Info("migrations applied")
		return nil
	case "down-to":
		// Rolling a release back: undoes every migration after the version
		// the older release expects. It drops what those migrations added,
		// so the version is always given, never assumed.
		fs := flag.NewFlagSet(cmd, flag.ExitOnError)
		version := fs.Int64("version", -1, "schema version to go back to")
		_ = fs.Parse(args)
		if *version < 1 {
			return errors.New("down-to needs -version, the schema version to go back to (1 or later)")
		}
		if err := db.MigrateTo(ctx, pool, *version); err != nil {
			return err
		}
		slog.Info("migrations undone", "version", *version)
		return nil
	case "create-super-admin":
		fs := flag.NewFlagSet(cmd, flag.ExitOnError)
		email := fs.String("email", "", "staff email")
		name := fs.String("name", "", "full name")
		_ = fs.Parse(args)
		return app.CreateSuperAdmin(ctx, cfg, pool, *email, *name, os.Stdin, os.Stdout)
	case "import-pincodes":
		fs := flag.NewFlagSet(cmd, flag.ExitOnError)
		file := fs.String("file", "", "India Post directory CSV (OGD)")
		force := fs.Bool("force", false, "accept a file with far fewer offices than the directory")
		_ = fs.Parse(args)
		return app.ImportPincodes(ctx, pool, *file, *force)
	default:
		return fmt.Errorf("unknown command %q", cmd)
	}
}
