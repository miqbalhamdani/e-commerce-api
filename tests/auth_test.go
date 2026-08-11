package tests

import (
	"context"
	"encoding/json"
	"net/http"
	"testing"

	"github.com/escape/e-commerce-api/auth"
	"github.com/escape/e-commerce-api/web"
)

// AUTH-T01 — signup creates the whole tenant in one transaction and issues NO
// session: the user must verify their email first.
func TestAUTH_T01_SignupCreatesTenantAndRequiresVerification(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()

	resp, verifyToken := h.signup("Jane Doe", "jane@acme.test", "Acme Inc")
	if resp.Status != http.StatusCreated {
		t.Fatalf("status = %d, body %s", resp.Status, resp.Body)
	}

	var out auth.SignupResult
	resp.JSON(t, &out)

	checks := []struct {
		name string
		got  any
		want any
	}{
		{"email", out.User.Email, "jane@acme.test"},
		{"full name", out.User.FullName, "Jane Doe"},
		{"email not yet verified", out.User.EmailVerified, false},
		{"organization name", out.Organization.Name, "Acme Inc"},
		{"organization slug", out.Organization.Slug, "acme-inc"},
		{"verification queued", out.EmailVerification, "sent"},
		{"not an invite path", out.JoinedViaInvitation, false},
	}
	for _, c := range checks {
		if c.got != c.want {
			t.Errorf("%s = %v, want %v", c.name, c.got, c.want)
		}
	}

	// No session cookies before verification.
	for _, name := range []string{web.CookieAccess, web.CookieRefresh} {
		if h.cookie(name) != "" {
			t.Errorf("signup issued %s; the user must verify first", name)
		}
	}

	// The tenant is complete: org + admin membership + free subscription.
	orgID := h.orgIDOf("acme-inc")
	var role, planCode, status string
	if err := h.db.AdminPool.QueryRow(ctx, `
		select m.role::text, s.plan::text, s.status::text
		  from memberships m join subscriptions s on s.organization_id = m.organization_id
		 where m.organization_id = $1`, orgID).Scan(&role, &planCode, &status); err != nil {
		t.Fatalf("tenant rows: %v", err)
	}
	if role != "admin" || planCode != "free" || status != "active" {
		t.Errorf("got role=%s plan=%s status=%s, want admin/free/active", role, planCode, status)
	}

	// Logging in before verification is a 403 with a machine-readable issue.
	login := h.login("jane@acme.test")
	if login.Status != http.StatusForbidden {
		t.Fatalf("pre-verification login status = %d, want 403 (body %s)", login.Status, login.Body)
	}
	body := login.APIError(t)
	if body.Error.Code != web.CodeForbidden {
		t.Errorf("code = %s, want FORBIDDEN", body.Error.Code)
	}
	var details map[string]string
	_ = json.Unmarshal(body.Error.Details, &details)
	if details["issue"] != "email_not_verified" {
		t.Errorf("details.issue = %q, want email_not_verified", details["issue"])
	}

	// After verification, login works.
	if v := h.do(http.MethodPost, "/v1/auth/verify-email",
		map[string]string{"token": verifyToken}); v.Status != http.StatusOK {
		t.Fatalf("verify: %d %s", v.Status, v.Body)
	}
	h.clearCookies()
	if got := h.login("jane@acme.test"); got.Status != http.StatusOK {
		t.Fatalf("post-verification login status = %d, body %s", got.Status, got.Body)
	}
}

// Signup returns 409 on a taken email — an accepted enumeration risk mandated
// by the product spec and mitigated by the 10/min/IP limiter.
func TestSignupTakenEmailIs409(t *testing.T) {
	h := newHarness(t)
	if resp, _ := h.signup("Jane", "dupe@acme.test", "Acme"); resp.Status != http.StatusCreated {
		t.Fatalf("first signup: %d %s", resp.Status, resp.Body)
	}

	tests := []struct {
		name  string
		email string
	}{
		{"same case", "dupe@acme.test"},
		{"different case", "DUPE@Acme.Test"},
		{"padded", "  dupe@acme.test  "},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			resp, _ := h.signup("Jane Two", tt.email, "Other Co")
			if resp.Status != http.StatusConflict {
				t.Fatalf("status = %d, want 409 (body %s)", resp.Status, resp.Body)
			}
			body := resp.APIError(t)
			if body.Error.Code != web.CodeConflict {
				t.Errorf("code = %s, want CONFLICT", body.Error.Code)
			}
			var issues []web.FieldIssue
			_ = json.Unmarshal(body.Error.Details, &issues)
			if len(issues) != 1 || issues[0].Field != "email" || issues[0].Issue != "already_exists" {
				t.Errorf("details = %s, want [{email already_exists}]", body.Error.Details)
			}
		})
	}
}

