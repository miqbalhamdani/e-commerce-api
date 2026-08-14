package config

import (
	"strings"
	"testing"
)

// baseEnv is the minimum that lets Load get as far as the billing checks.
// reqAPI is cmd/api's declaration: every block, platform included.
var reqAPI = Requirements{Tenant: true, Storage: true, Billing: true, Platform: true}

// reqWorker and reqPlatformctl mirror cmd/worker and cmd/platformctl.
var (
	reqWorker      = Requirements{Tenant: true, Storage: true, Billing: true}
	reqPlatformctl = Requirements{Platform: true}
)

func baseEnv(t *testing.T) {
	t.Helper()
	t.Setenv("DATABASE_URL", "postgres://localhost/test")
	t.Setenv("JWT_SECRET", "0123456789abcdef0123456789abcdef")
	t.Setenv("ALLOWED_ORIGINS", "http://localhost:3000")
	// The platform console is NOT optional for cmd/api (see PlatformConfig):
	// every one of these is required for Load(reqAPI) to succeed at all, so the
	// billing tests below need them set before they can reach a billing problem.
	t.Setenv("PLATFORM_DATABASE_URL", "postgres://app_platform@localhost/test")
	t.Setenv("PLATFORM_JWT_SECRET", "fedcba9876543210fedcba9876543210")
	t.Setenv("PLATFORM_TOTP_KEY", "0123456789abcdef0123456789abcdef")
	// Clear anything the ambient shell might carry.
	for _, k := range []string{
		"BILLING_PROVIDER", "STRIPE_SECRET_KEY", "STRIPE_WEBHOOK_SECRET",
		"STRIPE_PRICE_STARTER", "STRIPE_PRICE_PRO",
	} {
		t.Setenv(k, "")
	}
}

// A free deployment boots with no Stripe configuration at all. This is the
// property the STRIPE_SECRET_KEY gate used to break.
func TestBillingDefaultsToManualAndBootsWithNoStripeConfig(t *testing.T) {
	baseEnv(t)
	cfg, err := Load(reqAPI)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if cfg.Billing.Provider != BillingProviderManual {
		t.Fatalf("Billing.Provider = %q, want manual", cfg.Billing.Provider)
	}
}

// An unknown or unsafe BILLING_PROVIDER REFUSES BOOT. It must never fall back
// to manual: a typo must not quietly disable billing, and the name is
// concatenated into a route path, so a chi pattern must never reach the router.
func TestUnknownBillingProviderRefusesBoot(t *testing.T) {
	for _, name := range []string{
		"stipe", "paddle", "Manual", "MANUAL", "{p}", "*", "../admin",
		"billing/webhooks", "1stripe", "st-ripe",
	} {
		t.Run(name, func(t *testing.T) {
			baseEnv(t)
			t.Setenv("BILLING_PROVIDER", name)
			cfg, err := Load(reqAPI)
			if err == nil {
				t.Fatalf("Load accepted BILLING_PROVIDER=%q", name)
			}
			if !strings.Contains(err.Error(), "BILLING_PROVIDER") {
				t.Fatalf("Load error does not name BILLING_PROVIDER: %v", err)
			}
			if cfg.Billing.Provider == BillingProviderManual {
				t.Fatal("a rejected value fell back to manual")
			}
		})
	}
}

func TestStripeProviderRequiresItsSecretKey(t *testing.T) {
	baseEnv(t)
	t.Setenv("BILLING_PROVIDER", BillingProviderStripe)
	if _, err := Load(reqAPI); err == nil {
		t.Fatal("BILLING_PROVIDER=stripe booted with no STRIPE_SECRET_KEY")
	}

	// With the key set, the four pre-existing Stripe checks still apply,
	// unchanged.
	t.Setenv("STRIPE_SECRET_KEY", "sk_test_x")
	if _, err := Load(reqAPI); err == nil {
		t.Fatal("BILLING_PROVIDER=stripe booted with no webhook secret or price ids")
	}
	t.Setenv("STRIPE_WEBHOOK_SECRET", "whsec_x")
	t.Setenv("STRIPE_PRICE_STARTER", "price_s")
	t.Setenv("STRIPE_PRICE_PRO", "price_p")
	cfg, err := Load(reqAPI)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if cfg.Billing.Provider != BillingProviderStripe {
		t.Fatalf("Billing.Provider = %q", cfg.Billing.Provider)
	}

	// The production guard is untouched.
	t.Setenv("APP_ENV", "production")
	t.Setenv("INSECURE_COOKIES", "false")
	t.Setenv("STRIPE_SECRET_KEY", "sk_live_x")
	if _, err := Load(reqAPI); err != nil {
		t.Fatalf("a live key in production must be allowed: %v", err)
	}
	t.Setenv("APP_ENV", "staging")
	if _, err := Load(reqAPI); err == nil {
		t.Fatal("a live key outside production must be refused")
	}
}

