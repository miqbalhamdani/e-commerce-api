// Package config loads all runtime configuration from the environment.
// Secrets never have defaults.
package config

import (
	"bytes"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"regexp"
	"strconv"
	"strings"
	"time"
)

type Config struct {
	Env  string // development | staging | production
	Addr string

	DatabaseURL string
	RedisURL    string

	JWTSecret []byte
	JWTKeyID  string

	AllowedOrigins []string
	AppBaseURL     string // e.g. https://example.com — where OAuth redirects land

	GoogleClientID     string
	GoogleClientSecret string
	GoogleRedirectURL  string

	RateLimitUser int
	RateLimitIP   int
	RateLimitMail int

	PastDueGrace time.Duration

	// InsecureCookies drops the Secure attribute. Local development only; the
	// __Host- prefix will not work without it, so this is refused in production.
	InsecureCookies bool

	MailFrom string
	SMTPAddr string

	Storage  StorageConfig
	Stripe   StripeConfig
	Billing  BillingConfig
	Platform PlatformConfig
}

// PlatformConfig configures the platform-admin console.
//
// UNLIKE media and billing, NONE of this is optional for a binary that SERVES
// the console. In cmd/api an unset PLATFORM_DATABASE_URL REFUSES BOOT rather
// than quietly omitting the /admin routes: a console that is silently absent is
// how a deploy looks healthy while support has no tooling at all, and the
// absence is discovered during the incident that needed it.
//
// cmd/worker declares no Platform requirement, so these fields are parsed but
// not validated there and stay zero — it opens no platform pool and mounts no
// platform routes. See Requirements.
type PlatformConfig struct {
	// DatabaseURL is a SECOND pool, connected as app_platform. It is a separate
	// URL and not a separate schema because the isolation argument rests on the
	// connection's ROLE.
	DatabaseURL string
	// JWTSecret must differ from JWTSecret. Two independent failures are then
	// required for a tenant token to be accepted on /admin: a signature check
	// and an audience check.
	JWTSecret []byte
	JWTKeyID  string
	// TOTPKey is exactly 32 bytes: AES-256-GCM for totp_secret at rest.
	TOTPKey    []byte
	TOTPIssuer string

	SessionTTL   time.Duration // absolute
	IdleTTL      time.Duration
	EnrolmentTTL time.Duration
	// RateLimit is the per-admin ceiling on /admin/* (fails open, like its
	// tenant counterpart).
	RateLimit int
}

// BillingConfig selects the billing adapter.
//
// This is the switch that replaced "billing is on iff STRIPE_SECRET_KEY is
// set". Under `manual` the platform is free: GET /billing is still mounted (it
// is the endpoint that tells the client this deployment does not sell), while
// checkout, portal and the webhook are absent from the route table entirely.
type BillingConfig struct {
	// Provider is BILLING_PROVIDER. Empty means "manual".
	Provider string
}

// BillingProviderManual and BillingProviderStripe are the two adapters this
// build can construct. They mirror billing.ProviderManual / ProviderStripe;
// config must not import billing (config sits below every feature).
const (
	BillingProviderManual = "manual"
	BillingProviderStripe = "stripe"
)

// billingProviderPattern is the same control billing.NewProvider applies, and
// it is applied HERE too, deliberately: the provider name is concatenated into
// a route path, and a value like `*`, `{p}` or `../admin` would register a chi
// pattern rather than one exact literal segment. Validating in both places is
// defence in depth for the day a third adapter makes the name dynamic.
var billingProviderPattern = regexp.MustCompile(`^[a-z][a-z0-9_]{0,31}$`)

// StripeConfig configures the billing feature. An empty SecretKey disables
// billing: the routes are not mounted and the API still boots, exactly as an
// empty S3 bucket disables media. That keeps local development and every
// non-billing test suite free of a Stripe dependency.
//
// When SecretKey IS set, the rest is validated at startup and the process
// refuses to boot if a price id is missing. A missing price id discovered at 2am
// during a checkout is a worse failure than a failed deploy.
type StripeConfig struct {
	SecretKey string
	// WebhookSecrets is a comma-separated list so rotating the endpoint secret
	// is a deploy, not an outage: during the overlap both values verify.
	WebhookSecrets []string
	PriceStarter   string
	PricePro       string
	// OrgRateLimit is the per-organization ceiling on Stripe session creation.
	OrgRateLimit int
}

