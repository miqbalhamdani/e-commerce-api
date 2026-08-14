// Command platformctl is the operator CLI for the platform-admin console.
//
// Two subcommands, dispatched by hand over os.Args[1] with stdlib flag — the
// same bare shape cmd/api and cmd/worker take. No subcommand framework, no new
// dependency.
//
//	platformctl create-owner --email ops@ours.example --name "Ops One"
//	platformctl seed-owner --email dev@localhost      (development only)
//	platformctl trim-audit --before 2025-01-01 [--dry-run]
//
// create-owner connects with PLATFORM_DATABASE_URL (as app_platform).
// trim-audit connects with PLATFORM_TRIM_DATABASE_URL as the MIGRATION
// SUPERUSER, because app_platform holds no DELETE on platform_audit_logs — that
// is the point of the grant, and giving the CLI a way around it would dissolve
// the guarantee AUD-T02 asserts.
package main

import (
	"bufio"
	"context"
	"errors"
	"flag"
	"fmt"
	"os"
	"strings"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/escape/e-commerce-api/internal/config"
	"github.com/escape/e-commerce-api/platform"
)

func main() {
	if err := run(); err != nil {
		fmt.Fprintln(os.Stderr, "platformctl:", err)
		os.Exit(1)
	}
}

func usage() error {
	return errors.New("usage: platformctl <create-owner|seed-owner|trim-audit> [flags]")
}

func run() error {
	if len(os.Args) < 2 {
		return usage()
	}
	// The operator CLI touches the platform database and nothing else — it needs
	// no tenant-facing secrets, no object storage and no billing adapter.
	cfg, err := config.Load(config.Requirements{Platform: true})
	if err != nil {
		return err
	}
	ctx := context.Background()

	switch os.Args[1] {
	case "create-owner":
		return createOwner(ctx, cfg, os.Args[2:])
	case "seed-owner":
		return seedOwner(ctx, cfg, os.Args[2:])
	case "trim-audit":
		return trimAudit(ctx, os.Args[2:])
	default:
		return usage()
	}
}

// seedOwner is create-owner for local development: it completes enrolment in the
// same command, so there is no browser round-trip and no 48h token window.
// platform.SeedOwner refuses to run unless APP_ENV=development.
func seedOwner(ctx context.Context, cfg config.Config, args []string) error {
	fs := flag.NewFlagSet("seed-owner", flag.ContinueOnError)
	// NOT @localhost: the login endpoint validates `email`, and an address with no
	// real domain is refused there even though the insert accepts it.
	email := fs.String("email", "dev-owner@example.test", "the Owner's email address")
	name := fs.String("name", "Dev Owner", "the Owner's full name")
	password := fs.String("password", "", "the Owner's password; read from stdin when omitted")
	allowExisting := fs.Bool("allow-existing", false,
		"permit a second bootstrap; requires an existing enabled Owner")
	if err := fs.Parse(args); err != nil {
		return err
	}

	pw := *password
	if pw == "" {
		// Prompting keeps the password out of shell history, which is the whole
		// reason a --password flag is not the only way in.
		fmt.Fprint(os.Stderr, "password: ")
		line, err := bufio.NewReader(os.Stdin).ReadString('\n')
		if err != nil {
			return fmt.Errorf("read password: %w", err)
		}
		pw = strings.TrimRight(line, "\r\n")
	}

	pool, err := pgxpool.New(ctx, cfg.Platform.DatabaseURL)
	if err != nil {
		return fmt.Errorf("connect as app_platform: %w", err)
	}
	defer pool.Close()
	if err := assertRole(ctx, pool, "app_platform"); err != nil {
		return err
	}

	id, enrolment, err := platform.SeedOwner(ctx, pool, platform.BootstrapConfig{
		Email:         *email,
		FullName:      *name,
		TOTPIssuer:    cfg.Platform.TOTPIssuer,
		TOTPKey:       cfg.Platform.TOTPKey,
		EnrolmentTTL:  cfg.Platform.EnrolmentTTL,
		AllowExisting: *allowExisting,
	}, cfg.Env, pw)
	if err != nil {
		return err
	}
	fmt.Print(enrolment.DescribeSeed(id, *email, pw))
	return nil
}

func createOwner(ctx context.Context, cfg config.Config, args []string) error {
	fs := flag.NewFlagSet("create-owner", flag.ContinueOnError)
	email := fs.String("email", "", "the Owner's email address")
	name := fs.String("name", "", "the Owner's full name")
	allowExisting := fs.Bool("allow-existing", false,
		"permit a second bootstrap; requires an existing enabled Owner")
	if err := fs.Parse(args); err != nil {
		return err
	}

	pool, err := pgxpool.New(ctx, cfg.Platform.DatabaseURL)
	if err != nil {
		return fmt.Errorf("connect as app_platform: %w", err)
	}
	defer pool.Close()
	if err := assertRole(ctx, pool, "app_platform"); err != nil {
		return err
	}

	id, enrolment, err := platform.CreateOwner(ctx, pool, platform.BootstrapConfig{
		Email:         *email,
		FullName:      *name,
		TOTPIssuer:    cfg.Platform.TOTPIssuer,
		TOTPKey:       cfg.Platform.TOTPKey,
		EnrolmentTTL:  cfg.Platform.EnrolmentTTL,
		AllowExisting: *allowExisting,
	})
	if err != nil {
		return err
	}
	// STDOUT, once. Never a log line, never a file.
	fmt.Print(enrolment.Describe(id, *email))
	return nil
}

func trimAudit(ctx context.Context, args []string) error {
	fs := flag.NewFlagSet("trim-audit", flag.ContinueOnError)
	before := fs.String("before", "", "delete entries created before this date (YYYY-MM-DD)")
	dryRun := fs.Bool("dry-run", false, "report the row count without deleting")
	actor := fs.String("actor", "operator", "who is running the trim; recorded in the audit entry")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if *before == "" {
		return errors.New("trim-audit: --before is required (there is no default retention period; " +
			"the period is an open Ops/Legal item and this command will not pick one)")
	}
	cutoff, err := time.Parse("2006-01-02", *before)
	if err != nil {
		return fmt.Errorf("trim-audit: --before must be YYYY-MM-DD: %w", err)
	}

	dsn := os.Getenv("PLATFORM_TRIM_DATABASE_URL")
	if dsn == "" {
		return errors.New("trim-audit: PLATFORM_TRIM_DATABASE_URL is required. It must be the " +
			"migration superuser: app_platform holds SELECT and INSERT on platform_audit_logs " +
			"and no DELETE, deliberately")
	}
	pool, err := pgxpool.New(ctx, dsn)
	if err != nil {
		return err
	}
	defer pool.Close()

	n, err := platform.TrimAudit(ctx, pool, cutoff, *actor, *dryRun)
	if err != nil {
		return err
	}
	if *dryRun {
		fmt.Printf("dry run: %d entries created before %s would be deleted\n",
			n, cutoff.Format("2006-01-02"))
		return nil
	}
	fmt.Printf("deleted %d entries created before %s; an audit.trim entry recording the range "+
		"and the row count was written first\n", n, cutoff.Format("2006-01-02"))
	return nil
}

// assertRole refuses to run against a pool connected as the wrong role. A
// mis-wired pool is the one bug that silently removes the whole isolation
// argument, so it is checked rather than assumed.
func assertRole(ctx context.Context, pool *pgxpool.Pool, want string) error {
	var got string
	if err := pool.QueryRow(ctx, `select current_user`).Scan(&got); err != nil {
		return err
	}
	if got != want {
		return fmt.Errorf("connected as %q, want %q", got, want)
	}
	return nil
}
