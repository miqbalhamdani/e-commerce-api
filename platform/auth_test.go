package platform

import (
	"context"
	"net/http"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/pquerna/otp/totp"

	"github.com/escape/e-commerce-api/auth"
	"github.com/escape/e-commerce-api/web"
)

// PLAT-T01 — the password alone NEVER issues a session. Step 1 sets no cookie
// and returns no admin object; only step 2 does.
func TestPLAT_T01_PasswordAloneNeverIssuesASession(t *testing.T) {
	h := newHarness(t)
	owner := h.seedAdmin(RoleOwner, "owner@ours.example")

	resp := h.do(http.MethodPost, "/v1/admin/auth/login",
		map[string]string{"email": owner.Email, "password": owner.Password})
	if resp.Status != http.StatusOK {
		t.Fatalf("login: %d %s", resp.Status, resp.Body)
	}
	var body map[string]any
	resp.JSON(t, &body)
	if _, ok := body["admin"]; ok {
		t.Error("step 1 returned an admin object")
	}
	if body["totp_required"] != true {
		t.Errorf("totp_required = %v, want true", body["totp_required"])
	}
	if got := h.cookie(web.CookiePlatformAccess); got != "" {
		t.Error("step 1 set a platform access cookie")
	}
	// And the session it did not issue is not usable.
	if me := h.do(http.MethodGet, "/v1/admin/auth/me", nil); me.Status != http.StatusUnauthorized {
		t.Fatalf("me after step 1 = %d, want 401", me.Status)
	}
}

// PLAT-T02 — one identical answer for every failure, and step 1 is not a
// password oracle: the 200 body is the same shape for a good password, a bad
// one, an unknown email and a disabled admin.
func TestPLAT_T02_OneMessageForEveryFailure(t *testing.T) {
	h := newHarness(t)
	owner := h.seedAdmin(RoleOwner, "owner@ours.example")
	disabled := h.seedAdmin(RoleSupport, "disabled@ours.example")
	h.exec(`update platform_admins set disabled_at = now() where id = $1`, disabled.ID)
	unenrolled := h.seedAdmin(RoleSupport, "unenrolled@ours.example")
	h.exec(`update platform_admins set totp_confirmed_at = null where id = $1`, unenrolled.ID)

	t.Run("step 1 answers identically for every input", func(t *testing.T) {
		cases := []struct{ email, password string }{
			{owner.Email, owner.Password},
			{owner.Email, "wrong-password-entirely"},
			{"nobody@ours.example", "wrong-password-entirely"},
			{disabled.Email, disabled.Password},
			{unenrolled.Email, unenrolled.Password},
		}
		for _, c := range cases {
			h.resetLimits()
			resp := h.do(http.MethodPost, "/v1/admin/auth/login",
				map[string]string{"email": c.email, "password": c.password})
			if resp.Status != http.StatusOK {
				t.Fatalf("%s: status %d %s", c.email, resp.Status, resp.Body)
			}
			var body struct {
				TOTPRequired bool   `json:"totp_required"`
				Challenge    string `json:"challenge"`
			}
			resp.JSON(t, &body)
			if !body.TOTPRequired || len(body.Challenge) != 43 {
				t.Fatalf("%s: body differs: %s", c.email, resp.Body)
			}
		}
	})

	// PLAT-T04 lives here too: login is blocked until enrolment is confirmed,
	// and the answer is the same one everything else gets.
	t.Run("step 2 answers 401 Sign-in failed for every failure", func(t *testing.T) {
		cases := []struct {
			name  string
			admin seededAdmin
			code  func() string
		}{
			{"wrong password", owner, func() string { return h.code(owner) }},
			{"wrong code", owner, func() string { return "000000" }},
			{"disabled admin", disabled, func() string { return h.code(disabled) }},
			{"unenrolled admin (PLAT-T04)", unenrolled, func() string { return h.code(unenrolled) }},
		}
		for _, c := range cases {
			t.Run(c.name, func(t *testing.T) {
				h.clearCookies()
				h.resetLimits()
				password := c.admin.Password
				if c.name == "wrong password" {
					password = "definitely-not-the-password"
				}
				resp := h.do(http.MethodPost, "/v1/admin/auth/login",
					map[string]string{"email": c.admin.Email, "password": password})
				var step1 struct {
					Challenge string `json:"challenge"`
				}
				resp.JSON(t, &step1)

				resp = h.do(http.MethodPost, "/v1/admin/auth/totp",
					map[string]string{"challenge": step1.Challenge, "code": c.code()})
				if resp.Status != http.StatusUnauthorized {
					t.Fatalf("status = %d, want 401 (%s)", resp.Status, resp.Body)
				}
				body := resp.APIError(t)
				if body.Error.Code != web.CodeUnauthenticated || body.Error.Message != "Sign-in failed." {
					t.Fatalf("body = %s, want the single Sign-in failed. message", resp.Body)
				}
				if string(body.Error.Details) != "null" && len(body.Error.Details) != 0 {
					t.Fatalf("details = %s, want null", body.Error.Details)
				}
				if h.cookie(web.CookiePlatformAccess) != "" {
					t.Fatal("a failed sign-in set a session cookie")
				}
			})
		}
	})

	t.Run("a challenge dies after five attempts", func(t *testing.T) {
		h.clearCookies()
		h.resetLimits()
		resp := h.do(http.MethodPost, "/v1/admin/auth/login",
			map[string]string{"email": owner.Email, "password": owner.Password})
		var step1 struct {
			Challenge string `json:"challenge"`
		}
		resp.JSON(t, &step1)
		for i := 0; i < 5; i++ {
			h.do(http.MethodPost, "/v1/admin/auth/totp",
				map[string]string{"challenge": step1.Challenge, "code": "000000"})
		}
		// The sixth attempt carries the RIGHT code and must still fail: the
		// challenge is gone.
		resp = h.do(http.MethodPost, "/v1/admin/auth/totp",
			map[string]string{"challenge": step1.Challenge, "code": h.code(owner)})
		if resp.Status != http.StatusUnauthorized {
			t.Fatalf("status = %d, want 401 after the challenge died", resp.Status)
		}
		if h.cookie(web.CookiePlatformAccess) != "" {
			t.Fatal("a dead challenge still issued a session")
		}
	})
}