// StorageConfig configures object storage for the media feature. An empty
// Bucket disables media: the routes are not mounted and the API still boots,
// which keeps local development and the non-media test suites free of a MinIO
// dependency.
type StorageConfig struct {
	// Driver selects the blob driver. "" means "s3"; anything blob does not
	// know fails at startup rather than booting a driver nobody has run. The
	// field order of this struct matches blob.Config so the binaries can
	// convert between them.
	Driver    string
	Bucket    string
	Region    string
	Endpoint  string // empty = real AWS S3; set to the MinIO URL locally
	AccessKey string
	SecretKey string
	PathStyle bool
	// CDNBaseURL is the public origin promoted objects are served from. It is
	// also what populates category.AllowedImageHosts, so a category image_url
	// pointing at our own CDN validates.
	CDNBaseURL string
	// SSE is the server-side-encryption algorithm pinned into the presign
	// policy. Empty disables it (MinIO does not offer SSE-S3 out of the box).
	SSE        string
	PresignTTL time.Duration
}

// Requirements declares which configuration blocks the CALLING BINARY needs.
//
// There is still exactly one loader and one set of parsing rules: every
// variable below is read the same way for every binary. What Requirements
// selects is which blocks are VALIDATED, and a block that is required is
// validated exactly as strictly as it always was.
//
// This exists because config.Load is shared by three binaries with three
// different jobs. Demanding the platform block from cmd/worker — which opens no
// platform pool and mounts no platform routes — would put a live app_platform
// DSN and the platform signing secret into the secret store of a process that
// has no use for either, widening the blast radius of the platform credential.
// The whole platform layer rests on credential isolation between the tenant and
// platform surfaces; forcing the credential into every binary cuts against it.
//
// State the value as a literal at the call site so a reader of main.go can see
// what that binary needs without opening this file.
type Requirements struct {
	// Tenant covers DATABASE_URL, JWT_SECRET, ALLOWED_ORIGINS and the
	// production cookie guard — everything the tenant-facing API is built on.
	Tenant bool
	// Storage covers the S3_* block. It carries no startup validation today
	// (an empty S3_BUCKET disables media, and blob.OpenValidated rejects an
	// unknown driver at open time); it is declared so the call site states the
	// whole truth about what the binary reads.
	Storage bool
	// Billing covers BILLING_PROVIDER and, when the Stripe adapter is
	// selected, every STRIPE_* value it needs.
	Billing bool
	// Platform covers the PLATFORM_* block. Required by cmd/api and
	// cmd/platformctl; NOT by cmd/worker.
	Platform bool
}