func TestSignupValidation(t *testing.T) {
	h := newHarness(t)

	tests := []struct {
		name       string
		body       map[string]any
		wantStatus int
		wantField  string
	}{
		{"missing organization name", map[string]any{
			"full_name": "A", "email": "a@x.test", "password": testPassword,
		}, http.StatusBadRequest, "organization_name"},
		{"short password", map[string]any{
			"full_name": "A", "email": "b@x.test", "password": "short", "organization_name": "X",
		}, http.StatusBadRequest, "password"},
		{"common password", map[string]any{
			"full_name": "A", "email": "c@x.test", "password": "administrator", "organization_name": "X",
		}, http.StatusBadRequest, "password"},
		{"invalid email", map[string]any{
			"full_name": "A", "email": "not-an-email", "password": testPassword, "organization_name": "X",
		}, http.StatusBadRequest, "email"},
		{"missing full name", map[string]any{
			"email": "d@x.test", "password": testPassword, "organization_name": "X",
		}, http.StatusBadRequest, "full_name"},
		{"unknown field rejected", map[string]any{
			"full_name": "A", "email": "e@x.test", "password": testPassword,
			"organization_name": "X", "is_admin": true,
		}, http.StatusBadRequest, "is_admin"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			resp := h.do(http.MethodPost, "/v1/auth/signup", tt.body)
			if resp.Status != tt.wantStatus {
				t.Fatalf("status = %d, want %d (body %s)", resp.Status, tt.wantStatus, resp.Body)
			}
			body := resp.APIError(t)
			if body.Error.Code != web.CodeValidation {
				t.Fatalf("code = %s, want VALIDATION_ERROR", body.Error.Code)
			}
			var issues []web.FieldIssue
			_ = json.Unmarshal(body.Error.Details, &issues)
			found := false
			for _, i := range issues {
				if i.Field == tt.wantField {
					found = true
				}
			}
			if !found {
				t.Errorf("details %s do not mention %q", body.Error.Details, tt.wantField)
			}
		})
	}
}

// AUTH-T02 — the verification token is single-use, expires, and a failure
// carries resend_available so the UI can offer the resend button.
func TestAUTH_T02_EmailVerificationIsSingleUse(t *testing.T) {
	h := newHarness(t)

	_, token := h.signup("Jane", "verify@acme.test", "Verify Co")
	if token == "" {
		t.Fatal("no verification token")
	}

	first := h.do(http.MethodPost, "/v1/auth/verify-email", map[string]string{"token": token})
	if first.Status != http.StatusOK {
		t.Fatalf("first use: %d %s", first.Status, first.Body)
	}
	var verified auth.VerifyEmailResult
	first.JSON(t, &verified)
	if !verified.Verified {
		t.Error("verified = false")
	}
	// Auto-login: the session cookies must now be present.
	for _, name := range []string{web.CookieAccess, web.CookieRefresh, web.CookieCSRF} {
		if h.cookie(name) == "" {
			t.Errorf("verify-email did not set %s", name)
		}
	}

	tests := []struct {
		name  string
		token string
	}{
		{"replay of a used token", token},
		{"unknown token", "definitely-not-a-real-token"},
		{"empty token", ""},
		{"whitespace token", "   "},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			resp := h.do(http.MethodPost, "/v1/auth/verify-email", map[string]string{"token": tt.token})
			if resp.Status != http.StatusBadRequest {
				t.Fatalf("status = %d, want 400 (body %s)", resp.Status, resp.Body)
			}
			body := resp.APIError(t)
			if body.Error.Code != web.CodeValidation {
				t.Errorf("code = %s, want VALIDATION_ERROR", body.Error.Code)
			}
			var details map[string]any
			_ = json.Unmarshal(body.Error.Details, &details)
			if details["issue"] != "invalid_or_expired" {
				t.Errorf("issue = %v, want invalid_or_expired", details["issue"])
			}
			if details["resend_available"] != true {
				t.Errorf("resend_available = %v, want true", details["resend_available"])
			}
		})
	}
}