// Leftover Stripe config under manual is a WARNING, not a refusal: it must not
// brick a free deployment.
func TestLeftoverStripeConfigUnderManualStillBoots(t *testing.T) {
	baseEnv(t)
	t.Setenv("BILLING_PROVIDER", BillingProviderManual)
	t.Setenv("STRIPE_SECRET_KEY", "sk_test_leftover")
	t.Setenv("STRIPE_WEBHOOK_SECRET", "whsec_leftover")
	t.Setenv("STRIPE_PRICE_STARTER", "price_s")
	t.Setenv("STRIPE_PRICE_PRO", "price_p")
	cfg, err := Load(reqAPI)
	if err != nil {
		t.Fatalf("leftover STRIPE_* config bricked a free boot: %v", err)
	}
	if cfg.Billing.Provider != BillingProviderManual {
		t.Fatalf("Billing.Provider = %q", cfg.Billing.Provider)
	}
}

// The platform console fails LOUDLY. A deployment that forgets
// PLATFORM_DATABASE_URL must refuse to boot rather than come up healthy with the
// /admin routes silently absent — the absence would otherwise be discovered
// during the incident that needed the console.
func TestPlatformConsoleIsNotOptional(t *testing.T) {
	for _, tt := range []struct {
		name string
		key  string
		val  string
		want string
	}{
		{"database url", "PLATFORM_DATABASE_URL", "", "PLATFORM_DATABASE_URL"},
		{"jwt secret", "PLATFORM_JWT_SECRET", "", "PLATFORM_JWT_SECRET"},
		{"jwt secret too short", "PLATFORM_JWT_SECRET", "short", "at least 32 bytes"},
		{"totp key", "PLATFORM_TOTP_KEY", "", "exactly 32 bytes"},
		{"totp key wrong length", "PLATFORM_TOTP_KEY", "0123456789abcdef", "exactly 32 bytes"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			baseEnv(t)
			t.Setenv(tt.key, tt.val)
			_, err := Load(reqAPI)
			if err == nil {
				t.Fatalf("Load(reqAPI) succeeded with %s=%q", tt.key, tt.val)
			}
			if !strings.Contains(err.Error(), tt.want) {
				t.Fatalf("err = %v, want it to mention %q", err, tt.want)
			}
		})
	}
}

// cmd/worker opens no platform pool and mounts no platform routes. Demanding
// PLATFORM_* from it would put a live app_platform DSN and the platform signing
// secret into the secret store of a process that has no use for either, which
// cuts against the credential isolation the whole platform layer rests on.
func TestWorkerLoadsWithNoPlatformBlock(t *testing.T) {
	baseEnv(t)
	for _, k := range []string{
		"PLATFORM_DATABASE_URL", "PLATFORM_JWT_SECRET", "PLATFORM_TOTP_KEY",
	} {
		t.Setenv(k, "")
	}
	cfg, err := Load(reqWorker)
	if err != nil {
		t.Fatalf("cmd/worker refused to boot without the platform block: %v", err)
	}
	// The fields are parsed but unvalidated, and stay zero.
	if cfg.Platform.DatabaseURL != "" || len(cfg.Platform.JWTSecret) != 0 {
		t.Fatal("worker config carries platform credentials")
	}
	// The tenant and billing blocks it DOES declare are still enforced.
	t.Setenv("DATABASE_URL", "")
	if _, err := Load(reqWorker); err == nil {
		t.Fatal("cmd/worker booted with no DATABASE_URL")
	}
}

// cmd/platformctl is the mirror image: it touches the platform database and
// nothing else, so no tenant secret, bucket or billing adapter is required.
func TestPlatformctlLoadsWithNoTenantBlock(t *testing.T) {
	baseEnv(t)
	for _, k := range []string{"DATABASE_URL", "JWT_SECRET", "ALLOWED_ORIGINS"} {
		t.Setenv(k, "")
	}
	if _, err := Load(reqPlatformctl); err != nil {
		t.Fatalf("cmd/platformctl refused to boot without tenant config: %v", err)
	}
	// Its own block is still validated exactly as strictly.
	t.Setenv("PLATFORM_TOTP_KEY", "too-short")
	if _, err := Load(reqPlatformctl); err == nil {
		t.Fatal("cmd/platformctl booted with a malformed PLATFORM_TOTP_KEY")
	}
}

// Sharing the signing secret would leave the audience claim as the ONLY thing
// separating the two surfaces. Two independent failures are required.
func TestPlatformJWTSecretMustDifferFromTenantSecret(t *testing.T) {
	baseEnv(t)
	t.Setenv("PLATFORM_JWT_SECRET", "0123456789abcdef0123456789abcdef") // == JWT_SECRET
	_, err := Load(reqAPI)
	if err == nil || !strings.Contains(err.Error(), "must differ from JWT_SECRET") {
		t.Fatalf("err = %v, want a refusal naming JWT_SECRET", err)
	}
}