// Load reads the environment and validates the blocks req names.
func Load(req Requirements) (Config, error) {
	cfg := Config{
		Env:            env("APP_ENV", "development"),
		Addr:           env("ADDR", ":8080"),
		DatabaseURL:    os.Getenv("DATABASE_URL"),
		RedisURL:       env("REDIS_URL", "redis://localhost:6379/0"),
		JWTKeyID:       env("JWT_KEY_ID", "v1"),
		AppBaseURL:     env("APP_BASE_URL", "http://localhost:3000"),
		AllowedOrigins: splitList(env("ALLOWED_ORIGINS", "http://localhost:3000")),

		GoogleClientID:     os.Getenv("GOOGLE_CLIENT_ID"),
		GoogleClientSecret: os.Getenv("GOOGLE_CLIENT_SECRET"),
		GoogleRedirectURL:  env("GOOGLE_REDIRECT_URL", "http://localhost:8080/v1/auth/google/callback"),

		RateLimitUser: envInt("RATE_LIMIT_USER_PER_MIN", 100),
		RateLimitIP:   envInt("RATE_LIMIT_IP_PER_MIN", 10),
		RateLimitMail: envInt("RATE_LIMIT_MAIL_PER_HOUR", 3),

		PastDueGrace: time.Duration(envInt("PAST_DUE_GRACE_DAYS", 7)) * 24 * time.Hour,

		MailFrom: env("MAIL_FROM", "no-reply@example.com"),
		SMTPAddr: env("SMTP_ADDR", "localhost:1025"),

		Storage: StorageConfig{
			Driver:     env("STORAGE_DRIVER", "s3"),
			Bucket:     os.Getenv("S3_BUCKET"),
			Region:     env("S3_REGION", "us-east-1"),
			Endpoint:   os.Getenv("S3_ENDPOINT"),
			AccessKey:  os.Getenv("S3_ACCESS_KEY_ID"),
			SecretKey:  os.Getenv("S3_SECRET_ACCESS_KEY"),
			PathStyle:  envBool("S3_PATH_STYLE", false),
			CDNBaseURL: os.Getenv("CDN_BASE_URL"),
			// envSet, not env: an explicitly EMPTY S3_SSE means "no server-side
			// encryption", which is the documented local setup because MinIO
			// ships without a KMS. `env` cannot express that — it treats empty
			// as unset and falls back to AES256, which made MinIO answer every
			// presigned upload with 501 NotImplemented while `.env` looked
			// correct. Found by the Playwright media suite.
			SSE:        envSet("S3_SSE", "AES256"),
			PresignTTL: time.Duration(envInt("S3_PRESIGN_TTL_SECONDS", 300)) * time.Second,
		},

		Stripe: StripeConfig{
			SecretKey:      os.Getenv("STRIPE_SECRET_KEY"),
			WebhookSecrets: splitList(os.Getenv("STRIPE_WEBHOOK_SECRET")),
			PriceStarter:   os.Getenv("STRIPE_PRICE_STARTER"),
			PricePro:       os.Getenv("STRIPE_PRICE_PRO"),
			OrgRateLimit:   envInt("RATE_LIMIT_BILLING_PER_ORG_MIN", 10),
		},

		Billing: BillingConfig{
			Provider: strings.TrimSpace(env("BILLING_PROVIDER", BillingProviderManual)),
		},

		Platform: PlatformConfig{
			DatabaseURL:  os.Getenv("PLATFORM_DATABASE_URL"),
			JWTKeyID:     env("PLATFORM_JWT_KEY_ID", "v1"),
			TOTPIssuer:   env("PLATFORM_TOTP_ISSUER", "Platform Console"),
			SessionTTL:   time.Duration(envInt("PLATFORM_SESSION_TTL_MINUTES", 480)) * time.Minute,
			IdleTTL:      time.Duration(envInt("PLATFORM_IDLE_TTL_MINUTES", 30)) * time.Minute,
			EnrolmentTTL: time.Duration(envInt("PLATFORM_ENROLMENT_TTL_HOURS", 48)) * time.Hour,
			RateLimit:    envInt("RATE_LIMIT_PLATFORM_PER_MIN", 100),
		},
	}

	cfg.Platform.JWTSecret = []byte(os.Getenv("PLATFORM_JWT_SECRET"))
	cfg.Platform.TOTPKey = []byte(os.Getenv("PLATFORM_TOTP_KEY"))
	cfg.JWTSecret = []byte(os.Getenv("JWT_SECRET"))
	cfg.InsecureCookies = envBool("INSECURE_COOKIES", cfg.Env == "development")

	var problems []string
	if req.Tenant {
		if cfg.DatabaseURL == "" {
			problems = append(problems, "DATABASE_URL is required")
		}
		if len(cfg.JWTSecret) < 32 {
			problems = append(problems, "JWT_SECRET must be at least 32 bytes")
		}
		if len(cfg.AllowedOrigins) == 0 {
			problems = append(problems, "ALLOWED_ORIGINS is required")
		}
		if cfg.Env == "production" && cfg.InsecureCookies {
			problems = append(problems, "INSECURE_COOKIES must be false in production")
		}
	}

	// The platform console FAILS LOUDLY for the binaries that serve it. Every
	// one of these is required; none of them falls back to a default and none of
	// them silently disables the console. See PlatformConfig's doc comment for
	// why this differs from media and billing.
	if req.Platform {
		if cfg.Platform.DatabaseURL == "" {
			problems = append(problems, "PLATFORM_DATABASE_URL is required (the platform console is not optional)")
		}
		if len(cfg.Platform.JWTSecret) < 32 {
			problems = append(problems, "PLATFORM_JWT_SECRET must be at least 32 bytes")
		}
		// A shared secret would let a token minted for one surface verify on the
		// other, leaving the audience claim as the only boundary. Two independent
		// failures are required, so the secrets must differ.
		if len(cfg.Platform.JWTSecret) > 0 && bytes.Equal(cfg.Platform.JWTSecret, cfg.JWTSecret) {
			problems = append(problems, "PLATFORM_JWT_SECRET must differ from JWT_SECRET")
		}
		if len(cfg.Platform.TOTPKey) != 32 {
			problems = append(problems, "PLATFORM_TOTP_KEY must be exactly 32 bytes (AES-256-GCM)")
		}
		if cfg.Platform.SessionTTL <= 0 || cfg.Platform.IdleTTL <= 0 || cfg.Platform.EnrolmentTTL <= 0 {
			problems = append(problems, "PLATFORM_SESSION_TTL_MINUTES / PLATFORM_IDLE_TTL_MINUTES / PLATFORM_ENROLMENT_TTL_HOURS must be positive")
		}
	}

	if req.Billing {
		// BILLING_PROVIDER. An unknown value REFUSES BOOT; it never falls back to
		// manual. A typo (`stipe`) must not quietly disable billing, and the name
		// reaches a route path, so it is validated against the pattern too.
		switch {
		case !billingProviderPattern.MatchString(cfg.Billing.Provider):
			problems = append(problems,
				"BILLING_PROVIDER must match ^[a-z][a-z0-9_]{0,31}$")
		case cfg.Billing.Provider != BillingProviderManual &&
			cfg.Billing.Provider != BillingProviderStripe:
			problems = append(problems, fmt.Sprintf(
				"BILLING_PROVIDER must be one of %q, %q (got %q)",
				BillingProviderManual, BillingProviderStripe, cfg.Billing.Provider))
		case cfg.Billing.Provider == BillingProviderStripe && cfg.Stripe.SecretKey == "":
			problems = append(problems, "STRIPE_SECRET_KEY is required when BILLING_PROVIDER=stripe")
		case cfg.Billing.Provider == BillingProviderManual && stripeConfigPresent(cfg.Stripe):
			// NOT a refusal. Leftover Stripe config in a .env must not brick a free
			// deployment; it is an operator-facing surprise, so it is logged once.
			slog.Warn("billing_stripe_config_ignored",
				"provider", cfg.Billing.Provider,
				"reason", "STRIPE_* variables are set but BILLING_PROVIDER is manual")
		}

		if cfg.Stripe.SecretKey != "" {
			// Billing is on. Everything it needs must be present now, not at the
			// first checkout.
			if len(cfg.Stripe.WebhookSecrets) == 0 {
				problems = append(problems, "STRIPE_WEBHOOK_SECRET is required when STRIPE_SECRET_KEY is set")
			}
			if cfg.Stripe.PriceStarter == "" {
				problems = append(problems, "STRIPE_PRICE_STARTER is required when STRIPE_SECRET_KEY is set")
			}
			if cfg.Stripe.PricePro == "" {
				problems = append(problems, "STRIPE_PRICE_PRO is required when STRIPE_SECRET_KEY is set")
			}
			if cfg.Env != "production" && !strings.HasPrefix(cfg.Stripe.SecretKey, "sk_test_") {
				problems = append(problems, "STRIPE_SECRET_KEY must be a test-mode key (sk_test_...) outside production")
			}
		}
	}
	if len(problems) > 0 {
		return cfg, fmt.Errorf("config: %s", strings.Join(problems, "; "))
	}
	return cfg, nil
}