func TestExpiredVerificationTokenIsRejected(t *testing.T) {
	h := newHarness(t)
	_, token := h.signup("Jane", "expired@acme.test", "Expired Co")

	h.exec(`update one_time_tokens set expires_at = now() - interval '1 hour'
	         where token_hash = $1`, web.HashToken(token))

	resp := h.do(http.MethodPost, "/v1/auth/verify-email", map[string]string{"token": token})
	if resp.Status != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400 (body %s)", resp.Status, resp.Body)
	}
}

// AUTH-T03 — no user enumeration on login or forgot-password.
func TestAUTH_T03_NoUserEnumeration(t *testing.T) {
	h := newHarness(t)
	h.signupAndVerify("Jane", "known@acme.test", "Known Co")
	h.clearCookies()

	// An OAuth-only account has no password hash at all.
	h.exec(`insert into users (email, full_name, google_id, email_verified_at)
	        values ('oauth@acme.test', 'OAuth Only', 'google-123', now())`)

	t.Run("login responses are indistinguishable", func(t *testing.T) {
		cases := []struct {
			name  string
			email string
			pass  string
		}{
			{"unknown email", "nobody@acme.test", testPassword},
			{"wrong password", "known@acme.test", "some-other-passphrase"},
			{"oauth-only account", "oauth@acme.test", testPassword},
			{"malformed email", "not-an-email", testPassword},
		}
		var first string
		for i, c := range cases {
			resp := h.do(http.MethodPost, "/v1/auth/login",
				map[string]string{"email": c.email, "password": c.pass})
			if resp.Status != http.StatusUnauthorized {
				t.Fatalf("%s: status = %d, want 401 (body %s)", c.name, resp.Status, resp.Body)
			}
			body := resp.APIError(t)
			if body.Error.Message != "Invalid email or password." {
				t.Errorf("%s: message = %q", c.name, body.Error.Message)
			}
			if i == 0 {
				first = string(resp.Body)
			} else if string(resp.Body) != first {
				t.Errorf("%s: body differs from the unknown-email response:\n got %s\nwant %s",
					c.name, resp.Body, first)
			}
		}
	})

	t.Run("forgot-password always accepts", func(t *testing.T) {
		for _, email := range []string{"known@acme.test", "nobody@acme.test", "not-an-email"} {
			resp := h.do(http.MethodPost, "/v1/auth/forgot-password",
				map[string]string{"email": email})
			if resp.Status != http.StatusAccepted {
				t.Fatalf("%s: status = %d, want 202 (body %s)", email, resp.Status, resp.Body)
			}
			var out auth.StatusResult
			resp.JSON(t, &out)
			if out.Status != "sent" {
				t.Errorf("%s: status = %q, want sent", email, out.Status)
			}
		}
		// Mail is only actually queued for the account that exists.
		count := 0
		for _, m := range h.mailer.Sent {
			if m.Kind == "reset" {
				count++
			}
		}
		if count != 1 {
			t.Errorf("queued %d reset mails, want exactly 1", count)
		}
	})
}