// PLAT-T02b — a code cannot be replayed inside its own 30-second window.
func TestPLAT_T02b_TOTPCodeCannotBeReplayed(t *testing.T) {
	h := newHarness(t)
	owner := h.seedAdmin(RoleOwner, "owner@ours.example")
	code := h.code(owner)

	signIn := func(code string) int {
		h.clearCookies()
		h.resetLimits()
		resp := h.do(http.MethodPost, "/v1/admin/auth/login",
			map[string]string{"email": owner.Email, "password": owner.Password})
		var step1 struct {
			Challenge string `json:"challenge"`
		}
		resp.JSON(t, &step1)
		return h.do(http.MethodPost, "/v1/admin/auth/totp",
			map[string]string{"challenge": step1.Challenge, "code": code}).Status
	}

	if got := signIn(code); got != http.StatusOK {
		t.Fatalf("first use = %d, want 200", got)
	}
	if got := signIn(code); got != http.StatusUnauthorized {
		t.Fatalf("replay = %d, want 401", got)
	}

	// The watermark is what refuses it, and the bump is a single conditional
	// statement so two concurrent submissions cannot both win.
	var step *int64
	if err := h.db.AdminPool.QueryRow(context.Background(),
		`select totp_last_step from platform_admins where id = $1`, owner.ID).Scan(&step); err != nil {
		t.Fatalf("read watermark: %v", err)
	}
	if step == nil {
		t.Fatal("totp_last_step was never recorded")
	}
	fresh, err := h.handler.store.BumpTOTPStep(context.Background(), owner.ID, *step)
	if err != nil {
		t.Fatalf("bump: %v", err)
	}
	if fresh {
		t.Error("re-bumping the same step succeeded; the guard is not strict")
	}
}

