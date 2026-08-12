// Command api serves the HTTP API.
package main

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/hibiken/asynq"
	"github.com/redis/go-redis/v9"

	"github.com/escape/e-commerce-api/auth"
	"github.com/escape/e-commerce-api/billing"
	"github.com/escape/e-commerce-api/db"
	"github.com/escape/e-commerce-api/exporter"
	"github.com/escape/e-commerce-api/importer"
	"github.com/escape/e-commerce-api/internal/config"
	"github.com/escape/e-commerce-api/internal/objstore"
	"github.com/escape/e-commerce-api/internal/server"
	"github.com/escape/e-commerce-api/media"
	"github.com/escape/e-commerce-api/plan"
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
	cfg, err := config.Load()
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
		storage, err := media.NewStorage(media.StorageConfig(cfg.Storage))
		if err != nil {
			return err
		}
		mediaHandler = media.NewHandler(media.NewStore(pool), storage,
			media.NewIntents(rdb), asynqClient, web.NewLimiter(rdb))
		cdnHost = storage.CDNHost()

		// CSV gets its own object-storage client and its own presign path. Six
		// of media's seven policy knobs differ and its pending/->promote step
		// does not apply, so only the generic S3 mechanics are shared, through
		// internal/objstore.
		objects, err := objstore.New(objstore.Config{
			Bucket: cfg.Storage.Bucket, Region: cfg.Storage.Region,
			Endpoint: cfg.Storage.Endpoint, AccessKey: cfg.Storage.AccessKey,
			SecretKey: cfg.Storage.SecretKey, PathStyle: cfg.Storage.PathStyle,
			SSE: cfg.Storage.SSE,
		})
		if err != nil {
			return err
		}
		slots := importer.NewSlots(rdb)
		limiter := web.NewLimiter(rdb)
		importHandler = importer.NewHandler(importer.NewStore(pool), objects,
			importer.NewIntents(rdb), slots, asynqClient, limiter)
		exportHandler = exporter.NewHandler(exporter.NewStore(pool), objects,
			slots, asynqClient, limiter)
	}

	// Billing is optional in the same way: an empty STRIPE_SECRET_KEY leaves
	// the routes — including the public webhook — unmounted. The price map is
	// validated HERE, at startup, so a missing price id is a failed deploy
	// rather than a failed checkout at 2am.
	var billingHandler *billing.Handler
	if cfg.Stripe.SecretKey != "" {
		client, err := billing.NewClient(cfg.Stripe.SecretKey)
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
		billingHandler = billing.NewHandler(
			billing.NewStore(pool, prices, cfg.PastDueGrace), client, prices,
			billing.Config{
				AppBaseURL:     cfg.AppBaseURL,
				WebhookSecrets: cfg.Stripe.WebhookSecrets,
				OrgRateLimit:   cfg.Stripe.OrgRateLimit,
			}, web.NewLimiter(rdb))
	}

	srv := &http.Server{
		Addr: cfg.Addr,
		Handler: server.New(server.Deps{
			Config: cfg, Pool: pool, Redis: rdb, Codec: codec, Store: store, Auth: handler,
			Media: mediaHandler, MediaCDNHost: cdnHost,
			Importer: importHandler, Exporter: exportHandler,
			Billing: billingHandler, InviteMailer: mailer,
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