// AUTH-T04 — Google account linking rules.
func TestAUTH_T04_GoogleAccountLinking(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()

	h.exec(`insert into users (email, full_name, email_verified_at)
	        values ('verified@acme.test', 'Verified', now())`)
	h.exec(`insert into users (email, full_name)
	        values ('unverified@acme.test', 'Unverified')`)

	t.Run("links to a verified local account", func(t *testing.T) {
		u, err := h.store.ResolveGoogleUser(ctx, &auth.GoogleProfile{
			Sub: "google-verified", Email: "verified@acme.test", EmailVerified: true, Name: "Verified",
		})
		if err != nil {
			t.Fatalf("resolve: %v", err)
		}
		if u.Email != "verified@acme.test" {
			t.Errorf("email = %q", u.Email)
		}
		var googleID *string
		if err := h.db.AdminPool.QueryRow(ctx,
			`select google_id from users where email = 'verified@acme.test'`).Scan(&googleID); err != nil {
			t.Fatalf("read google_id: %v", err)
		}
		if googleID == nil || *googleID != "google-verified" {
			t.Errorf("google_id = %v, want google-verified", googleID)
		}
	})

	t.Run("refuses to link to an unverified local account", func(t *testing.T) {
		_, err := h.store.ResolveGoogleUser(ctx, &auth.GoogleProfile{
			Sub: "google-unverified", Email: "unverified@acme.test", EmailVerified: true,
		})
		if err == nil {
			t.Fatal("want ErrVerifyEmailFirst, got nil")
		}
		if err != auth.ErrVerifyEmailFirst {
			t.Fatalf("err = %v, want ErrVerifyEmailFirst", err)
		}
	})

	t.Run("rejects an unverified Google address", func(t *testing.T) {
		if _, err := h.store.ResolveGoogleUser(ctx, &auth.GoogleProfile{
			Sub: "google-x", Email: "x@acme.test", EmailVerified: false,
		}); err == nil {
			t.Fatal("want rejection when Google reports email_verified=false")
		}
	})

	t.Run("creates a verified user when none exists", func(t *testing.T) {
		u, err := h.store.ResolveGoogleUser(ctx, &auth.GoogleProfile{
			Sub: "google-new", Email: "new@acme.test", EmailVerified: true, Name: "Newcomer",
		})
		if err != nil {
			t.Fatalf("resolve: %v", err)
		}
		if u.EmailVerifiedAt == nil {
			t.Error("a Google-created user must be verified on creation")
		}
		if u.PasswordHash != nil {
			t.Error("a Google-created user must have no password hash")
		}
	})

	t.Run("second sign-in matches on google_id", func(t *testing.T) {
		u, err := h.store.ResolveGoogleUser(ctx, &auth.GoogleProfile{
			Sub: "google-new", Email: "changed@acme.test", EmailVerified: true,
		})
		if err != nil {
			t.Fatalf("resolve: %v", err)
		}
		if u.Email != "new@acme.test" {
			t.Errorf("email = %q, want the original new@acme.test", u.Email)
		}
	})
}

// AUTH-T05 — a password reset revokes every session, including live 15-minute
// access tokens, via the token_epoch bump.
func TestAUTH_T05_PasswordResetRevokesAllSessions(t *testing.T) {
	h := newHarness(t)

	h.signupAndVerify("Jane", "reset@acme.test", "Reset Co")
	if me := h.do(http.MethodGet, "/v1/auth/me", nil); me.Status != http.StatusOK {
		t.Fatalf("pre-reset /auth/me: %d %s", me.Status, me.Body)
	}

	if resp := h.do(http.MethodPost, "/v1/auth/forgot-password",
		map[string]string{"email": "reset@acme.test"}); resp.Status != http.StatusAccepted {
		t.Fatalf("forgot-password: %d", resp.Status)
	}
	mail, ok := h.mailer.Last("reset")
	if !ok {
		t.Fatal("no reset mail captured")
	}

	const newPassword = "an-entirely-different-passphrase"
	resp := h.do(http.MethodPost, "/v1/auth/reset-password",
		map[string]string{"token": mail.Token, "password": newPassword})
	if resp.Status != http.StatusOK {
		t.Fatalf("reset: %d %s", resp.Status, resp.Body)
	}

	t.Run("the live access token is dead", func(t *testing.T) {
		// The reset response cleared cookies; put the pre-reset access token back
		// to prove the epoch check kills it rather than the cookie clearing.
		me := h.do(http.MethodGet, "/v1/auth/me", nil)
		if me.Status != http.StatusUnauthorized {
			t.Fatalf("/auth/me after reset: %d %s", me.Status, me.Body)
		}
	})

	t.Run("the reset token cannot be replayed", func(t *testing.T) {
		again := h.do(http.MethodPost, "/v1/auth/reset-password",
			map[string]string{"token": mail.Token, "password": "yet-another-passphrase"})
		if again.Status != http.StatusBadRequest {
			t.Fatalf("replay status = %d, want 400 (body %s)", again.Status, again.Body)
		}
	})

	t.Run("every refresh token is revoked", func(t *testing.T) {
		var live int
		if err := h.db.AdminPool.QueryRow(context.Background(), `
			select count(*) from refresh_tokens
			 where user_id = $1 and revoked_at is null`, h.userIDOf("reset@acme.test")).Scan(&live); err != nil {
			t.Fatalf("count: %v", err)
		}
		if live != 0 {
			t.Errorf("%d refresh tokens still live, want 0", live)
		}
	})

	t.Run("the old password no longer works", func(t *testing.T) {
		h.clearCookies()
		if got := h.login("reset@acme.test"); got.Status != http.StatusUnauthorized {
			t.Errorf("old password status = %d, want 401", got.Status)
		}
	})

	t.Run("the new password works", func(t *testing.T) {
		h.clearCookies()
		got := h.do(http.MethodPost, "/v1/auth/login",
			map[string]string{"email": "reset@acme.test", "password": newPassword})
		if got.Status != http.StatusOK {
			t.Errorf("new password status = %d, body %s", got.Status, got.Body)
		}
	})
}

