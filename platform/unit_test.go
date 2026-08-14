package platform

import (
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/pquerna/otp/totp"

	"github.com/escape/e-commerce-api/auth"
)

// The whole pure-unit budget for this feature is a dozen tests. Everything that
// touches a grant, a policy or a transaction is an integration test against real
// Postgres, because that is where the guarantees actually live.

func TestRoleValid(t *testing.T) {
	for _, tt := range []struct {
		in   Role
		want bool
	}{
		{RoleOwner, true}, {RoleSupport, true},
		{"admin", false}, {"", false}, {"OWNER", false}, {"owner ", false},
	} {
		if got := tt.in.Valid(); got != tt.want {
			t.Errorf("Role(%q).Valid() = %v, want %v", tt.in, got, tt.want)
		}
	}
}

// The TOTP secret is AES-256-GCM at rest. A wrong key must FAIL, not decrypt to
// garbage, and two seals of the same secret must differ (random nonce).
func TestTOTPSecretSealing(t *testing.T) {
	key := []byte("0123456789abcdef0123456789abcdef")
	other := []byte("fedcba9876543210fedcba9876543210")
	const secret = "JBSWY3DPEHPK3PXP"

	a, err := sealSecret(key, secret)
	if err != nil {
		t.Fatalf("seal: %v", err)
	}
	b, err := sealSecret(key, secret)
	if err != nil {
		t.Fatalf("seal: %v", err)
	}
	if string(a) == string(b) {
		t.Fatal("two seals of one secret are identical; the nonce is not random")
	}
	if strings.Contains(string(a), secret) {
		t.Fatal("the plaintext is visible in the ciphertext")
	}
	got, err := openSecret(key, a)
	if err != nil || got != secret {
		t.Fatalf("round trip: %q %v", got, err)
	}
	if _, err := openSecret(other, a); err == nil {
		t.Fatal("the wrong key decrypted the secret")
	}
	if _, err := openSecret(key, a[:4]); err == nil {
		t.Fatal("a truncated ciphertext decrypted")
	}
}

// verifyTOTP reports WHICH step matched, because a replay defence needs to know.
// Exactly ±1 step of skew is accepted, and no more.
func TestVerifyTOTPStepAndSkew(t *testing.T) {
	key, err := totp.Generate(totp.GenerateOpts{Issuer: "T", AccountName: "a@b.c"})
	if err != nil {
		t.Fatalf("generate: %v", err)
	}
	secret := key.Secret()
	now := time.Unix(1_700_000_000, 0)

	for _, tt := range []struct {
		name  string
		at    time.Time
		valid bool
	}{
		{"current step", now, true},
		{"one step back", now.Add(-30 * time.Second), true},
		{"one step forward", now.Add(30 * time.Second), true},
		{"two steps back", now.Add(-60 * time.Second), false},
		{"two steps forward", now.Add(60 * time.Second), false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			code, err := totp.GenerateCode(secret, tt.at)
			if err != nil {
				t.Fatalf("code: %v", err)
			}
			step, ok := verifyTOTP(secret, code, now)
			if ok != tt.valid {
				t.Fatalf("ok = %v, want %v", ok, tt.valid)
			}
			if ok && step != tt.at.Unix()/30 {
				t.Fatalf("step = %d, want %d", step, tt.at.Unix()/30)
			}
		})
	}

	if _, ok := verifyTOTP(secret, "000000", now); ok {
		t.Error("a fixed wrong code validated")
	}
}

// A newly created admin's password_hash is a sentinel NO password verifies
// against, and it costs the full argon2 verification so there is no early-exit
// timing signal.
func TestSentinelHashVerifiesAgainstNothing(t *testing.T) {
	h, err := randomSentinelHash()
	if err != nil {
		t.Fatalf("sentinel: %v", err)
	}
	for _, candidate := range []string{"", "password", platformPassword, h} {
		ok, _, err := auth.VerifyPassword(candidate, h)
		if err != nil {
			t.Fatalf("verify(%q): %v", candidate, err)
		}
		if ok {
			t.Fatalf("the sentinel accepted %q", candidate)
		}
	}
	other, _ := randomSentinelHash()
	if other == h {
		t.Fatal("two sentinels are identical")
	}
}

// The challenge is stored under the HASH of its value, so a Redis dump does not
// hand over live challenges.
func TestChallengeKeyIsHashed(t *testing.T) {
	raw, err := newToken()
	if err != nil {
		t.Fatalf("token: %v", err)
	}
	key := challengeKey(raw)
	if strings.Contains(key, raw) {
		t.Fatal("the challenge value appears in its own Redis key")
	}
	if !strings.HasPrefix(key, challengeKeyspace) {
		t.Fatalf("key = %q, want the %q prefix", key, challengeKeyspace)
	}
	if challengeKey(raw) != key {
		t.Fatal("the key is not deterministic")
	}
}

// The ?plan= filter comes from the EMBEDDED plans.json, never a hardcoded list.
func TestPlanCodesComeFromPlansJSON(t *testing.T) {
	codes := planCodes()
	if len(codes) < 3 {
		t.Fatalf("planCodes() = %v, want the catalogue", codes)
	}
	for _, want := range []string{"free", "starter", "pro"} {
		if !validEnum(want, codes) {
			t.Errorf("%q is missing from planCodes()", want)
		}
	}
	if validEnum("enterprise", codes) {
		t.Error("planCodes() accepted a plan that is not in plans.json")
	}
	if validEnum("", codes) {
		t.Error("planCodes() accepted the empty string")
	}
}