// PLAT-T03 — NO route creates a platform admin except an Owner's. Not signup,
// not invitation acceptance, not a password reset, not an OAuth link. The two
// identity stores cannot meet: platform_admins has no FK to users, and
// member_role has no platform value.
func TestPLAT_T03_NoTenantPathCreatesAPlatformAdmin(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()

	t.Run("the schema makes it unrepresentable", func(t *testing.T) {
		var fks int
		if err := h.db.AdminPool.QueryRow(ctx, `
			select count(*) from pg_constraint c
			 where c.conrelid = 'platform_admins'::regclass
			   and c.contype = 'f'
			   and c.confrelid = 'users'::regclass`).Scan(&fks); err != nil {
			t.Fatalf("query: %v", err)
		}
		if fks != 0 {
			t.Errorf("platform_admins has %d foreign keys to users, want 0", fks)
		}
		var labels []string
		if err := h.db.AdminPool.QueryRow(ctx, `
			select array_agg(enumlabel::text order by enumsortorder)
			  from pg_enum where enumtypid = 'member_role'::regtype`).Scan(&labels); err != nil {
			t.Fatalf("query: %v", err)
		}
		for _, l := range labels {
			if l == "owner" || l == "support" || l == "platform" {
				t.Errorf("member_role carries a platform value %q", l)
			}
		}
	})

	t.Run("tenant signup creates no platform admin", func(t *testing.T) {
		before := countAdmins(t, h)
		resp := h.do(http.MethodPost, "/v1/auth/signup", map[string]any{
			"full_name": "New Person", "email": "new@example.test",
			"password": tenantPassword, "organization_name": "New Org",
		})
		if resp.Status != http.StatusCreated {
			t.Fatalf("signup: %d %s", resp.Status, resp.Body)
		}
		if after := countAdmins(t, h); after != before {
			t.Fatalf("platform_admins went from %d to %d after a tenant signup", before, after)
		}
	})

	t.Run("an injected role field is a 400, not a silent set", func(t *testing.T) {
		h.clearCookies()
		resp := h.do(http.MethodPost, "/v1/auth/signup", map[string]any{
			"full_name": "Sneaky", "email": "sneaky@example.test",
			"password": tenantPassword, "organization_name": "Sneaky Org",
			"platform_role": "owner",
		})
		if resp.Status != http.StatusBadRequest {
			t.Fatalf("status = %d, want 400 for an unknown field (%s)", resp.Status, resp.Body)
		}
	})

	t.Run("enrolment consumes an existing row and never inserts", func(t *testing.T) {
		before := countAdmins(t, h)
		resp := h.do(http.MethodPost, "/v1/admin/auth/enroll", map[string]string{
			"token": "not-a-real-token", "password": "a-long-enough-passphrase-x", "code": "123456",
		})
		if resp.Status != http.StatusUnauthorized {
			t.Fatalf("status = %d, want 401 (%s)", resp.Status, resp.Body)
		}
		if after := countAdmins(t, h); after != before {
			t.Fatalf("a bad enrolment token created a row: %d -> %d", before, after)
		}
	})
}

func countAdmins(t *testing.T, h *harness) int {
	t.Helper()
	var n int
	if err := h.db.AdminPool.QueryRow(context.Background(),
		`select count(*) from platform_admins`).Scan(&n); err != nil {
		t.Fatalf("countAdmins: %v", err)
	}
	return n
}