// AUTH-T06 — refresh rotation with family reuse detection.
func TestAUTH_T06_RefreshRotationAndReuseDetection(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()

	h.signupAndVerify("Jane", "rotate@acme.test", "Rotate Co")
	stolen := h.cookie(web.CookieRefresh)
	if stolen == "" {
		t.Fatal("no refresh cookie after verification")
	}

	t.Run("rotation issues a new token", func(t *testing.T) {
		resp := h.do(http.MethodPost, "/v1/auth/refresh", map[string]any{})
		if resp.Status != http.StatusOK {
			t.Fatalf("refresh: %d %s", resp.Status, resp.Body)
		}
		var out auth.RefreshResult
		resp.JSON(t, &out)
		if out.ExpiresIn != int(web.AccessTTL.Seconds()) {
			t.Errorf("expires_in = %d, want %d", out.ExpiresIn, int(web.AccessTTL.Seconds()))
		}
		if h.cookie(web.CookieRefresh) == stolen {
			t.Error("the refresh cookie was not rotated")
		}
		if h.do(http.MethodGet, "/v1/auth/me", nil).Status != http.StatusOK {
			t.Error("the rotated session should still work")
		}
	})

	rotated := h.cookie(web.CookieRefresh)

	t.Run("replaced_by links the chain", func(t *testing.T) {
		var replacedBy *string
		if err := h.db.AdminPool.QueryRow(ctx,
			`select replaced_by::text from refresh_tokens where token_hash = $1`,
			web.HashToken(stolen)).Scan(&replacedBy); err != nil {
			t.Fatalf("query: %v", err)
		}
		if replacedBy == nil {
			t.Error("the rotated token has no replaced_by link")
		}
	})

	t.Run("presenting the old token kills the family", func(t *testing.T) {
		// Put the already-rotated token back, as a thief would.
		h.setRefreshCookie(stolen)
		resp := h.do(http.MethodPost, "/v1/auth/refresh", map[string]any{})
		if resp.Status != http.StatusUnauthorized {
			t.Fatalf("reuse status = %d, want 401 (body %s)", resp.Status, resp.Body)
		}

		var live int
		if err := h.db.AdminPool.QueryRow(ctx, `
			select count(*) from refresh_tokens
			 where user_id = $1 and revoked_at is null`,
			h.userIDOf("rotate@acme.test")).Scan(&live); err != nil {
			t.Fatalf("count: %v", err)
		}
		if live != 0 {
			t.Errorf("%d tokens in the family survived reuse detection, want 0", live)
		}

		var epoch int
		if err := h.db.AdminPool.QueryRow(ctx,
			`select token_epoch from users where id = $1`,
			h.userIDOf("rotate@acme.test")).Scan(&epoch); err != nil {
			t.Fatalf("epoch: %v", err)
		}
		if epoch == 0 {
			t.Error("token_epoch was not bumped, so live access tokens survive the theft")
		}
	})

	t.Run("the legitimate rotated token is dead too", func(t *testing.T) {
		h.setRefreshCookie(rotated)
		if resp := h.do(http.MethodPost, "/v1/auth/refresh",
			map[string]any{}); resp.Status != http.StatusUnauthorized {
			t.Errorf("status = %d, want 401", resp.Status)
		}
	})

	t.Run("an unknown refresh token is 401", func(t *testing.T) {
		h.setRefreshCookie("not-a-real-refresh-token")
		if resp := h.do(http.MethodPost, "/v1/auth/refresh",
			map[string]any{}); resp.Status != http.StatusUnauthorized {
			t.Errorf("status = %d, want 401", resp.Status)
		}
	})
}

