package platform

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/escape/e-commerce-api/auth"
	"github.com/escape/e-commerce-api/web"
)

// BootstrapConfig is what CreateOwner needs.
type BootstrapConfig struct {
	Email      string
	FullName   string
	TOTPIssuer string
	TOTPKey    []byte
	// EnrolmentTTL bounds the printed token.
	EnrolmentTTL time.Duration
	// AllowExisting permits a second bootstrap. It additionally REQUIRES an
	// existing enabled Owner, so it can never be used to quietly mint a second
	// first-Owner on a database that has none.
	AllowExisting bool
}

// ErrAdminsExist is returned when platform_admins is not empty and
// AllowExisting was not set.
var ErrAdminsExist = errors.New("platform: platform_admins already has rows; pass --allow-existing")

// ErrNoOwner is returned when --allow-existing was passed but no enabled Owner
// exists to authorise it.
var ErrNoOwner = errors.New("platform: --allow-existing requires an existing enabled owner")

// CreateOwner is the first-Owner bootstrap.
//
// It SEEDS NO CREDENTIAL. There is no default password in the migration, the
// compose file or the test fixtures: the row is created unable to log in, and
// the enrolment token plus the otpauth:// URI are printed to stdout ONCE, by the
// caller. Nothing is written to a log or an env file.
//
// It writes an admin.bootstrap audit entry with platform_admin_id NULL, because
// at that moment there is no acting admin.
func CreateOwner(ctx context.Context, pool *pgxpool.Pool, cfg BootstrapConfig) (uuid.UUID, Enrolment, error) {
	if len(cfg.TOTPKey) != 32 {
		return uuid.Nil, Enrolment{}, errors.New("platform: PLATFORM_TOTP_KEY must be exactly 32 bytes")
	}
	email := auth.NormalizeEmail(cfg.Email)
	if email == "" || cfg.FullName == "" {
		return uuid.Nil, Enrolment{}, errors.New("platform: --email and --name are required")
	}
	if cfg.EnrolmentTTL <= 0 {
		cfg.EnrolmentTTL = 48 * time.Hour
	}

	secret, uri, err := newTOTPSecret(cfg.TOTPIssuer, email)
	if err != nil {
		return uuid.Nil, Enrolment{}, err
	}
	sealed, err := sealSecret(cfg.TOTPKey, secret)
	if err != nil {
		return uuid.Nil, Enrolment{}, err
	}
	token, err := newToken()
	if err != nil {
		return uuid.Nil, Enrolment{}, err
	}
	expires := time.Now().Add(cfg.EnrolmentTTL).UTC()
	sentinel, err := randomSentinelHash()
	if err != nil {
		return uuid.Nil, Enrolment{}, err
	}
	tokenHash := hashToken(token)

	id, err := withTx(ctx, pool, func(tx pgx.Tx) (uuid.UUID, error) {
		var existing int
		if err := tx.QueryRow(ctx, `select count(*) from platform_admins`).Scan(&existing); err != nil {
			return uuid.Nil, err
		}
		if existing > 0 {
			if !cfg.AllowExisting {
				return uuid.Nil, ErrAdminsExist
			}
			var owners int
			if err := tx.QueryRow(ctx,
				`select count(*) from platform_admins
				  where role = 'owner' and disabled_at is null and totp_confirmed_at is not null`).
				Scan(&owners); err != nil {
				return uuid.Nil, err
			}
			if owners == 0 {
				return uuid.Nil, ErrNoOwner
			}
		}
		var id uuid.UUID
		if err := tx.QueryRow(ctx, `
			insert into platform_admins
			    (email, password_hash, full_name, role, totp_secret,
			     enrolment_token_hash, enrolment_expires_at)
			values ($1::citext, $2, $3, 'owner', $4, $5, $6)
			returning id`,
			email, sentinel, cfg.FullName, sealed, tokenHash, expires).Scan(&id); err != nil {
			return uuid.Nil, err
		}
		return id, insertAudit(ctx, tx, AuditEntry{
			AdminID: nil, Email: email, Action: ActionBootstrap,
			TargetTyp: "platform_admin", TargetID: &id,
			Reason: "operator bootstrap via platformctl",
			After:  map[string]any{"role": string(RoleOwner), "email": email},
		})
	})
	if err != nil {
		return uuid.Nil, Enrolment{}, err
	}
	return id, Enrolment{Token: token, ExpiresAt: expires, OtpauthURI: uri}, nil
}

// ErrSeedInProduction is returned when SeedOwner is called with a non-development
// APP_ENV. It is a hard stop, not a warning.
var ErrSeedInProduction = errors.New(
	"platform: seed-owner is a DEVELOPMENT-ONLY command and APP_ENV is not \"development\"; " +
		"use create-owner plus the enrolment flow, which never puts a known password in a shell history")

