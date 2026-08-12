// Package config loads all runtime configuration from the environment.
// Secrets never have defaults.
package config

import (
	"errors"
	"fmt"
	"os"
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

	Storage StorageConfig
	Stripe  StripeConfig
}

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

func Load() (Config, error) {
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
	}

	cfg.JWTSecret = []byte(os.Getenv("JWT_SECRET"))
	cfg.InsecureCookies = envBool("INSECURE_COOKIES", cfg.Env == "development")

	var problems []string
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
	if len(problems) > 0 {
		return cfg, fmt.Errorf("config: %s", strings.Join(problems, "; "))
	}
	return cfg, nil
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