// stripeConfigPresent reports whether any STRIPE_* variable carries a value.
func stripeConfigPresent(s StripeConfig) bool {
	return s.SecretKey != "" || len(s.WebhookSecrets) > 0 ||
		s.PriceStarter != "" || s.PricePro != ""
}

// ErrMissing is returned when a required variable is absent.
var ErrMissing = errors.New("config: missing required variable")

func env(key, def string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return def
}

// envSet is env for variables where an explicitly empty value is MEANINGFUL —
// "set to nothing" and "not set at all" are different answers. Use it for any
// setting whose empty value turns a feature off.
func envSet(key, def string) string {
	if v, ok := os.LookupEnv(key); ok {
		return v
	}
	return def
}

func envInt(key string, def int) int {
	if v := os.Getenv(key); v != "" {
		if n, err := strconv.Atoi(v); err == nil {
			return n
		}
	}
	return def
}

func envBool(key string, def bool) bool {
	if v := os.Getenv(key); v != "" {
		if b, err := strconv.ParseBool(v); err == nil {
			return b
		}
	}
	return def
}

func splitList(v string) []string {
	parts := strings.Split(v, ",")
	out := make([]string, 0, len(parts))
	for _, p := range parts {
		if p = strings.TrimSpace(p); p != "" {
			out = append(out, p)
		}
	}
	return out
}