// SeedOwner is create-owner with the enrolment round-trip collapsed: it creates
// the Owner and immediately completes enrolment with a password YOU supply, so a
// local admin is loggable in one command instead of a browser visit inside a 48h
// window.
//
// It exists ONLY for local development, and it is the one path in this package
// that writes a caller-known password. Two consequences, both deliberate:
//
//   - It refuses to run unless cfg.Env == "development" (ErrSeedInProduction).
//     There is no override flag; a flag would be the thing someone sets in CI.
//   - It still returns the otpauth:// URI, and login still demands a TOTP code.
//     Seeding a bypass for the second factor would make the dev environment
//     stop exercising the auth design the console actually ships (PLAT-T03).
//
// The password is validated by auth's rules, unchanged — a seeder that accepted
// "password" would let a weak-password bug hide until staging.
func SeedOwner(ctx context.Context, pool *pgxpool.Pool, cfg BootstrapConfig, env, password string) (uuid.UUID, Enrolment, error) {
	if env != "development" {
		return uuid.Nil, Enrolment{}, ErrSeedInProduction
	}
	if err := auth.ValidatePassword("password", password); err != nil {
		return uuid.Nil, Enrolment{}, err
	}
	// The SAME validator POST /admin/auth/login runs on its own input, reused
	// rather than re-stated. CreateOwner only normalises the address, so without
	// this a seeder can mint an admin that the login endpoint then rejects as
	// invalid_email — a row that exists and can never sign in. `dev@localhost`
	// is exactly that case: no TLD, accepted by the insert, refused at login.
	if err := web.Validate(&struct {
		Email string `validate:"required,email,max=254"`
	}{Email: auth.NormalizeEmail(cfg.Email)}); err != nil {
		return uuid.Nil, Enrolment{}, fmt.Errorf(
			"--email %q is not an address the login endpoint will accept "+
				"(it needs a real domain, e.g. dev-owner@example.test): %w", cfg.Email, err)
	}

	id, enrolment, err := CreateOwner(ctx, pool, cfg)
	if err != nil {
		return uuid.Nil, Enrolment{}, err
	}

	secret, err := secretFromOtpauth(enrolment.OtpauthURI)
	if err != nil {
		return uuid.Nil, Enrolment{}, err
	}
	hash, err := auth.HashPassword(password)
	if err != nil {
		return uuid.Nil, Enrolment{}, err
	}
	// Step 0 leaves the replay watermark below every real code, so the first
	// login is not rejected as a replay of a code that was never used. Consuming
	// the token here is what makes the printed one dead on arrival — the seeded
	// admin is enrolled, so there is nothing left to enrol.
	if _, err := NewStore(pool, nil).CompleteEnrolment(ctx, hashToken(enrolment.Token), hash, 0); err != nil {
		return uuid.Nil, Enrolment{}, fmt.Errorf("complete enrolment: %w", err)
	}
	enrolment.Token = ""
	return id, Enrolment{OtpauthURI: enrolment.OtpauthURI, TOTPSecret: secret}, nil
}

// secretFromOtpauth pulls the base32 secret back out of the URI so the seeder can
// print it for manual entry in an authenticator that will not take a URI.
func secretFromOtpauth(uri string) (string, error) {
	u, err := url.Parse(uri)
	if err != nil {
		return "", fmt.Errorf("platform: parse otpauth URI: %w", err)
	}
	secret := u.Query().Get("secret")
	if secret == "" {
		return "", errors.New("platform: otpauth URI carries no secret")
	}
	return secret, nil
}

// DescribeSeed renders the seeded-Owner block. Unlike Describe there is no
// enrolment token, because enrolment is already complete.
func (e Enrolment) DescribeSeed(id uuid.UUID, email, password string) string {
	return fmt.Sprintf(`Platform Owner seeded and enrolled (development only).

  id:            %s
  email:         %s
  password:      %s
  TOTP secret:   %s
  otpauth URI:   %s

Add the secret to an authenticator, then sign in at /admin/login: email and
password first, then the six-digit code. TOTP is NOT bypassed — a dev
environment that skips it stops testing the login the console ships.
`, id, email, password, e.TOTPSecret, e.OtpauthURI)
}

// hashToken is web.HashToken; named locally so the bootstrap path reads the same
// as the HTTP path.
func hashToken(t string) string { return web.HashToken(t) }

// Describe renders the operator-facing block. It is printed to STDOUT, once.
func (e Enrolment) Describe(id uuid.UUID, email string) string {
	return fmt.Sprintf(`Platform Owner created.

  id:            %s
  email:         %s
  enrolment token: %s
  expires:       %s
  otpauth URI:   %s

This is the ONLY time these values are shown. Nothing has been written to a log
or an env file. Complete enrolment at POST /v1/admin/auth/enroll with the token,
a password and the first six-digit code.
`, id, email, e.Token, e.ExpiresAt.Format(time.RFC3339), e.OtpauthURI)
}
