package platform

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/pquerna/otp/totp"

	"github.com/escape/e-commerce-api/auth"
)

const seedPassword = "correct-horse-battery-staple"

// TestSeedOwnerRefusesOutsideDevelopment is the whole reason this command is
// allowed to exist at all. It takes no database on purpose: the env guard must
// fire before the pool is ever touched, so a nil pool proves the ordering.
func TestSeedOwnerRefusesOutsideDevelopment(t *testing.T) {
	for _, env := range []string{"production", "staging", "", "Development", "dev"} {
		_, _, err := SeedOwner(context.Background(), nil, BootstrapConfig{
			Email: "ops@example.test", FullName: "Ops", TOTPKey: platformTOTPKey,
		}, env, seedPassword)
		if !errors.Is(err, ErrSeedInProduction) {
			t.Fatalf("APP_ENV=%q: got %v, want ErrSeedInProduction", env, err)
		}
	}
}

// TestSeedOwnerRejectsWeakPassword keeps the seeder on auth's password rules. A
// seeder that accepted "short" would hide a weak-password bug until staging.
func TestSeedOwnerRejectsWeakPassword(t *testing.T) {
	_, _, err := SeedOwner(context.Background(), nil, BootstrapConfig{
		Email: "ops@example.test", FullName: "Ops", TOTPKey: platformTOTPKey,
	}, "development", "short")
	if err == nil {
		t.Fatal("a weak password was accepted")
	}
	if errors.Is(err, ErrSeedInProduction) {
		t.Fatal("failed on the env guard, not the password rules")
	}
}

// TestSeedOwnerRejectsUnloggableEmail covers a real miss: CreateOwner only
// NORMALISES the address, while POST /admin/auth/login VALIDATES it. Seeding
// `admin@localhost` therefore produced an Owner row that existed and could never
// sign in — the API answered invalid_email before it ever looked at the password.
func TestSeedOwnerRejectsUnloggableEmail(t *testing.T) {
	for _, email := range []string{"admin@localhost", "dev-owner@localhost", "not-an-email", ""} {
		_, _, err := SeedOwner(context.Background(), nil, BootstrapConfig{
			Email: email, FullName: "Ops", TOTPKey: platformTOTPKey,
		}, "development", seedPassword)
		if err == nil {
			t.Fatalf("email %q was accepted, but the login endpoint would refuse it", email)
		}
	}
	// The valid-address path is not asserted here: once validation passes,
	// SeedOwner proceeds to the database, and a nil pool would panic rather than
	// return. TestSeedOwnerLoggable covers it against a real pool.
}

// TestSeedOwnerLoggable is the payoff assertion: after seeding there is nothing
// left to enrol — the password verifies and a code from the printed secret is
// accepted by the same verify the login path uses.
func TestSeedOwnerLoggable(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()

	id, enrolment, err := SeedOwner(ctx, h.platform, BootstrapConfig{
		Email:      "seeded@example.test",
		FullName:   "Seeded Owner",
		TOTPIssuer: "Platform Test",
		TOTPKey:    platformTOTPKey,
	}, "development", seedPassword)
	if err != nil {
		t.Fatal(err)
	}

	admin, err := NewStore(h.platform, nil).AdminByID(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	if admin.Role != RoleOwner {
		t.Fatalf("role = %q, want owner", admin.Role)
	}
	if !admin.Enrolled {
		t.Fatal("Enrolled is false: the seeded admin still has to enrol, so the seeder saved nothing")
	}

	ok, _, err := auth.VerifyPassword(seedPassword, admin.passwordHash)
	if err != nil || !ok {
		t.Fatalf("the seeded password does not verify: ok=%v err=%v", ok, err)
	}

	// The printed secret must be the one sealed into the row, or the operator adds
	// a code to their authenticator that the server then rejects.
	sealed, err := openSecret(platformTOTPKey, admin.totpSecret)
	if err != nil {
		t.Fatal(err)
	}
	if sealed != enrolment.TOTPSecret {
		t.Fatal("the printed TOTP secret is not the one sealed into the row")
	}

	code, err := totp.GenerateCodeCustom(enrolment.TOTPSecret, time.Now(), totpOpts)
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := verifyTOTP(sealed, code, time.Now()); !ok {
		t.Fatal("a fresh code from the printed secret does not verify")
	}
	// Step 0 must not poison the replay watermark against the very first login.
	if admin.totpLastStep != nil && *admin.totpLastStep > 0 {
		t.Fatalf("totp_last_step = %d, want 0: the first real code would read as a replay",
			*admin.totpLastStep)
	}

	// The token is consumed, so the seeded admin cannot be silently re-enrolled
	// with a different password by anyone who scrolled back in the terminal.
	if enrolment.Token != "" {
		t.Fatal("a live enrolment token was returned; it should be consumed and cleared")
	}
}