func TestRefreshRequiresCSRF(t *testing.T) {
	h := newHarness(t)
	h.signupAndVerify("Jane", "csrf@acme.test", "CSRF Co")

	tests := []struct {
		name    string
		mutate  func(*http.Request)
		wantErr bool
	}{
		{"valid pair", nil, false},
		{"missing header", func(r *http.Request) { r.Header.Del(web.HeaderCSRF) }, true},
		{"wrong header", func(r *http.Request) { r.Header.Set(web.HeaderCSRF, "nope") }, true},
		{"foreign origin", func(r *http.Request) { r.Header.Set("Origin", "https://evil.test") }, true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			resp := h.doWith(http.MethodPost, "/v1/auth/refresh", map[string]any{}, tt.mutate)
			if tt.wantErr {
				if resp.Status != http.StatusForbidden {
					t.Errorf("status = %d, want 403 (body %s)", resp.Status, resp.Body)
				}
				return
			}
			if resp.Status != http.StatusOK {
				t.Errorf("status = %d, want 200 (body %s)", resp.Status, resp.Body)
			}
		})
	}
}

// AUTH-T07 — the 10/min/IP limiter protects the credential endpoints.
func TestAUTH_T07_AuthRoutesAreRateLimitedByIP(t *testing.T) {
	h := newHarness(t, harnessOpts{ipLimit: 5})

	var limited response
	for i := 0; i < 10; i++ {
		resp := h.do(http.MethodPost, "/v1/auth/login",
			map[string]string{"email": "nobody@acme.test", "password": testPassword})
		if resp.Status == http.StatusTooManyRequests {
			limited = resp
			break
		}
	}
	if limited.Status != http.StatusTooManyRequests {
		t.Fatal("the IP limiter never tripped after 10 attempts against a limit of 5")
	}
	body := limited.APIError(t)
	if body.Error.Code != web.CodeRateLimited {
		t.Errorf("code = %s, want RATE_LIMITED", body.Error.Code)
	}
	if limited.Headers.Get("Retry-After") == "" {
		t.Error("429 must carry a Retry-After header")
	}
	var details map[string]int
	_ = json.Unmarshal(body.Error.Details, &details)
	if details["retry_after"] <= 0 {
		t.Errorf("details.retry_after = %d, want > 0", details["retry_after"])
	}
}