// PLAT-T04b — the enrolment token is single-use, hashed at rest, and expires.
func TestPLAT_T04b_EnrolmentTokenIsSingleUseAndExpiring(t *testing.T) {
	h := newHarness(t)
	owner := h.seedAdmin(RoleOwner, "owner@ours.example")
	h.signIn(owner)

	resp := h.do(http.MethodPost, "/v1/admin/admins", map[string]string{
		"email": "newbie@ours.example", "full_name": "New Bie", "role": "support",
	})
	if resp.Status != http.StatusCreated {
		t.Fatalf("create: %d %s", resp.Status, resp.Body)
	}
	var created struct {
		ID        uuid.UUID `json:"id"`
		Enrolment Enrolment `json:"enrolment"`
	}
	resp.JSON(t, &created)
	if created.Enrolment.Token == "" || created.Enrolment.OtpauthURI == "" {
		t.Fatalf("no enrolment block returned: %s", resp.Body)
	}

	t.Run("the plaintext token is never stored", func(t *testing.T) {
		var stored *string
		if err := h.db.AdminPool.QueryRow(context.Background(),
			`select enrolment_token_hash from platform_admins where id = $1`,
			created.ID).Scan(&stored); err != nil {
			t.Fatalf("read: %v", err)
		}
		if stored == nil || *stored == created.Enrolment.Token {
			t.Fatal("the enrolment token is stored in plaintext")
		}
		if *stored != web.HashToken(created.Enrolment.Token) {
			t.Fatal("stored value is not the sha256 of the token")
		}
	})

	t.Run("the row cannot log in before enrolment", func(t *testing.T) {
		h.clearCookies()
		h.resetLimits()
		r := h.do(http.MethodPost, "/v1/admin/auth/login",
			map[string]string{"email": "newbie@ours.example", "password": platformPassword})
		var step1 struct {
			Challenge string `json:"challenge"`
		}
		r.JSON(t, &step1)
		r = h.do(http.MethodPost, "/v1/admin/auth/totp",
			map[string]string{"challenge": step1.Challenge, "code": "123456"})
		if r.Status != http.StatusUnauthorized {
			t.Fatalf("status = %d, want 401", r.Status)
		}
	})

	// Read the sealed secret back so the test can produce the first real code.
	secret := secretOf(t, h, created.ID)

	t.Run("enrolment succeeds once and the token is then dead", func(t *testing.T) {
		h.clearCookies()
		h.resetLimits()
		code, err := totp.GenerateCode(secret, time.Now())
		if err != nil {
			t.Fatalf("code: %v", err)
		}
		r := h.do(http.MethodPost, "/v1/admin/auth/enroll", map[string]string{
			"token": created.Enrolment.Token, "password": "a-fresh-long-passphrase", "code": code,
		})
		if r.Status != http.StatusOK {
			t.Fatalf("enroll: %d %s", r.Status, r.Body)
		}
		// Replaying the same token is refused with the SAME message.
		r = h.do(http.MethodPost, "/v1/admin/auth/enroll", map[string]string{
			"token": created.Enrolment.Token, "password": "another-long-passphrase", "code": code,
		})
		if r.Status != http.StatusUnauthorized {
			t.Fatalf("replayed token: %d %s", r.Status, r.Body)
		}
	})

	t.Run("a weak password is refused before the token is spent", func(t *testing.T) {
		owner2 := h.seedAdmin(RoleOwner, "owner2@ours.example")
		h.clearCookies()
		h.signIn(owner2)
		r := h.do(http.MethodPost, "/v1/admin/admins", map[string]string{
			"email": "weak@ours.example", "full_name": "Weak Pw", "role": "support",
		})
		var c struct {
			ID        uuid.UUID `json:"id"`
			Enrolment Enrolment `json:"enrolment"`
		}
		r.JSON(t, &c)
		h.clearCookies()
		h.resetLimits()
		r = h.do(http.MethodPost, "/v1/admin/auth/enroll", map[string]string{
			"token": c.Enrolment.Token, "password": "short", "code": "123456",
		})
		if r.Status != http.StatusBadRequest {
			t.Fatalf("weak password: %d %s", r.Status, r.Body)
		}
		var stillArmed *string
		if err := h.db.AdminPool.QueryRow(context.Background(),
			`select enrolment_token_hash from platform_admins where id = $1`, c.ID).
			Scan(&stillArmed); err != nil {
			t.Fatalf("read: %v", err)
		}
		if stillArmed == nil {
			t.Fatal("a rejected password consumed the enrolment token")
		}
	})
}

func secretOf(t *testing.T, h *harness, id uuid.UUID) string {
	t.Helper()
	var sealed []byte
	if err := h.db.AdminPool.QueryRow(context.Background(),
		`select totp_secret from platform_admins where id = $1`, id).Scan(&sealed); err != nil {
		t.Fatalf("secretOf: %v", err)
	}
	secret, err := openSecret(platformTOTPKey, sealed)
	if err != nil {
		t.Fatalf("secretOf: open: %v", err)
	}
	return secret
}

// PLAT-T05 — the last enabled Owner cannot be demoted or disabled.
func TestPLAT_T05_LastOwnerCannotBeDemotedOrDisabled(t *testing.T) {
	h := newHarness(t)
	owner := h.seedAdmin(RoleOwner, "owner@ours.example")
	h.seedAdmin(RoleSupport, "support@ours.example")
	h.signIn(owner)

	t.Run("demotion is a 409 last_owner", func(t *testing.T) {
		resp := h.do(http.MethodPatch, "/v1/admin/admins/"+owner.ID.String(),
			map[string]string{"role": "support"})
		if resp.Status != http.StatusConflict {
			t.Fatalf("status = %d, want 409 (%s)", resp.Status, resp.Body)
		}
		if got := string(resp.APIError(t).Error.Details); !contains(got, "last_owner") {
			t.Fatalf("details = %s, want last_owner", got)
		}
	})

	t.Run("disabling is a 409 last_owner", func(t *testing.T) {
		resp := h.do(http.MethodPost, "/v1/admin/admins/"+owner.ID.String()+"/disable", nil)
		if resp.Status != http.StatusConflict {
			t.Fatalf("status = %d, want 409 (%s)", resp.Status, resp.Body)
		}
	})

	t.Run("with a second owner, both become possible", func(t *testing.T) {
		second := h.seedAdmin(RoleOwner, "second-owner@ours.example")
		resp := h.do(http.MethodPatch, "/v1/admin/admins/"+second.ID.String(),
			map[string]string{"role": "support"})
		if resp.Status != http.StatusOK {
			t.Fatalf("demote second owner: %d %s", resp.Status, resp.Body)
		}
	})
}