func TestSubscriptionStatusFilterIsClosed(t *testing.T) {
	for _, ok := range []string{"active", "past_due", "canceled", "trialing"} {
		if !validEnum(ok, subscriptionStatuses) {
			t.Errorf("%q should be a valid status filter", ok)
		}
	}
	for _, bad := range []string{"ACTIVE", "deleted", "", "active'; drop table--"} {
		if validEnum(bad, subscriptionStatuses) {
			t.Errorf("%q should not be a valid status filter", bad)
		}
	}
}

// AUD-T06's mechanism. before/after are built from typed structs, so this should
// be unreachable — it is the backstop that makes a future mistake loud.
func TestAuditRefusesCredentialShapedKeys(t *testing.T) {
	for _, bad := range []any{
		map[string]any{"totp_secret": "x"},
		map[string]any{"password_hash": "x"},
		map[string]any{"Token": "x"},
		map[string]any{"nested": map[string]any{"session_hash": "x"}},
		map[string]any{"list": []any{map[string]any{"enrolment_token": "x"}}},
	} {
		if _, err := encodeAudit(bad); err == nil {
			t.Errorf("encodeAudit accepted %v", bad)
		}
	}
	for _, good := range []any{
		nil,
		map[string]any{"plan": "pro", "status": "active"},
		map[string]any{"role": "support", "email": "ops@ours.example"},
		map[string]any{"counts": map[string]any{"products": 3}},
	} {
		if _, err := encodeAudit(good); err != nil {
			t.Errorf("encodeAudit rejected %v: %v", good, err)
		}
	}
}

// The operator block prints the token exactly once and says so.
func TestEnrolmentDescribe(t *testing.T) {
	e := Enrolment{
		Token:      "a-token-value",
		ExpiresAt:  time.Unix(1_700_000_000, 0).UTC(),
		OtpauthURI: "otpauth://totp/Platform:ops@ours.example?secret=X&issuer=Platform",
	}
	out := e.Describe(uuid.Nil, "ops@ours.example")
	if strings.Count(out, e.Token) != 1 {
		t.Errorf("the token appears %d times, want exactly 1", strings.Count(out, e.Token))
	}
	for _, want := range []string{"ONLY time", "ops@ours.example", e.OtpauthURI, "2023-11-14"} {
		if !strings.Contains(out, want) {
			t.Errorf("the operator block is missing %q:\n%s", want, out)
		}
	}
}

// The 60-minute ceiling and the reason floor are constants Go and the database
// agree on. The database is the authority (IMP-T03); this keeps Go from drifting.
func TestImpersonationConstantsMatchTheSchema(t *testing.T) {
	if MaxImpersonation != 60*time.Minute {
		t.Errorf("MaxImpersonation = %v, want 60m (imp_max_duration)", MaxImpersonation)
	}
	if MinReason != 3 || MaxReason != 500 {
		t.Errorf("reason bounds = %d..%d, want 3..500 (imp_reason_len)", MinReason, MaxReason)
	}
	if DeletionRetention != 30*24*time.Hour {
		t.Errorf("DeletionRetention = %v, want 30 days", DeletionRetention)
	}
	if MaxBulkOrgs != 200 {
		t.Errorf("MaxBulkOrgs = %d, want 200", MaxBulkOrgs)
	}
	if MaxSearchQuery != 100 {
		t.Errorf("MaxSearchQuery = %d, want 100", MaxSearchQuery)
	}
}

// MutatingActions is what AUD-T01 enumerates over. If an action constant exists
// that nothing audits, the enumeration is a lie — so the list is checked against
// the constants themselves.
func TestMutatingActionsCoverEveryStateChangingConstant(t *testing.T) {
	stateChanging := []string{
		ActionOrgSuspend, ActionOrgUnsuspend, ActionOrgDelete,
		ActionPlanAssign, ActionFeatureToggle, ActionFeatureBulk,
		ActionAdminCreate, ActionAdminRoleChange, ActionAdminDisable,
		ActionEnrolmentReissued,
		ActionImpersonateStart, ActionImpersonateEsc, ActionImpersonateEnd,
	}
	if len(MutatingActions) != len(stateChanging) {
		t.Fatalf("MutatingActions has %d entries, want %d", len(MutatingActions), len(stateChanging))
	}
	index := map[string]bool{}
	for _, a := range MutatingActions {
		if index[a] {
			t.Errorf("%q appears twice in MutatingActions", a)
		}
		index[a] = true
	}
	for _, a := range stateChanging {
		if !index[a] {
			t.Errorf("%q is a state-changing action but is not in MutatingActions", a)
		}
	}
	// Read-only and funnel actions must NOT be in it: AUD-T01 would then demand
	// an entry for something that legitimately produces none.
	for _, a := range []string{ActionOrgView, ActionLoginAttempt, ActionLogin, ActionLogout} {
		if index[a] {
			t.Errorf("%q is not a state change and must not be in MutatingActions", a)
		}
	}
}