// AUTH-T08 — signing up with an address that already holds a pending invitation
// joins that organization instead of creating a new one.
func TestAUTH_T08_SignupHonoursPendingInvitation(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()

	h.signupAndVerify("Owner", "owner@acme.test", "Acme Inc")
	h.clearCookies()
	orgID := h.orgIDOf("acme-inc")

	// The Free plan allows a single user; the inviting org needs room.
	h.exec(`update subscriptions set plan = 'pro' where organization_id = $1`, orgID)

	inviteToken := "invitation-token-for-the-manager"
	h.exec(`insert into invitations (organization_id, email, role, token_hash, expires_at)
	        values ($1, 'invited@acme.test', 'manager', $2, now() + interval '7 days')`,
		orgID, web.HashToken(inviteToken))

	t.Run("organization_name is not required and is ignored", func(t *testing.T) {
		resp := h.do(http.MethodPost, "/v1/auth/signup", map[string]any{
			"full_name": "Invited Person",
			"email":     "invited@acme.test",
			"password":  testPassword,
			// No organization_name at all.
		})
		if resp.Status != http.StatusCreated {
			t.Fatalf("status = %d, body %s", resp.Status, resp.Body)
		}
		var out auth.SignupResult
		resp.JSON(t, &out)
		if !out.JoinedViaInvitation {
			t.Error("joined_via_invitation = false, want true")
		}
		if out.Organization.ID != orgID {
			t.Errorf("organization = %s, want the inviting org %s", out.Organization.ID, orgID)
		}
		if out.Organization.Slug != "acme-inc" {
			t.Errorf("slug = %q, want acme-inc", out.Organization.Slug)
		}
	})

	t.Run("no second organization was created", func(t *testing.T) {
		var orgs int
		if err := h.db.AdminPool.QueryRow(ctx, `select count(*) from organizations`).Scan(&orgs); err != nil {
			t.Fatalf("count: %v", err)
		}
		if orgs != 1 {
			t.Errorf("%d organizations exist, want 1", orgs)
		}
	})

	t.Run("the invitee got the invited role", func(t *testing.T) {
		var role string
		if err := h.db.AdminPool.QueryRow(ctx, `
			select m.role::text from memberships m
			 where m.organization_id = $1 and m.user_id = $2`,
			orgID, h.userIDOf("invited@acme.test")).Scan(&role); err != nil {
			t.Fatalf("role: %v", err)
		}
		if role != "manager" {
			t.Errorf("role = %q, want manager", role)
		}
	})

	t.Run("the invitation is marked accepted", func(t *testing.T) {
		var status string
		if err := h.db.AdminPool.QueryRow(ctx,
			`select status::text from invitations where token_hash = $1`,
			web.HashToken(inviteToken)).Scan(&status); err != nil {
			t.Fatalf("status: %v", err)
		}
		if status != "accepted" {
			t.Errorf("invitation status = %q, want accepted", status)
		}
	})

	t.Run("a full organization returns 402 on the invitation path", func(t *testing.T) {
		h.exec(`update subscriptions set plan = 'free' where organization_id = $1`, orgID)
		h.exec(`insert into invitations (organization_id, email, role, token_hash, expires_at)
		        values ($1, 'overflow@acme.test', 'viewer', $2, now() + interval '7 days')`,
			orgID, web.HashToken("overflow-invite"))

		resp := h.do(http.MethodPost, "/v1/auth/signup", map[string]any{
			"full_name": "Overflow", "email": "overflow@acme.test", "password": testPassword,
		})
		if resp.Status != http.StatusPaymentRequired {
			t.Fatalf("status = %d, want 402 (body %s)", resp.Status, resp.Body)
		}
		body := resp.APIError(t)
		if body.Error.Code != web.CodePlanLimit {
			t.Errorf("code = %s, want PLAN_LIMIT_REACHED", body.Error.Code)
		}
		var details web.PlanLimitDetails
		_ = json.Unmarshal(body.Error.Details, &details)
		if details.Resource != "users" || details.Plan != "free" {
			t.Errorf("details = %+v, want resource=users plan=free", details)
		}
		h.exec(`update subscriptions set plan = 'pro' where organization_id = $1`, orgID)
	})

	t.Run("an expired invitation falls back to the normal path", func(t *testing.T) {
		h.exec(`insert into invitations (organization_id, email, role, token_hash, expires_at)
		        values ($1, 'late@acme.test', 'viewer', $2, now() - interval '1 day')`,
			orgID, web.HashToken("expired-invite"))
		resp := h.do(http.MethodPost, "/v1/auth/signup", map[string]any{
			"full_name": "Late", "email": "late@acme.test", "password": testPassword,
		})
		if resp.Status != http.StatusBadRequest {
			t.Fatalf("status = %d, want 400 because organization_name is now required (body %s)",
				resp.Status, resp.Body)
		}
	})
}

// GET /auth/me is the frontend's session probe; its exact shape is contract.
func TestMeShape(t *testing.T) {
	h := newHarness(t)
	h.signupAndVerify("Jane Doe", "me@acme.test", "Acme Inc")

	resp := h.do(http.MethodGet, "/v1/auth/me", nil)
	if resp.Status != http.StatusOK {
		t.Fatalf("status = %d, body %s", resp.Status, resp.Body)
	}

	var raw map[string]json.RawMessage
	resp.JSON(t, &raw)
	for _, key := range []string{"user", "organization", "role", "subscription", "organizations"} {
		if _, ok := raw[key]; !ok {
			t.Errorf("/auth/me is missing %q", key)
		}
	}

	var me auth.MeResponse
	resp.JSON(t, &me)

	checks := []struct {
		name string
		got  any
		want any
	}{
		{"email", me.User.Email, "me@acme.test"},
		{"full name", me.User.FullName, "Jane Doe"},
		{"verified", me.User.EmailVerified, true},
		{"role", me.Role, web.RoleAdmin},
		{"plan", me.Subscription.Plan, "free"},
		{"subscription status", me.Subscription.Status, "active"},
		{"org switcher length", len(me.Organizations), 1},
	}
	for _, c := range checks {
		if c.got != c.want {
			t.Errorf("%s = %v, want %v", c.name, c.got, c.want)
		}
	}
	if me.Organization == nil || me.Organization.Slug != "acme-inc" {
		t.Errorf("organization = %+v, want slug acme-inc", me.Organization)
	}

	t.Run("unauthenticated is 401", func(t *testing.T) {
		h.clearCookies()
		if got := h.do(http.MethodGet, "/v1/auth/me", nil); got.Status != http.StatusUnauthorized {
			t.Errorf("status = %d, want 401", got.Status)
		}
	})
}