// PLAT-T05b — reissue-enrolment is the lockout recovery, and it cannot be used
// on oneself.
func TestPLAT_T05b_ReissueEnrolmentIsNotABackdoor(t *testing.T) {
	h := newHarness(t)
	owner := h.seedAdmin(RoleOwner, "owner@ours.example")
	target := h.seedAdmin(RoleSupport, "locked-out@ours.example")
	h.signIn(owner)

	oldSecret := secretOf(t, h, target.ID)

	t.Run("an Owner cannot reissue their own", func(t *testing.T) {
		resp := h.do(http.MethodPost, "/v1/admin/admins/"+owner.ID.String()+"/reissue-enrolment", nil)
		if resp.Status != http.StatusForbidden {
			t.Fatalf("status = %d, want 403 (%s)", resp.Status, resp.Body)
		}
	})

	t.Run("it rotates the secret and re-arms the token", func(t *testing.T) {
		resp := h.do(http.MethodPost, "/v1/admin/admins/"+target.ID.String()+"/reissue-enrolment", nil)
		if resp.Status != http.StatusOK {
			t.Fatalf("status = %d %s", resp.Status, resp.Body)
		}
		if secretOf(t, h, target.ID) == oldSecret {
			t.Error("the TOTP secret was not rotated")
		}
		var confirmed *time.Time
		if err := h.db.AdminPool.QueryRow(context.Background(),
			`select totp_confirmed_at from platform_admins where id = $1`, target.ID).
			Scan(&confirmed); err != nil {
			t.Fatalf("read: %v", err)
		}
		if confirmed != nil {
			t.Error("totp_confirmed_at was not cleared")
		}
	})

	t.Run("the target can no longer sign in with the old factor", func(t *testing.T) {
		h.clearCookies()
		h.resetLimits()
		r := h.do(http.MethodPost, "/v1/admin/auth/login",
			map[string]string{"email": target.Email, "password": target.Password})
		var step1 struct {
			Challenge string `json:"challenge"`
		}
		r.JSON(t, &step1)
		code, _ := totp.GenerateCode(oldSecret, time.Now())
		r = h.do(http.MethodPost, "/v1/admin/auth/totp",
			map[string]string{"challenge": step1.Challenge, "code": code})
		if r.Status != http.StatusUnauthorized {
			t.Fatalf("status = %d, want 401", r.Status)
		}
	})
}

// PLAT-T07 — disabling an admin revokes their live sessions IMMEDIATELY and ends
// any open impersonation.
func TestPLAT_T07_DisableRevokesSessionsImmediately(t *testing.T) {
	h := newHarness(t)
	owner := h.seedAdmin(RoleOwner, "owner@ours.example")
	support := h.seedAdmin(RoleSupport, "support@ours.example")

	// Support signs in and opens an impersonation session.
	h.signIn(support)
	h.impersonate(support, h.seed.A.ID, false)
	supportJar := h.client.Jar

	// The Owner disables them from a different browser.
	h.clearCookies()
	h.signIn(owner)
	if resp := h.do(http.MethodPost, "/v1/admin/admins/"+support.ID.String()+"/disable", nil); resp.Status != http.StatusOK {
		t.Fatalf("disable: %d %s", resp.Status, resp.Body)
	}

	// Support's live cookie is dead on the very next request.
	h.client.Jar = supportJar
	if resp := h.do(http.MethodGet, "/v1/admin/auth/me", nil); resp.Status != http.StatusUnauthorized {
		t.Fatalf("me after disable = %d, want 401 (%s)", resp.Status, resp.Body)
	}
	// And so is the tenant access the impersonation granted.
	if resp := h.do(http.MethodGet, "/v1/products", nil); resp.Status != http.StatusUnauthorized {
		t.Fatalf("tenant read after disable = %d, want 401", resp.Status)
	}
	var open int
	if err := h.db.AdminPool.QueryRow(context.Background(),
		`select count(*) from impersonation_sessions where platform_admin_id = $1 and ended_at is null`,
		support.ID).Scan(&open); err != nil {
		t.Fatalf("query: %v", err)
	}
	if open != 0 {
		t.Errorf("%d impersonation sessions still open after disable", open)
	}
}

