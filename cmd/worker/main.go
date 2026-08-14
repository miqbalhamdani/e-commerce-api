// Command worker runs the asynq background processor: outbound mail, the
// nightly token purge, and (from wave 2 onwards) tenant-scoped jobs that
// rebuild their tenant context with auth.RunAsTenant.
package main

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"net/smtp"
	"os"
	"strings"

	"github.com/hibiken/asynq"
	"github.com/redis/go-redis/v9"

	"github.com/escape/e-commerce-api/auth"
	"github.com/escape/e-commerce-api/billing"
	"github.com/escape/e-commerce-api/db"
	"github.com/escape/e-commerce-api/exporter"
	"github.com/escape/e-commerce-api/feature"
	"github.com/escape/e-commerce-api/importer"
	"github.com/escape/e-commerce-api/internal/blob"
	"github.com/escape/e-commerce-api/internal/config"
	"github.com/escape/e-commerce-api/media"
	"github.com/escape/e-commerce-api/plan"
)

func main() {
	slog.SetDefault(slog.New(slog.NewJSONHandler(os.Stdout, &slog.HandlerOptions{Level: slog.LevelInfo})))
	if err := run(); err != nil {
		slog.Error("worker: fatal", "error", err)
		os.Exit(1)
	}
}

func run() error {
	// Billing is required for the reconcile schedule. Platform is NOT: the
	// worker opens no platform pool and mounts no platform routes, so demanding
	// a live app_platform DSN and the platform signing secret here would put the
	// platform credential in a process that never uses it.
	cfg, err := config.Load(config.Requirements{
		Tenant: true, Storage: true, Billing: true,
	})
	if err != nil {
		return err
	}

	ctx := context.Background()
	pool, err := db.Open(ctx, db.Config{URL: cfg.DatabaseURL, MaxConns: 10, MinConns: 1})
	if err != nil {
		return err
	}
	defer pool.Close()

	// Refuse to start when migration 0008 has not been applied. A task that
	// legitimately needs flags calls feature.Resolve inside its own
	// auth.RunAsTenant transaction and that query names the same table, so an
	// absent organization_features table is a total outage rather than one
	// broken feature — and there is no runtime migrator to catch it later.
	if err := feature.EnsureSchema(ctx, pool); err != nil {
		return err
	}

	redisOpt, err := redis.ParseURL(cfg.RedisURL)
	if err != nil {
		return err
	}
	rdb := redis.NewClient(redisOpt)
	defer rdb.Close()

	store := auth.NewStore(pool, rdb, nil, nil, cfg.RateLimitMail)
	sender := &smtpSender{addr: cfg.SMTPAddr, from: cfg.MailFrom}

	asynqRedis := asynq.RedisClientOpt{Addr: redisOpt.Addr, Password: redisOpt.Password, DB: redisOpt.DB}

	asynqClient := asynq.NewClient(asynqRedis)
	defer asynqClient.Close()

	mux := asynq.NewServeMux()
	mux.HandleFunc(auth.TaskSendVerification, mailHandler(sender, "Verify your email address"))
	mux.HandleFunc(auth.TaskSendReset, mailHandler(sender, "Reset your password"))
	mux.HandleFunc(auth.TaskSendInvitation, mailHandler(sender, "You have been invited"))
	mux.HandleFunc(auth.TaskPurgeTokens, func(ctx context.Context, _ *asynq.Task) error {
		n, err := store.PurgeExpired(ctx)
		if err != nil {
			return err
		}
		slog.InfoContext(ctx, "worker: purged expired tokens", "rows", n)
		return nil
	})

	// Wave 2 — media. One line per feature; the task logic lives in the
	// feature's own package.
	if cfg.Storage.Bucket != "" {
		// ONE store for media, imports and exports — see cmd/api/main.go.
		store, err := blob.OpenValidated(blob.Config(cfg.Storage))
		if err != nil {
			return err
		}
		media.RegisterTasks(mux, media.Deps{
			Pool: pool, Store: media.NewStore(pool), Storage: store,
			Client: asynqClient, Concurrency: 4,
		})

		// Wave 3 — CSV import/export. One line per feature; the task logic lives
		// in the feature's own package.
		slots := importer.NewSlots(rdb)
		importWorker := importer.RegisterTasks(mux, importer.Deps{
			Pool: pool, Objects: store, Client: asynqClient,
			Slots: slots, Concurrency: 4,
		})
		exportWorker := exporter.RegisterTasks(mux, exporter.Deps{
			Pool: pool, Objects: store, Client: asynqClient,
			Slots: slots, Concurrency: 2,
		})
		// One sweeper covers both features. The hook keeps the dependency
		// direction exporter -> importer rather than a mutual import.
		importWorker.OnStuckExport(exportWorker.ReapHook())
	}

	// Wave 3 — billing reconciliation. The hourly sweep is the safety net that
	// makes webhook loss survivable: it pulls authoritative state from Stripe
	// and converges the local projection through the SAME ApplySubscription
	// path the webhook uses, so there is no second write path to keep in sync.
	// It never writes to Stripe — a reconciler that pushes to Stripe is a
	// reconciler that can double-charge.
	//
	// The reconciler exists to repair LOST WEBHOOKS, so an adapter with no
	// webhooks has nothing to reconcile. Under manual no task is registered and
	// none is enqueued.
	if cfg.Billing.Provider == config.BillingProviderStripe {
		stripeClient, err := billing.NewClient(cfg.Stripe.SecretKey)
		if err != nil {
			return err
		}
		prices, err := billing.NewPriceMap(map[plan.Code]string{
			plan.CodeStarter: cfg.Stripe.PriceStarter,
			plan.CodePro:     cfg.Stripe.PricePro,
		})
		if err != nil {
			return err
		}
		billing.RegisterTasks(mux, billing.Deps{
			Store:  billing.NewStore(pool, prices, cfg.PastDueGrace),
			Client: stripeClient,
		})
	}

	scheduler := asynq.NewScheduler(asynqRedis, nil)
	if _, err := scheduler.Register("0 3 * * *", asynq.NewTask(auth.TaskPurgeTokens, nil)); err != nil {
		return err
	}
	if cfg.Storage.Bucket != "" {
		// The sweeper is the backstop that makes the media delete path lossless.
		if _, err := scheduler.Register("*/5 * * * *",
			asynq.NewTask(media.TaskTypeSweep, nil, asynq.Queue("low"))); err != nil {
			return err
		}
		// csv:reap is the backstop that guarantees an import or export job always
		// reaches a terminal state, whether the worker died or the enqueue was
		// lost while Redis was down.
		if _, err := scheduler.Register("*/2 * * * *",
			asynq.NewTask(importer.TaskTypeReap, nil, asynq.Queue("low"))); err != nil {
			return err
		}
	}
	if cfg.Billing.Provider == config.BillingProviderStripe {
		if _, err := scheduler.Register("0 * * * *",
			asynq.NewTask(billing.TaskTypeReconcile, nil, asynq.Queue("low"))); err != nil {
			return err
		}
	}
	go func() {
		if err := scheduler.Run(); err != nil {
			slog.Error("worker: scheduler stopped", "error", err)
		}
	}()

	srv := asynq.NewServer(asynqRedis, asynq.Config{
		Concurrency: 10,
		Queues:      map[string]int{"critical": 6, "mail": 3, "default": 3, "low": 1},
	})
	slog.Info("worker: starting")
	return srv.Run(mux)
}

type sender interface {
	Send(to, subject, body string) error
}

func mailHandler(s sender, subject string) func(context.Context, *asynq.Task) error {
	return func(ctx context.Context, t *asynq.Task) error {
		var p auth.MailPayload
		if err := json.Unmarshal(t.Payload(), &p); err != nil {
			// Malformed payload: retrying will never help.
			return fmt.Errorf("worker: bad mail payload: %w: %w", err, asynq.SkipRetry)
		}
		body := fmt.Sprintf("Hello %s,\n\nOpen this link to continue:\n\n%s\n", p.FullName, p.Link)
		if err := s.Send(p.To, subject, body); err != nil {
			return err
		}
		slog.InfoContext(ctx, "worker: mail sent", "to", p.To, "subject", subject)
		return nil
	}
}

type smtpSender struct {
	addr string
	from string
}

func (s *smtpSender) Send(to, subject, body string) error {
	msg := strings.Join([]string{
		"From: " + s.from,
		"To: " + to,
		"Subject: " + subject,
		"MIME-Version: 1.0",
		"Content-Type: text/plain; charset=utf-8",
		"",
		body,
	}, "\r\n")
	return smtp.SendMail(s.addr, nil, s.from, []string{to}, []byte(msg))
}
