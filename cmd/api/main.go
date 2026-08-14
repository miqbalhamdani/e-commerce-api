// Command api serves the HTTP API.
package main

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/hibiken/asynq"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/redis/go-redis/v9"

	"github.com/escape/e-commerce-api/auth"
	"github.com/escape/e-commerce-api/billing"
	"github.com/escape/e-commerce-api/db"
	"github.com/escape/e-commerce-api/exporter"
	"github.com/escape/e-commerce-api/feature"
	"github.com/escape/e-commerce-api/importer"
	"github.com/escape/e-commerce-api/internal/blob"
	"github.com/escape/e-commerce-api/internal/config"
	"github.com/escape/e-commerce-api/internal/server"
	"github.com/escape/e-commerce-api/media"
	"github.com/escape/e-commerce-api/plan"
	"github.com/escape/e-commerce-api/platform"
	"github.com/escape/e-commerce-api/web"
)

func main() {
	slog.SetDefault(slog.New(slog.NewJSONHandler(os.Stdout, &slog.HandlerOptions{Level: slog.LevelInfo})))
	if err := run(); err != nil {
		slog.Error("api: fatal", "error", err)
		os.Exit(1)
	}
}

func run() error {
	// The API serves every surface, so it requires every block — including the
	// platform console, which it refuses to boot without.
	cfg, err := config.Load(config.Requirements{
		Tenant: true, Storage: true, Billing: true, Platform: true,
	})
	if err != nil {
		return err
	}

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	pool, err := db.Open(ctx, db.Config{URL: cfg.DatabaseURL, MaxConns: 20, MinConns: 2})
	if err != nil {
		return err
	}
	defer pool.Close()

	// The platform console's SECOND pool, connected as app_platform. It is not
	// optional: config.Load has already refused to boot without
	// PLATFORM_DATABASE_URL, so reaching here means the URL is present.
	platformPool, err := db.Open(ctx, db.Config{URL: cfg.Platform.DatabaseURL})
	if err != nil {
		return err
	}
	defer platformPool.Close()

	// Refuse to start when migration 0008 has not been applied. web.Tenant
	// resolves the module flag map on EVERY authenticated request, so an absent
	// organization_features table is a total outage rather than one broken
	// feature — and there is no runtime migrator to catch it later.
	if err := feature.EnsureSchema(ctx, pool); err != nil {
		return err
	}

	redisOpt, err := redis.ParseURL(cfg.RedisURL)
	if err != nil {
		return err
	}
	rdb := redis.NewClient(redisOpt)
	defer rdb.Close()

	asynqClient := asynq.NewClient(asynq.RedisClientOpt{
		Addr: redisOpt.Addr, Password: redisOpt.Password, DB: redisOpt.DB,
	})
	defer asynqClient.Close()

	codec, err := web.NewTokenCodec(cfg.JWTSecret, cfg.JWTKeyID)
	if err != nil {
		return err
	}

	mailer := auth.NewAsynqMailer(asynqClient, cfg.AppBaseURL)
	store := auth.NewStore(pool, rdb, codec, mailer, cfg.RateLimitMail)
	google := auth.NewGoogleClient(auth.GoogleConfig{
		ClientID:     cfg.GoogleClientID,
		ClientSecret: cfg.GoogleClientSecret,
		RedirectURL:  cfg.GoogleRedirectURL,
	}, rdb)
	handler := auth.NewHandler(store, google,
		web.CookieWriter{Insecure: cfg.InsecureCookies}, cfg.AppBaseURL, cfg.AllowedOrigins)

	// Media is optional: an empty S3_BUCKET leaves the routes unmounted rather
	// than failing at request time.
	var mediaHandler *media.Handler
	var importHandler *importer.Handler
	var exportHandler *exporter.Handler
	var cdnHost string
	if cfg.Storage.Bucket != "" {
		// ONE store for media, imports and exports. Each feature keeps its own
		// key derivation, size cap and TTL — that is caller policy — but there
		// is a single client and a single driver.
		//
		// OpenValidated, not Open: a driver that cannot pin one EXACT key in
		// its upload policy, or cannot copy server-side, refuses to boot here
		// rather than degrading silently. A `starts-with` prefix grant would let
		// one leaked upload grant overwrite every image in the organization.
		store, err := blob.OpenValidated(blob.Config(cfg.Storage))
		if err != nil {
			return err
		}
		mediaHandler = media.NewHandler(media.NewStore(pool), store,
			media.NewIntents(rdb), asynqClient, web.NewLimiter(rdb))
		cdnHost = store.CDNHost()

		slots := importer.NewSlots(rdb)
		limiter := web.NewLimiter(rdb)
		importHandler = importer.NewHandler(importer.NewStore(pool), store,
			importer.NewIntents(rdb), slots, asynqClient, limiter)
		exportHandler = exporter.NewHandler(exporter.NewStore(pool), store,
			slots, asynqClient, limiter)
	}

	// Billing always mounts SOMETHING: GET /billing is the endpoint that tells the
	// client this deployment does not sell, so it can never be the thing that is
	// missing. Which of the other routes exist is decided by the adapter's Caps,
	// inside Mount/MountPublic, in one place.
	//
	// NewPriceMap fails CLOSED by design — it errors when any non-free plan lacks a
	// price id — so it is called only on the stripe branch. EmptyPriceMap keeps a
	// free deployment booting, and keeps Store.project's *PriceMap dereference safe.
	var billingClient billing.Client
	billingPrices := billing.EmptyPriceMap()
	if cfg.Billing.Provider == config.BillingProviderStripe {
		c, err := billing.NewClient(cfg.Stripe.SecretKey)
		if err != nil {
			return err
		}
		billingClient = c
		p, err := billing.NewPriceMap(map[plan.Code]string{
			plan.CodeStarter: cfg.Stripe.PriceStarter,
			plan.CodePro:     cfg.Stripe.PricePro,
		})
		if err != nil {
			return err
		}
		billingPrices = p
	}
	billingStore := billing.NewStore(pool, billingPrices, cfg.PastDueGrace)
	billingProvider, err := billing.NewProvider(billing.ProviderConfig{
		Name:           cfg.Billing.Provider,
		AppBaseURL:     cfg.AppBaseURL,
		WebhookSecrets: cfg.Stripe.WebhookSecrets,
		Prices:         billingPrices,
	}, billingStore, billingClient)
	if err != nil {
		return err
	}
	billingHandler := billing.NewHandler(billingStore, billingClient, billingPrices,
		billingProvider, billing.Config{
			AppBaseURL:     cfg.AppBaseURL,
			WebhookSecrets: cfg.Stripe.WebhookSecrets,
			OrgRateLimit:   cfg.Stripe.OrgRateLimit,
		}, web.NewLimiter(rdb))

	platformHandler, err := platform.NewHandler(platform.Deps{
		Platform: platformPool,
		Tenant:   pool, // the SAME app_rw pool tenant routes use
		Redis:    rdb,
		Limiter:  web.NewLimiter(rdb),
		Billing:  billingProvider,
		Config: platform.Config{
			JWTSecret:    cfg.Platform.JWTSecret,
			JWTKID:       cfg.Platform.JWTKeyID,
			TOTPKey:      cfg.Platform.TOTPKey,
			TOTPIssuer:   cfg.Platform.TOTPIssuer,
			SessionTTL:   cfg.Platform.SessionTTL,
			IdleTTL:      cfg.Platform.IdleTTL,
			EnrolmentTTL: cfg.Platform.EnrolmentTTL,
			RateLimit:    cfg.Platform.RateLimit,
			Insecure:     cfg.InsecureCookies,
		},
	})
	if err != nil {
		return err
	}

	// Mis-wiring the platform pool to app_rw (or worse) is the single change
	// that would dissolve the whole isolation argument, and it produces NO
	// visible symptom at request time — every query would simply keep working.
	// So the role is checked rather than assumed, before a single request is
	// served. (PLATFORM_JWT_SECRET != JWT_SECRET is already enforced inside
	// config.Load, so it needs nothing here.)
	if err := assertRole(ctx, pool, "app_rw"); err != nil {
		return err
	}
	if err := assertRole(ctx, platformPool, "app_platform"); err != nil {
		return err
	}

	srv := &http.Server{
		Addr: cfg.Addr,
		Handler: server.New(server.Deps{
			Config: cfg, Pool: pool, Redis: rdb, Codec: codec, Store: store, Auth: handler,
			Media: mediaHandler, MediaCDNHost: cdnHost,
			Importer: importHandler, Exporter: exportHandler,
			Billing: billingHandler, InviteMailer: mailer,
			PlatformPool: platformPool, Platform: platformHandler,
		}),
		ReadHeaderTimeout: 5 * time.Second,
		ReadTimeout:       15 * time.Second,
		WriteTimeout:      30 * time.Second,
		IdleTimeout:       60 * time.Second,
	}

	errCh := make(chan error, 1)
	go func() {
		slog.Info("api: listening", "addr", cfg.Addr, "env", cfg.Env)
		if err := srv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
			errCh <- err
		}
	}()

	select {
	case err := <-errCh:
		return err
	case <-ctx.Done():
		slog.Info("api: shutting down")
	}

	shutdownCtx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	return srv.Shutdown(shutdownCtx)
}

// assertRole refuses to boot against a pool connected as the wrong role. A
// mis-wired pool is the one bug that silently removes the whole isolation
// argument, so it is checked rather than assumed. Mirrors cmd/platformctl.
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