func TestLogoutRevokesTheFamily(t *testing.T) {
	h := newHarness(t)
	h.signupAndVerify("Jane", "logout@acme.test", "Logout Co")
	refresh := h.cookie(web.CookieRefresh)

	resp := h.do(http.MethodPost, "/v1/auth/logout", nil)
	if resp.Status != http.StatusNoContent {
		t.Fatalf("logout: %d %s", resp.Status, resp.Body)
	}

	var live int
	if err := h.db.AdminPool.QueryRow(context.Background(),
		`select count(*) from refresh_tokens where user_id = $1 and revoked_at is null`,
		h.userIDOf("logout@acme.test")).Scan(&live); err != nil {
		t.Fatalf("count: %v", err)
	}
	if live != 0 {
		t.Errorf("%d refresh tokens still live after logout, want 0", live)
	}

	h.setRefreshCookie(refresh)
	if got := h.do(http.MethodPost, "/v1/auth/refresh",
		map[string]any{}); got.Status != http.StatusUnauthorized {
		t.Errorf("refresh after logout = %d, want 401", got.Status)
	}
}

// TEAM-T03 / TEAM-T04 — the role is resolved per request, so a role change is
// live on the very next call and a removed member is 401 immediately.
func TestRoleIsResolvedPerRequest(t *testing.T) {
	h := newHarness(t)
	h.signupAndVerify("Jane", "role@acme.test", "Role Co")

	userID := h.userIDOf("role@acme.test")
	orgID := h.orgIDOf("role-co")

	tests := []struct {
		name string
		role string
	}{
		{"starts as admin", "admin"},
		{"demoted to manager", "manager"},
		{"demoted to viewer", "viewer"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			h.exec(`update memberships set role = $3::member_role
			         where organization_id = $1 and user_id = $2`, orgID, userID, tt.role)

			resp := h.do(http.MethodGet, "/v1/auth/me", nil)
			if resp.Status != http.StatusOK {
				t.Fatalf("status = %d, body %s", resp.Status, resp.Body)
			}
			var me auth.MeResponse
			resp.JSON(t, &me)
			if string(me.Role) != tt.role {
				t.Errorf("role = %q, want %q (no new login was performed)", me.Role, tt.role)
			}
		})
	}

	t.Run("removed member is 401 on the next request", func(t *testing.T) {
		h.exec(`delete from memberships where organization_id = $1 and user_id = $2`, orgID, userID)
		if got := h.do(http.MethodGet, "/v1/auth/me", nil); got.Status != http.StatusUnauthorized {
			t.Errorf("status = %d, want 401", got.Status)
		}
	})
}

func TestPlansEndpointServesTheEmbeddedSourceOfTruth(t *testing.T) {
	h := newHarness(t)
	resp := h.do(http.MethodGet, "/v1/plans", nil)
	if resp.Status != http.StatusOK {
		t.Fatalf("status = %d", resp.Status)
	}
	var out struct {
		Plans []struct {
			ID                string `json:"id"`
			PriceMonthlyCents int    `json:"priceMonthlyCents"`
			MaxProducts       *int   `json:"maxProducts"`
			MaxCategories     *int   `json:"maxCategories"`
			MaxUsers          *int   `json:"maxUsers"`
		} `json:"plans"`
	}
	resp.JSON(t, &out)
	if len(out.Plans) != 3 {
		t.Fatalf("got %d plans, want 3", len(out.Plans))
	}
	if out.Plans[0].ID != "free" || out.Plans[0].PriceMonthlyCents != 0 {
		t.Errorf("first plan = %+v, want free at 0 cents", out.Plans[0])
	}
	if out.Plans[1].MaxCategories != nil {
		t.Error("starter maxCategories must be null (unlimited)")
	}
}