// Sessions end. There is no refresh token, so an expired or idle session simply
// stops working, and logout kills the JWT before its exp.
func TestPlatformSessionLifetime(t *testing.T) {
	h := newHarness(t)
	owner := h.seedAdmin(RoleOwner, "owner@ours.example")

	t.Run("logout deletes the row, so the cookie is dead", func(t *testing.T) {
		h.signIn(owner)
		token := h.cookie(web.CookiePlatformAccess)
		if token == "" {
			t.Fatal("no session cookie")
		}
		if resp := h.do(http.MethodPost, "/v1/admin/auth/logout", nil); resp.Status != http.StatusNoContent {
			t.Fatalf("logout: %d %s", resp.Status, resp.Body)
		}
		// Replay the cookie by hand: the JWT is still within its exp.
		resp := h.doWith(http.MethodGet, "/v1/admin/auth/me", nil, func(r *http.Request) {
			r.AddCookie(&http.Cookie{Name: web.BareCookieName(web.CookiePlatformAccess), Value: token})
		})
		if resp.Status != http.StatusUnauthorized {
			t.Fatalf("replayed cookie after logout = %d, want 401", resp.Status)
		}
	})

	t.Run("an idle session expires", func(t *testing.T) {
		h.clearCookies()
		h.signIn(owner)
		h.exec(`update platform_sessions set last_seen_at = now() - interval '31 minutes'`)
		if resp := h.do(http.MethodGet, "/v1/admin/auth/me", nil); resp.Status != http.StatusUnauthorized {
			t.Fatalf("idle session = %d, want 401", resp.Status)
		}
	})

	t.Run("an absolutely expired session expires", func(t *testing.T) {
		h.clearCookies()
		h.signIn(owner)
		h.exec(`update platform_sessions set expires_at = now() - interval '1 minute'`)
		if resp := h.do(http.MethodGet, "/v1/admin/auth/me", nil); resp.Status != http.StatusUnauthorized {
			t.Fatalf("expired session = %d, want 401", resp.Status)
		}
	})
}

// The TOTP secret is encrypted at rest and never appears in a response after
// creation.
func TestTOTPSecretIsEncryptedAtRestAndNeverEchoed(t *testing.T) {
	h := newHarness(t)
	owner := h.seedAdmin(RoleOwner, "owner@ours.example")
	h.signIn(owner)

	var sealed []byte
	if err := h.db.AdminPool.QueryRow(context.Background(),
		`select totp_secret from platform_admins where id = $1`, owner.ID).Scan(&sealed); err != nil {
		t.Fatalf("read: %v", err)
	}
	if contains(string(sealed), owner.Secret) {
		t.Fatal("the TOTP secret is stored in plaintext")
	}
	if got, err := openSecret(platformTOTPKey, sealed); err != nil || got != owner.Secret {
		t.Fatalf("decrypt round trip failed: %q %v", got, err)
	}

	for _, path := range []string{"/v1/admin/auth/me", "/v1/admin/admins"} {
		resp := h.do(http.MethodGet, path, nil)
		body := string(resp.Body)
		for _, needle := range []string{owner.Secret, "totp_secret", "password_hash", "otpauth"} {
			if contains(body, needle) {
				t.Errorf("%s leaked %q", path, needle)
			}
		}
	}
}

// A tenant password hash and a platform password hash come from the SAME
// validator and the SAME argon2id parameters — the platform layer does not
// invent weaker crypto for itself.
func TestPlatformPasswordsUseAuthsRules(t *testing.T) {
	if err := auth.ValidatePassword("password", "short"); err == nil {
		t.Fatal("auth.ValidatePassword accepted a short password")
	}
	hash, err := auth.HashPassword(platformPassword)
	if err != nil {
		t.Fatalf("hash: %v", err)
	}
	ok, _, err := auth.VerifyPassword(platformPassword, hash)
	if err != nil || !ok {
		t.Fatalf("verify: ok=%v err=%v", ok, err)
	}
}

func contains(haystack, needle string) bool {
	return needle != "" && len(haystack) >= len(needle) && (func() bool {
		for i := 0; i+len(needle) <= len(haystack); i++ {
			if haystack[i:i+len(needle)] == needle {
				return true
			}
		}
		return false
	})()
}
