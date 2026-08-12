package tests

import (
	"context"
	"encoding/json"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/escape/e-commerce-api/db"
	"github.com/escape/e-commerce-api/internal/testutil"
	"github.com/escape/e-commerce-api/org"
	"github.com/escape/e-commerce-api/web"
)

// team_test.go drives the team-settings feature end to end against real
// Postgres and real Redis: the RBAC matrix, the invitation lifecycle including
// the delete-on-revoke behaviour, the seat ledger, session revocation across
// all three of its layers, and the last-admin guard as an actual concurrency
// test rather than a single-threaded assertion.

// ---------------------------------------------------------------------------
// Wire shapes (declared here, not imported from org, so a rename of an internal
// Go field cannot silently change the contract these tests assert).
// ---------------------------------------------------------------------------

type seatsBody struct {
	Used  int    `json:"used"`
	Limit *int   `json:"limit"`
	Plan  string `json:"plan"`
}

type organizationBody struct {
	ID                     uuid.UUID `json:"id"`
	Name                   string    `json:"name"`
	Slug                   string    `json:"slug"`
	LogoURL                *string   `json:"logo_url"`
	CreatedAt              time.Time `json:"created_at"`
	MemberCount            int       `json:"member_count"`
	PendingInvitationCount int       `json:"pending_invitation_count"`
	Seats                  seatsBody `json:"seats"`
}

type memberBody struct {
	ID           uuid.UUID  `json:"id"`
	UserID       uuid.UUID  `json:"user_id"`
	Email        string     `json:"email"`
	FullName     string     `json:"full_name"`
	AvatarURL    *string    `json:"avatar_url"`
	Role         string     `json:"role"`
	JoinedAt     time.Time  `json:"joined_at"`
	LastActiveAt *time.Time `json:"last_active_at"`
	IsYou        bool       `json:"is_you"`
}

type invitationBody struct {
	ID        uuid.UUID `json:"id"`
	Email     string    `json:"email"`
	Role      string    `json:"role"`
	Status    string    `json:"status"`
	ExpiresAt time.Time `json:"expires_at"`
	CreatedAt time.Time `json:"created_at"`
	InvitedBy *struct {
		ID       uuid.UUID `json:"id"`
		FullName string    `json:"full_name"`
	} `json:"invited_by"`
}

type invitationPreviewBody struct {
	Organization struct {
		Name    string  `json:"name"`
		LogoURL *string `json:"logo_url"`
	} `json:"organization"`
	Role      string    `json:"role"`
	Email     string    `json:"email"`
	ExpiresAt time.Time `json:"expires_at"`
	InvitedBy string    `json:"invited_by"`
}

type acceptResultBody struct {
	Organization struct {
		ID      uuid.UUID `json:"id"`
		Name    string    `json:"name"`
		Slug    string    `json:"slug"`
		LogoURL *string   `json:"logo_url"`
	} `json:"organization"`
	Role string `json:"role"`
}

type membersPage struct {
	Data []memberBody `json:"data"`
	Meta web.Meta     `json:"meta"`
}

type invitationsPage struct {
	Data []invitationBody `json:"data"`
	Meta web.Meta         `json:"meta"`
}

// ---------------------------------------------------------------------------
// Helpers
// ---------------------------------------------------------------------------

func (h *harness) invite(t *testing.T, email, role string) response {
	t.Helper()
	return h.do(http.MethodPost, "/v1/invitations",
		map[string]any{"email": email, "role": role})
}

// inviteAccepted invites and returns the plaintext token the mailer captured.
func (h *harness) inviteToken(t *testing.T, email, role string) (invitationBody, string) {
	t.Helper()
	resp := h.invite(t, email, role)
	if resp.Status != http.StatusCreated {
		t.Fatalf("invite %s: status %d body %s", email, resp.Status, resp.Body)
	}
	var inv invitationBody
	resp.JSON(t, &inv)
	return inv, h.lastInviteTokenFor(t, email)
}

func (h *harness) lastInviteTokenFor(t *testing.T, email string) string {
	t.Helper()
	for i := len(h.mailer.Sent) - 1; i >= 0; i-- {
		m := h.mailer.Sent[i]
		if m.Kind == "invitation" && strings.EqualFold(m.To, email) {
			return m.Token
		}
	}
	t.Fatalf("no invitation mail captured for %s", email)
	return ""
}

func (h *harness) membershipIDOf(t *testing.T, orgID, userID uuid.UUID) uuid.UUID {
	t.Helper()
	var id uuid.UUID
	if err := h.db.AdminPool.QueryRow(context.Background(),
		`select id from memberships where organization_id = $1 and user_id = $2`,
		orgID, userID).Scan(&id); err != nil {
		t.Fatalf("membershipIDOf: %v", err)
	}
	return id
}

func (h *harness) roleOf(t *testing.T, orgID, userID uuid.UUID) string {
	t.Helper()
	var role string
	if err := h.db.AdminPool.QueryRow(context.Background(),
		`select role::text from memberships where organization_id = $1 and user_id = $2`,
		orgID, userID).Scan(&role); err != nil {
		t.Fatalf("roleOf: %v", err)
	}
	return role
}

// snapshotCookies / restoreCookies let a test resume an EXISTING session rather
// than logging in again. That distinction is the whole point of TEAM-T03 and
// TEAM-T04: a fresh login would mint a fresh token and prove nothing about
// whether the old one is still honoured.
func (h *harness) snapshotCookies() []*http.Cookie {
	req, _ := http.NewRequest(http.MethodGet, h.srv.URL, nil)
	src := h.client.Jar.Cookies(req.URL)
	out := make([]*http.Cookie, 0, len(src))
	for _, c := range src {
		out = append(out, &http.Cookie{Name: c.Name, Value: c.Value, Path: "/"})
	}
	return out
}

func (h *harness) restoreCookies(cs []*http.Cookie) {
	h.clearCookies()
	req, _ := http.NewRequest(http.MethodGet, h.srv.URL, nil)
	h.client.Jar.SetCookies(req.URL, cs)
}

// account creates a verified user who owns their own organization, and leaves
// the jar logged in as them.
func (h *harness) account(t *testing.T, name, email, orgName string) uuid.UUID {
	t.Helper()
	h.clearCookies()
	h.signupAndVerify(name, email, orgName)
	return h.userIDOf(email)
}

func (h *harness) setPlan(orgID uuid.UUID, code string) {
	h.exec(`update subscriptions set plan = $2::plan_code where organization_id = $1`, orgID, code)
}

func (h *harness) countInvitations(t *testing.T, orgID uuid.UUID) int {
	t.Helper()
	var n int
	if err := h.db.AdminPool.QueryRow(context.Background(),
		`select count(*) from invitations where organization_id = $1`, orgID).Scan(&n); err != nil {
		t.Fatalf("count invitations: %v", err)
	}
	return n
}

func fieldIssues(t *testing.T, body apiErrorBody) []web.FieldIssue {
	t.Helper()
	var out []web.FieldIssue
	if err := json.Unmarshal(body.Error.Details, &out); err != nil {
		t.Fatalf("details %s is not [{field,issue}]: %v", body.Error.Details, err)
	}
	return out
}

// ---------------------------------------------------------------------------
// RBAC — members, roles and organization settings are admin only
// ---------------------------------------------------------------------------

func TestTeamRBACMatrix(t *testing.T) {
	h := newHarness(t)
	seed := testutil.SeedTwoOrgs(t, h.db)
	memberID := h.membershipIDOf(t, seed.A.ID, seed.A.Viewer.ID)
	invID := uuid.New()

	adminOnly := []struct {
		method, path string
		body         any
	}{
		{http.MethodPatch, "/v1/organization", map[string]any{"name": "Nope"}},
		{http.MethodGet, "/v1/members", nil},
		{http.MethodPatch, "/v1/members/" + memberID.String(), map[string]any{"role": "manager"}},
		{http.MethodDelete, "/v1/members/" + memberID.String(), nil},
		{http.MethodPost, "/v1/invitations", map[string]any{"email": "x@example.test", "role": "viewer"}},
		{http.MethodGet, "/v1/invitations", nil},
		{http.MethodPost, "/v1/invitations/" + invID.String() + "/resend", nil},
		{http.MethodDelete, "/v1/invitations/" + invID.String(), nil},
	}

	for _, u := range []testutil.User{seed.A.Manager, seed.A.Viewer} {
		t.Run(u.Role, func(t *testing.T) {
			h.loginSeeded(t, u)

			// The organization profile itself is viewer-readable: the app shell
			// renders its name and logo for every role.
			if resp := h.do(http.MethodGet, "/v1/organization", nil); resp.Status != http.StatusOK {
				t.Fatalf("GET /organization as %s: status %d body %s", u.Role, resp.Status, resp.Body)
			}

			for _, rt := range adminOnly {
				resp := h.do(rt.method, rt.path, rt.body)
				if resp.Status != http.StatusForbidden {
					t.Errorf("%s %s as %s: status %d, want 403 (body %s)",
						rt.method, rt.path, u.Role, resp.Status, resp.Body)
					continue
				}
				body := resp.APIError(t)
				if body.Error.Code != web.CodeForbidden {
					t.Errorf("%s %s as %s: code %q, want FORBIDDEN", rt.method, rt.path, u.Role, body.Error.Code)
				}
				var details struct {
					RequiredRoles []string `json:"required_roles"`
				}
				_ = json.Unmarshal(body.Error.Details, &details)
				if len(details.RequiredRoles) != 1 || details.RequiredRoles[0] != "admin" {
					t.Errorf("%s %s as %s: details = %s, want required_roles [admin]",
						rt.method, rt.path, u.Role, body.Error.Details)
				}
			}
		})
	}
}

// ---------------------------------------------------------------------------
// GET / PATCH /organization
// ---------------------------------------------------------------------------

func TestOrganizationProfile(t *testing.T) {
	h := newHarness(t)
	orgID, _ := h.freeOrg(t, "org-profile@example.test", "Profile Co", "profile-co")

	resp := h.do(http.MethodGet, "/v1/organization", nil)
	if resp.Status != http.StatusOK {
		t.Fatalf("GET: status %d body %s", resp.Status, resp.Body)
	}
	var got organizationBody
	resp.JSON(t, &got)

	if got.ID != orgID || got.Slug != "profile-co" || got.Name != "Profile Co" {
		t.Fatalf("organization = %+v", got)
	}
	if got.LogoURL != nil {
		t.Errorf("logo_url = %v, want null", *got.LogoURL)
	}
	if got.MemberCount != 1 || got.PendingInvitationCount != 0 {
		t.Errorf("counts = %d/%d, want 1/0", got.MemberCount, got.PendingInvitationCount)
	}
	if got.Seats.Plan != "free" || got.Seats.Used != 1 ||
		got.Seats.Limit == nil || *got.Seats.Limit != 1 {
		t.Errorf("seats = %+v, want free 1 of 1", got.Seats)
	}

	t.Run("rename", func(t *testing.T) {
		resp := h.do(http.MethodPatch, "/v1/organization", map[string]any{"name": "Profile Incorporated"})
		if resp.Status != http.StatusOK {
			t.Fatalf("status %d body %s", resp.Status, resp.Body)
		}
		var out organizationBody
		resp.JSON(t, &out)
		if out.Name != "Profile Incorporated" {
			t.Errorf("name = %q", out.Name)
		}
		if out.Slug != "profile-co" {
			t.Errorf("slug must not move with the name: %q", out.Slug)
		}
	})

	t.Run("an empty body is a 400, not a silent no-op", func(t *testing.T) {
		resp := h.do(http.MethodPatch, "/v1/organization", map[string]any{})
		if resp.Status != http.StatusBadRequest {
			t.Fatalf("status %d body %s", resp.Status, resp.Body)
		}
		issues := fieldIssues(t, resp.APIError(t))
		if len(issues) != 1 || issues[0].Issue != "required" {
			t.Errorf("issues = %+v", issues)
		}
	})

	t.Run("name over 80 characters", func(t *testing.T) {
		resp := h.do(http.MethodPatch, "/v1/organization",
			map[string]any{"name": strings.Repeat("a", 81)})
		if resp.Status != http.StatusBadRequest {
			t.Fatalf("status %d body %s", resp.Status, resp.Body)
		}
		issues := fieldIssues(t, resp.APIError(t))
		if len(issues) != 1 || issues[0].Field != "name" || issues[0].Issue != "too_long" {
			t.Errorf("issues = %+v", issues)
		}
	})

	t.Run("logo_url is not client-settable", func(t *testing.T) {
		resp := h.do(http.MethodPatch, "/v1/organization",
			map[string]any{"logo_url": "https://evil.example/logo.png"})
		if resp.Status != http.StatusBadRequest {
			t.Fatalf("status %d body %s", resp.Status, resp.Body)
		}
		issues := fieldIssues(t, resp.APIError(t))
		if len(issues) != 1 || issues[0].Issue != "unknown_field" {
			t.Errorf("issues = %+v, want unknown_field", issues)
		}
	})

	t.Run("slug is not editable", func(t *testing.T) {
		resp := h.do(http.MethodPatch, "/v1/organization", map[string]any{"slug": "something-else"})
		if resp.Status != http.StatusBadRequest {
			t.Fatalf("status %d body %s", resp.Status, resp.Body)
		}
	})
}

// ---------------------------------------------------------------------------
// GET /members
// ---------------------------------------------------------------------------

func TestListMembers(t *testing.T) {
	h := newHarness(t)
	seed := testutil.SeedTwoOrgs(t, h.db)
	h.loginSeeded(t, seed.A.Admin)

	resp := h.do(http.MethodGet, "/v1/members", nil)
	if resp.Status != http.StatusOK {
		t.Fatalf("status %d body %s", resp.Status, resp.Body)
	}
	var page membersPage
	resp.JSON(t, &page)

	if page.Meta.Total != 3 || len(page.Data) != 3 {
		t.Fatalf("meta = %+v, rows = %d", page.Meta, len(page.Data))
	}
	if page.Data[0].Role != "admin" {
		t.Errorf("first row role = %q, want admins first", page.Data[0].Role)
	}
	yous := 0
	for _, m := range page.Data {
		if m.IsYou {
			yous++
			if m.UserID != seed.A.Admin.ID {
				t.Errorf("is_you is set on %s", m.Email)
			}
		}
		if m.Email == "" || m.FullName == "" {
			t.Errorf("member row is missing identity: %+v", m)
		}
	}
	if yous != 1 {
		t.Errorf("is_you set on %d rows, want exactly 1", yous)
	}

	t.Run("no org B member is visible", func(t *testing.T) {
		for _, m := range page.Data {
			if strings.HasPrefix(m.Email, "org-b") {
				t.Fatalf("cross-tenant member leaked: %s", m.Email)
			}
		}
	})

	t.Run("limit outside the allowlist is rejected, not clamped", func(t *testing.T) {
		resp := h.do(http.MethodGet, "/v1/members?limit=30", nil)
		if resp.Status != http.StatusBadRequest {
			t.Fatalf("status %d body %s", resp.Status, resp.Body)
		}
		issues := fieldIssues(t, resp.APIError(t))
		if len(issues) != 1 || issues[0].Field != "limit" || issues[0].Issue != "unsupported_value" {
			t.Errorf("issues = %+v", issues)
		}
	})

	t.Run("a page past the end is an empty array with correct meta", func(t *testing.T) {
		resp := h.do(http.MethodGet, "/v1/members?page=9", nil)
		if resp.Status != http.StatusOK {
			t.Fatalf("status %d body %s", resp.Status, resp.Body)
		}
		if !strings.Contains(string(resp.Body), `"data":[]`) {
			t.Errorf("data must serialise as [], not null: %s", resp.Body)
		}
	})
}

// ---------------------------------------------------------------------------
// RBAC-T09 — the last admin cannot be demoted or removed
// ---------------------------------------------------------------------------

func TestRBAC_T09_LastAdminGuard(t *testing.T) {
	h := newHarness(t)
	orgID, userID := h.freeOrg(t, "solo-admin@example.test", "Solo Co", "solo-co")
	mine := h.membershipIDOf(t, orgID, userID)

	t.Run("demoting the only admin is 409 last_admin", func(t *testing.T) {
		resp := h.do(http.MethodPatch, "/v1/members/"+mine.String(),
			map[string]any{"role": "viewer"})
		if resp.Status != http.StatusConflict {
			t.Fatalf("status %d body %s", resp.Status, resp.Body)
		}
		body := resp.APIError(t)
		if body.Error.Code != web.CodeConflict {
			t.Fatalf("code = %q", body.Error.Code)
		}
		issues := fieldIssues(t, body)
		if len(issues) != 1 || issues[0].Field != "role" || issues[0].Issue != "last_admin" {
			t.Errorf("issues = %+v", issues)
		}
		if got := h.roleOf(t, orgID, userID); got != "admin" {
			t.Errorf("role became %q; the guard did not hold", got)
		}
	})

	t.Run("removing yourself is 409 cannot_remove_self", func(t *testing.T) {
		resp := h.do(http.MethodDelete, "/v1/members/"+mine.String(), nil)
		if resp.Status != http.StatusConflict {
			t.Fatalf("status %d body %s", resp.Status, resp.Body)
		}
		issues := fieldIssues(t, resp.APIError(t))
		if len(issues) != 1 || issues[0].Field != "id" || issues[0].Issue != "cannot_remove_self" {
			t.Errorf("issues = %+v", issues)
		}
	})

	// Removing the last admin is unreachable over HTTP — the caller must be an
	// admin, so a second admin always exists unless the target is the caller,
	// which answers cannot_remove_self first. The guard is still asserted here,
	// at the store, because it is defence in depth for any future caller.
	t.Run("the store refuses to remove the last admin", func(t *testing.T) {
		ctx := db.WithOrg(context.Background(), orgID, userID)
		_, err := org.NewStore(h.db.Pool).RemoveMember(ctx, mine, uuid.New())
		var apiErr *web.APIError
		if !asAPIError(err, &apiErr) || apiErr.Status != http.StatusConflict {
			t.Fatalf("err = %v, want 409", err)
		}
		issues, _ := apiErr.Details.([]web.FieldIssue)
		if len(issues) != 1 || issues[0].Issue != "last_admin" {
			t.Errorf("details = %+v", apiErr.Details)
		}
	})

	t.Run("promotion needs no guard and self-demotion works once a second admin exists", func(t *testing.T) {
		// Bring in a second admin the legitimate way, then hand over.
		h.setPlan(orgID, "pro")
		otherID := h.account(t, "Second", "second-admin@example.test", "Second Co")
		h.clearCookies()
		h.login("solo-admin@example.test")
		_, token := h.inviteToken(t, "second-admin@example.test", "admin")

		h.clearCookies()
		h.login("second-admin@example.test")
		if resp := h.do(http.MethodPost, "/v1/invitations/accept",
			map[string]any{"token": token}); resp.Status != http.StatusOK {
			t.Fatalf("accept: status %d body %s", resp.Status, resp.Body)
		}

		h.clearCookies()
		h.login("solo-admin@example.test")
		resp := h.do(http.MethodPatch, "/v1/members/"+mine.String(), map[string]any{"role": "viewer"})
		if resp.Status != http.StatusOK {
			t.Fatalf("self-demotion with a second admin present: status %d body %s", resp.Status, resp.Body)
		}
		if got := h.roleOf(t, orgID, otherID); got != "admin" {
			t.Errorf("the second admin's role = %q", got)
		}
	})
}

// ---------------------------------------------------------------------------
// RBAC-T09 — the guard is a concurrency control, not a check
// ---------------------------------------------------------------------------

// TestLastAdminConcurrentDemotion is the test that cannot be written with
// mocks. Two admins demote each other at the same instant in two real
// transactions. Under READ COMMITTED both would read a pre-image count of two
// and both would succeed, leaving an organization with zero admins and nobody
// who can fix it. Exactly one must win.
func TestLastAdminConcurrentDemotion(t *testing.T) {
	h := newHarness(t)
	orgID, adminA := h.freeOrg(t, "race-a@example.test", "Race Co", "race-co")
	h.setPlan(orgID, "pro")

	adminB := h.account(t, "Race B", "race-b@example.test", "Race B Co")
	h.clearCookies()
	h.login("race-a@example.test")
	_, token := h.inviteToken(t, "race-b@example.test", "admin")
	h.clearCookies()
	h.login("race-b@example.test")
	if resp := h.do(http.MethodPost, "/v1/invitations/accept",
		map[string]any{"token": token}); resp.Status != http.StatusOK {
		t.Fatalf("accept: status %d body %s", resp.Status, resp.Body)
	}

	memA := h.membershipIDOf(t, orgID, adminA)
	memB := h.membershipIDOf(t, orgID, adminB)

	store := org.NewStore(h.db.Pool)
	// Each transaction acts AS the other admin, demoting its counterpart —
	// exactly the mutual-demotion race the guard exists for.
	type outcome struct {
		err error
	}
	results := make([]outcome, 2)
	var wg sync.WaitGroup
	start := make(chan struct{})

	run := func(i int, actor, target uuid.UUID) {
		defer wg.Done()
		ctx := db.WithOrg(context.Background(), orgID, actor)
		<-start
		_, err := store.UpdateMemberRole(ctx, target, web.RoleViewer, actor)
		results[i] = outcome{err: err}
	}
	wg.Add(2)
	go run(0, adminA, memB)
	go run(1, adminB, memA)
	close(start)
	wg.Wait()

	wins, conflicts := 0, 0
	for _, r := range results {
		switch {
		case r.err == nil:
			wins++
		default:
			var apiErr *web.APIError
			if asAPIError(r.err, &apiErr) && apiErr.Status == http.StatusConflict {
				conflicts++
				continue
			}
			// A lock timeout is the documented 503 answer and is also an
			// acceptable loser, but it must never be a success.
			if asAPIError(r.err, &apiErr) && apiErr.Status == http.StatusServiceUnavailable {
				conflicts++
				continue
			}
			t.Fatalf("unexpected error from a contending demotion: %v", r.err)
		}
	}
	if wins != 1 || conflicts != 1 {
		t.Fatalf("wins = %d, refusals = %d; want exactly one of each", wins, conflicts)
	}

	var admins int
	if err := h.db.AdminPool.QueryRow(context.Background(),
		`select count(*) from memberships where organization_id = $1 and role = 'admin'`,
		orgID).Scan(&admins); err != nil {
		t.Fatalf("count admins: %v", err)
	}
	if admins != 1 {
		t.Fatalf("the organization ended with %d admins, want exactly 1", admins)
	}
}

// ---------------------------------------------------------------------------
// TEAM-T03 — a role change is enforced on the very next request
// ---------------------------------------------------------------------------

// The access token deliberately carries no role, so there is no cache to
// invalidate and this feature adds none. The test resumes an EXISTING session
// rather than logging in again, which is what makes it meaningful.
func TestTEAM_T03_RoleChangeEffectiveImmediately(t *testing.T) {
	h := newHarness(t)
	seed := testutil.SeedTwoOrgs(t, h.db)

	h.loginSeeded(t, seed.A.Manager)
	managerSession := h.snapshotCookies()
	if resp := h.do(http.MethodGet, "/v1/members", nil); resp.Status != http.StatusForbidden {
		t.Fatalf("a manager must not read the member list: status %d", resp.Status)
	}

	h.loginSeeded(t, seed.A.Admin)
	memberID := h.membershipIDOf(t, seed.A.ID, seed.A.Manager.ID)
	if resp := h.do(http.MethodPatch, "/v1/members/"+memberID.String(),
		map[string]any{"role": "admin"}); resp.Status != http.StatusOK {
		t.Fatalf("promote: status %d body %s", resp.Status, resp.Body)
	}

	// The SAME access token, unchanged, must now be evaluated as an admin.
	h.restoreCookies(managerSession)
	if resp := h.do(http.MethodGet, "/v1/members", nil); resp.Status != http.StatusOK {
		t.Fatalf("the promoted user's existing session was not upgraded: status %d body %s",
			resp.Status, resp.Body)
	}

	// And back down again, on the same session.
	h.loginSeeded(t, seed.A.Admin)
	if resp := h.do(http.MethodPatch, "/v1/members/"+memberID.String(),
		map[string]any{"role": "viewer"}); resp.Status != http.StatusOK {
		t.Fatalf("demote: status %d body %s", resp.Status, resp.Body)
	}
	h.restoreCookies(managerSession)
	if resp := h.do(http.MethodGet, "/v1/members", nil); resp.Status != http.StatusForbidden {
		t.Fatalf("the demoted user's existing session still had admin: status %d", resp.Status)
	}
}

func TestRoleChangeToTheSameRoleIsANoOp(t *testing.T) {
	h := newHarness(t)
	seed := testutil.SeedTwoOrgs(t, h.db)
	h.loginSeeded(t, seed.A.Admin)
	memberID := h.membershipIDOf(t, seed.A.ID, seed.A.Viewer.ID)

	before := h.countRows(t, `select count(*) from activity_logs where organization_id = $1`, seed.A.ID)
	resp := h.do(http.MethodPatch, "/v1/members/"+memberID.String(), map[string]any{"role": "viewer"})
	if resp.Status != http.StatusOK {
		t.Fatalf("status %d body %s", resp.Status, resp.Body)
	}
	after := h.countRows(t, `select count(*) from activity_logs where organization_id = $1`, seed.A.ID)
	if after != before {
		t.Errorf("a no-op role change wrote %d activity rows", after-before)
	}
}

func TestUpdateMemberRoleValidation(t *testing.T) {
	h := newHarness(t)
	seed := testutil.SeedTwoOrgs(t, h.db)
	h.loginSeeded(t, seed.A.Admin)
	memberID := h.membershipIDOf(t, seed.A.ID, seed.A.Viewer.ID)

	t.Run("unknown role", func(t *testing.T) {
		resp := h.do(http.MethodPatch, "/v1/members/"+memberID.String(),
			map[string]any{"role": "superuser"})
		if resp.Status != http.StatusBadRequest {
			t.Fatalf("status %d body %s", resp.Status, resp.Body)
		}
		issues := fieldIssues(t, resp.APIError(t))
		if len(issues) != 1 || issues[0].Field != "role" || issues[0].Issue != "unsupported_value" {
			t.Errorf("issues = %+v", issues)
		}
	})

	t.Run("malformed uuid is 400, not 404", func(t *testing.T) {
		resp := h.do(http.MethodPatch, "/v1/members/not-a-uuid", map[string]any{"role": "viewer"})
		if resp.Status != http.StatusBadRequest {
			t.Fatalf("status %d body %s", resp.Status, resp.Body)
		}
		issues := fieldIssues(t, resp.APIError(t))
		if len(issues) != 1 || issues[0].Issue != "invalid_uuid" {
			t.Errorf("issues = %+v", issues)
		}
	})

	t.Run("another organization's membership is 404, never 403", func(t *testing.T) {
		foreign := h.membershipIDOf(t, seed.B.ID, seed.B.Viewer.ID)
		resp := h.do(http.MethodPatch, "/v1/members/"+foreign.String(), map[string]any{"role": "manager"})
		if resp.Status != http.StatusNotFound {
			t.Fatalf("status %d body %s", resp.Status, resp.Body)
		}
		if h.roleOf(t, seed.B.ID, seed.B.Viewer.ID) != "viewer" {
			t.Fatal("a cross-tenant PATCH changed the other organization's row")
		}
	})
}

// ---------------------------------------------------------------------------
// TEAM-T04 — removal revokes sessions
// ---------------------------------------------------------------------------

func TestTEAM_T04_RemovalRevokesSessions(t *testing.T) {
	h := newHarness(t)
	seed := testutil.SeedTwoOrgs(t, h.db)
	ctx := context.Background()

	h.loginSeeded(t, seed.A.Manager)
	victimSession := h.snapshotCookies()
	if resp := h.do(http.MethodGet, "/v1/organization", nil); resp.Status != http.StatusOK {
		t.Fatalf("precondition: status %d body %s", resp.Status, resp.Body)
	}

	var epochBefore int
	if err := h.db.AdminPool.QueryRow(ctx, `select token_epoch from users where id = $1`,
		seed.A.Manager.ID).Scan(&epochBefore); err != nil {
		t.Fatalf("epoch before: %v", err)
	}

	h.loginSeeded(t, seed.A.Admin)
	memberID := h.membershipIDOf(t, seed.A.ID, seed.A.Manager.ID)
	if resp := h.do(http.MethodDelete, "/v1/members/"+memberID.String(), nil); resp.Status != http.StatusNoContent {
		t.Fatalf("remove: status %d body %s", resp.Status, resp.Body)
	}

	t.Run("the membership row is gone", func(t *testing.T) {
		if n := h.countRows(t, `select count(*) from memberships where id = $1`, memberID); n != 0 {
			t.Fatalf("%d membership rows survive", n)
		}
	})

	t.Run("token_epoch was bumped and every refresh token revoked", func(t *testing.T) {
		var epochAfter int
		if err := h.db.AdminPool.QueryRow(ctx, `select token_epoch from users where id = $1`,
			seed.A.Manager.ID).Scan(&epochAfter); err != nil {
			t.Fatalf("epoch after: %v", err)
		}
		if epochAfter != epochBefore+1 {
			t.Fatalf("token_epoch = %d, want %d", epochAfter, epochBefore+1)
		}
		live := h.countRows(t,
			`select count(*) from refresh_tokens where user_id = $1 and revoked_at is null`,
			seed.A.Manager.ID)
		if live != 0 {
			t.Fatalf("%d refresh tokens are still live", live)
		}
	})

	// The step that is easiest to forget: web.Authenticate reads the epoch from
	// Redis with a 30-day TTL and only falls back to Postgres on a MISS. Without
	// the post-commit rewrite the cached value would keep honouring the removed
	// member's access tokens for up to a month.
	t.Run("the Redis epoch cache was rewritten post-commit", func(t *testing.T) {
		raw, err := h.rdb.Get(ctx, "auth:epoch:"+seed.A.Manager.ID.String()).Result()
		if err != nil {
			t.Fatalf("auth:epoch key is absent after a removal: %v", err)
		}
		cached, err := strconv.Atoi(raw)
		if err != nil {
			t.Fatalf("auth:epoch value %q is not an integer", raw)
		}
		if cached != epochBefore+1 {
			t.Fatalf("cached epoch = %d, want %d — the stale value would keep the "+
				"removed member's access token alive", cached, epochBefore+1)
		}
	})

	t.Run("the removed member's next request is 401", func(t *testing.T) {
		h.restoreCookies(victimSession)
		resp := h.do(http.MethodGet, "/v1/organization", nil)
		if resp.Status != http.StatusUnauthorized {
			t.Fatalf("status %d body %s, want 401", resp.Status, resp.Body)
		}
		if resp.APIError(t).Error.Code != web.CodeUnauthenticated {
			t.Errorf("code = %q", resp.APIError(t).Error.Code)
		}
	})

	t.Run("they cannot refresh their way back in", func(t *testing.T) {
		h.restoreCookies(victimSession)
		resp := h.do(http.MethodPost, "/v1/auth/refresh", nil)
		if resp.Status != http.StatusUnauthorized {
			t.Fatalf("refresh: status %d body %s, want 401", resp.Status, resp.Body)
		}
	})
}

func TestRemoveMemberNotFoundIsNotForbidden(t *testing.T) {
	h := newHarness(t)
	seed := testutil.SeedTwoOrgs(t, h.db)
	h.loginSeeded(t, seed.A.Admin)

	foreign := h.membershipIDOf(t, seed.B.ID, seed.B.Manager.ID)
	if resp := h.do(http.MethodDelete, "/v1/members/"+foreign.String(), nil); resp.Status != http.StatusNotFound {
		t.Fatalf("cross-tenant delete: status %d body %s, want 404", resp.Status, resp.Body)
	}
	if n := h.countRows(t, `select count(*) from memberships where id = $1`, foreign); n != 1 {
		t.Fatal("a cross-tenant DELETE removed the other organization's row")
	}
	if resp := h.do(http.MethodDelete, "/v1/members/"+uuid.NewString(), nil); resp.Status != http.StatusNotFound {
		t.Fatalf("absent id: status %d, want 404", resp.Status)
	}
}

// ---------------------------------------------------------------------------
// Invitations — lifecycle, and the shipped UNIQUE-constraint smell
// ---------------------------------------------------------------------------

func TestInvitationLifecycle(t *testing.T) {
	h := newHarness(t)
	orgID, _ := h.freeOrg(t, "invites@example.test", "Invite Co", "invite-co")
	h.setPlan(orgID, "pro")

	inv, token := h.inviteToken(t, "sam@example.test", "manager")
	if inv.Status != "pending" || inv.Role != "manager" || inv.Email != "sam@example.test" {
		t.Fatalf("invitation = %+v", inv)
	}
	if inv.InvitedBy == nil || inv.InvitedBy.FullName == "" {
		t.Errorf("invited_by = %+v", inv.InvitedBy)
	}
	if !inv.ExpiresAt.After(time.Now().Add(6*24*time.Hour)) ||
		inv.ExpiresAt.After(time.Now().Add(8*24*time.Hour)) {
		t.Errorf("expires_at = %s, want about seven days out", inv.ExpiresAt)
	}
	if strings.Contains(string(h.do(http.MethodGet, "/v1/invitations", nil).Body), token) {
		t.Fatal("the plaintext token leaked into an API response")
	}

	t.Run("it is listed as pending", func(t *testing.T) {
		resp := h.do(http.MethodGet, "/v1/invitations", nil)
		if resp.Status != http.StatusOK {
			t.Fatalf("status %d body %s", resp.Status, resp.Body)
		}
		var page invitationsPage
		resp.JSON(t, &page)
		if page.Meta.Total != 1 || len(page.Data) != 1 || page.Data[0].Status != "pending" {
			t.Fatalf("page = %+v", page)
		}
	})

	t.Run("a duplicate invitation is 409 already_exists", func(t *testing.T) {
		resp := h.invite(t, "sam@example.test", "viewer")
		if resp.Status != http.StatusConflict {
			t.Fatalf("status %d body %s", resp.Status, resp.Body)
		}
		issues := fieldIssues(t, resp.APIError(t))
		if len(issues) != 1 || issues[0].Field != "email" || issues[0].Issue != "already_exists" {
			t.Errorf("issues = %+v", issues)
		}
	})

	t.Run("resend rotates the token and the old link stops working", func(t *testing.T) {
		resp := h.do(http.MethodPost, "/v1/invitations/"+inv.ID.String()+"/resend", nil)
		if resp.Status != http.StatusOK {
			t.Fatalf("status %d body %s", resp.Status, resp.Body)
		}
		var out invitationBody
		resp.JSON(t, &out)
		if out.ID != inv.ID {
			t.Fatalf("resend returned a different invitation")
		}
		fresh := h.lastInviteTokenFor(t, "sam@example.test")
		if fresh == token {
			t.Fatal("resend did not rotate the token")
		}
		if r := h.do(http.MethodGet, "/v1/invitations/lookup?token="+token, nil); r.Status != http.StatusBadRequest {
			t.Fatalf("the superseded link still resolves: status %d", r.Status)
		}
		if r := h.do(http.MethodGet, "/v1/invitations/lookup?token="+fresh, nil); r.Status != http.StatusOK {
			t.Fatalf("the fresh link does not resolve: status %d body %s", r.Status, r.Body)
		}
		token = fresh
	})

	t.Run("revoke DELETES the row rather than writing a terminal status", func(t *testing.T) {
		if resp := h.do(http.MethodDelete, "/v1/invitations/"+inv.ID.String(), nil); resp.Status != http.StatusNoContent {
			t.Fatalf("status %d body %s", resp.Status, resp.Body)
		}
		if n := h.countInvitations(t, orgID); n != 0 {
			t.Fatalf("%d invitation rows survive a revoke; the row must be deleted so a "+
				"second invite->revoke cycle does not collide on UNIQUE (organization_id, email, status)", n)
		}
		if resp := h.do(http.MethodDelete, "/v1/invitations/"+inv.ID.String(), nil); resp.Status != http.StatusNoContent {
			t.Fatalf("revoke must be idempotent: status %d", resp.Status)
		}
	})

	t.Run("a revoked link is dead", func(t *testing.T) {
		if r := h.do(http.MethodGet, "/v1/invitations/lookup?token="+token, nil); r.Status != http.StatusBadRequest {
			t.Fatalf("status %d body %s", r.Status, r.Body)
		}
	})

	t.Run("invite -> revoke -> re-invite is not a constraint collision", func(t *testing.T) {
		if resp := h.invite(t, "sam@example.test", "viewer"); resp.Status != http.StatusCreated {
			t.Fatalf("re-invite after a revoke: status %d body %s", resp.Status, resp.Body)
		}
	})

	t.Run("an accepted invitation cannot be revoked", func(t *testing.T) {
		id := h.countInvitations(t, orgID)
		_ = id
		var invID uuid.UUID
		if err := h.db.AdminPool.QueryRow(context.Background(),
			`select id from invitations where organization_id = $1 limit 1`, orgID).Scan(&invID); err != nil {
			t.Fatalf("read invitation: %v", err)
		}
		h.exec(`update invitations set status = 'accepted', accepted_at = now() where id = $1`, invID)
		resp := h.do(http.MethodDelete, "/v1/invitations/"+invID.String(), nil)
		if resp.Status != http.StatusConflict {
			t.Fatalf("status %d body %s", resp.Status, resp.Body)
		}
		var details map[string]string
		_ = json.Unmarshal(resp.APIError(t).Error.Details, &details)
		if details["status"] != "accepted" {
			t.Errorf("details = %s", resp.APIError(t).Error.Details)
		}
	})
}

// The shipped UNIQUE (organization_id, email, status) allows exactly one row
// per status per address, so a full invite -> accept -> remove -> re-invite
// cycle would collide on a second 'accepted' row. It must not.
func TestReInviteAfterAcceptAndRemove(t *testing.T) {
	h := newHarness(t)
	orgID, _ := h.freeOrg(t, "cycle-admin@example.test", "Cycle Co", "cycle-co")
	h.setPlan(orgID, "pro")

	joinerID := h.account(t, "Joiner", "joiner@example.test", "Joiner Co")

	join := func() {
		h.clearCookies()
		h.login("cycle-admin@example.test")
		_, token := h.inviteToken(t, "joiner@example.test", "manager")
		h.clearCookies()
		h.login("joiner@example.test")
		resp := h.do(http.MethodPost, "/v1/invitations/accept", map[string]any{"token": token})
		if resp.Status != http.StatusOK {
			t.Fatalf("accept: status %d body %s", resp.Status, resp.Body)
		}
	}

	join()
	if got := h.roleOf(t, orgID, joinerID); got != "manager" {
		t.Fatalf("role = %q", got)
	}

	h.clearCookies()
	h.login("cycle-admin@example.test")
	memberID := h.membershipIDOf(t, orgID, joinerID)
	if resp := h.do(http.MethodDelete, "/v1/members/"+memberID.String(), nil); resp.Status != http.StatusNoContent {
		t.Fatalf("remove: status %d body %s", resp.Status, resp.Body)
	}

	// Round two. This is the cycle the shipped constraint forbids unless
	// terminal rows are deleted rather than kept with a terminal status.
	join()
	if got := h.roleOf(t, orgID, joinerID); got != "manager" {
		t.Fatalf("second join: role = %q", got)
	}
}

// ---------------------------------------------------------------------------
// Email enumeration
// ---------------------------------------------------------------------------

// TEAM: the invite endpoint must not reveal whether an account exists for an
// address. The row is inserted and the mail queued either way.
func TestInviteDoesNotLeakAccountExistence(t *testing.T) {
	h := newHarness(t)
	orgID, _ := h.freeOrg(t, "enum-admin@example.test", "Enum Co", "enum-co")
	h.setPlan(orgID, "pro")

	// An address that definitely has an account, in a DIFFERENT organization.
	h.account(t, "Existing", "existing@example.test", "Existing Co")
	h.clearCookies()
	h.login("enum-admin@example.test")

	known := h.invite(t, "existing@example.test", "viewer")
	unknown := h.invite(t, "nobody-at-all@example.test", "viewer")

	if known.Status != unknown.Status || known.Status != http.StatusCreated {
		t.Fatalf("statuses differ: known %d, unknown %d", known.Status, unknown.Status)
	}

	shape := func(raw []byte) []string {
		var m map[string]json.RawMessage
		if err := json.Unmarshal(raw, &m); err != nil {
			t.Fatalf("decode %s: %v", raw, err)
		}
		keys := make([]string, 0, len(m))
		for k := range m {
			keys = append(keys, k)
		}
		return keys
	}
	a, b := shape(known.Body), shape(unknown.Body)
	sort.Strings(a)
	sort.Strings(b)
	if strings.Join(a, ",") != strings.Join(b, ",") {
		t.Fatalf("response shapes differ: %v vs %v", a, b)
	}
	// invited_by names the INVITER, who the admin already knows. Nothing about
	// the invitee beyond the address they typed may appear.
	for _, forbidden := range []string{"user_exists", "user_id", "account_exists", "invitee"} {
		if strings.Contains(string(known.Body), forbidden) {
			t.Errorf("the invite response leaks %q: %s", forbidden, known.Body)
		}
	}
	stripVolatile := func(raw []byte) string {
		var m map[string]json.RawMessage
		_ = json.Unmarshal(raw, &m)
		delete(m, "id")
		delete(m, "email")
		delete(m, "expires_at")
		delete(m, "created_at")
		out, _ := json.Marshal(m)
		return string(out)
	}
	if stripVolatile(known.Body) != stripVolatile(unknown.Body) {
		t.Fatalf("the two responses differ beyond the address and the ids:\n%s\n%s",
			stripVolatile(known.Body), stripVolatile(unknown.Body))
	}
}

func TestInviteYourselfIsAlreadyMember(t *testing.T) {
	h := newHarness(t)
	orgID, _ := h.freeOrg(t, "self-invite@example.test", "Self Co", "self-co")
	h.setPlan(orgID, "pro")

	resp := h.invite(t, "self-invite@example.test", "viewer")
	if resp.Status != http.StatusConflict {
		t.Fatalf("status %d body %s", resp.Status, resp.Body)
	}
	issues := fieldIssues(t, resp.APIError(t))
	if len(issues) != 1 || issues[0].Field != "email" || issues[0].Issue != "already_member" {
		t.Errorf("issues = %+v", issues)
	}
}

// ---------------------------------------------------------------------------
// TEAM-T05 — plan seats
// ---------------------------------------------------------------------------

func TestTEAM_T05_InviteHitsPlanQuota(t *testing.T) {
	h := newHarness(t)
	orgID, _ := h.freeOrg(t, "quota-admin@example.test", "Quota Co", "quota-co")
	_ = orgID

	// Free allows exactly one user, and the admin is that user.
	resp := h.invite(t, "second@example.test", "viewer")
	if resp.Status != http.StatusPaymentRequired {
		t.Fatalf("status %d body %s, want 402", resp.Status, resp.Body)
	}
	body := resp.APIError(t)
	if body.Error.Code != web.CodePlanLimit {
		t.Fatalf("code = %q", body.Error.Code)
	}
	var details web.PlanLimitDetails
	if err := json.Unmarshal(body.Error.Details, &details); err != nil {
		t.Fatalf("details %s: %v", body.Error.Details, err)
	}
	if details.Resource != "users" || details.Plan != "free" ||
		details.Limit == nil || *details.Limit != 1 {
		t.Fatalf("details = %+v", details)
	}
	if n := h.countRows(t, `select count(*) from invitations where organization_id = $1`, orgID); n != 0 {
		t.Fatalf("a 402 left %d invitation rows behind", n)
	}
}

// A pending invitation occupies a seat. Otherwise an admin sends invitations
// past the limit and the 402 lands on the invitee, who cannot upgrade anything.
func TestPendingInvitationConsumesASeat(t *testing.T) {
	h := newHarness(t)
	orgID, _ := h.freeOrg(t, "seats-admin@example.test", "Seats Co", "seats-co")
	h.setPlan(orgID, "pro")

	// Two members: the admin plus one who accepted.
	h.account(t, "Member Two", "seats-two@example.test", "Two Co")
	h.clearCookies()
	h.login("seats-admin@example.test")
	_, token := h.inviteToken(t, "seats-two@example.test", "manager")
	h.clearCookies()
	h.login("seats-two@example.test")
	if resp := h.do(http.MethodPost, "/v1/invitations/accept",
		map[string]any{"token": token}); resp.Status != http.StatusOK {
		t.Fatalf("accept: status %d body %s", resp.Status, resp.Body)
	}

	// Starter allows three users. Two members leaves exactly one seat.
	h.setPlan(orgID, "starter")
	h.clearCookies()
	h.login("seats-admin@example.test")

	// Create the third account BEFORE inviting it: signing up with an address
	// that already holds a pending invitation joins that organization instead
	// (the shipped docs/04 §2 edge case), which is a different path.
	h.account(t, "Member Three", "seats-three@example.test", "Three Co")
	h.clearCookies()
	h.login("seats-admin@example.test")

	if resp := h.invite(t, "seats-three@example.test", "viewer"); resp.Status != http.StatusCreated {
		t.Fatalf("the third seat must be available: status %d body %s", resp.Status, resp.Body)
	}
	thirdToken := h.lastInviteTokenFor(t, "seats-three@example.test")

	t.Run("the pending invitation shows up in the seat ledger", func(t *testing.T) {
		resp := h.do(http.MethodGet, "/v1/organization", nil)
		var got organizationBody
		resp.JSON(t, &got)
		if got.MemberCount != 2 || got.PendingInvitationCount != 1 {
			t.Fatalf("counts = %d members / %d pending", got.MemberCount, got.PendingInvitationCount)
		}
		if got.Seats.Used != 3 || got.Seats.Limit == nil || *got.Seats.Limit != 3 {
			t.Fatalf("seats = %+v, want 3 of 3 (2 members + 1 invited)", got.Seats)
		}
	})

	t.Run("a fourth invitation is 402, at the admin, not at the invitee", func(t *testing.T) {
		resp := h.invite(t, "seats-four@example.test", "viewer")
		if resp.Status != http.StatusPaymentRequired {
			t.Fatalf("status %d body %s, want 402", resp.Status, resp.Body)
		}
	})

	// The ordering that makes this work: accept_invitation runs BEFORE
	// CheckLimit, so the invitation being consumed is not counted against the
	// seat it is about to vacate. The reverse order 402s every legitimate
	// acceptance on a full-but-legal organization.
	t.Run("accepting a legitimate invitation does not spuriously 402", func(t *testing.T) {
		h.clearCookies()
		h.login("seats-three@example.test")
		resp := h.do(http.MethodPost, "/v1/invitations/accept", map[string]any{"token": thirdToken})
		if resp.Status != http.StatusOK {
			t.Fatalf("status %d body %s, want 200", resp.Status, resp.Body)
		}
	})

	t.Run("revoking frees the seat immediately", func(t *testing.T) {
		h.clearCookies()
		h.login("seats-admin@example.test")
		// Three members now; make room by removing one, then prove a revoke of
		// a pending invitation also returns its seat.
		h.setPlan(orgID, "pro")
		if resp := h.invite(t, "seats-five@example.test", "viewer"); resp.Status != http.StatusCreated {
			t.Fatalf("invite: status %d body %s", resp.Status, resp.Body)
		}
		var invID uuid.UUID
		if err := h.db.AdminPool.QueryRow(context.Background(),
			`select id from invitations where organization_id = $1 and email = 'seats-five@example.test'`,
			orgID).Scan(&invID); err != nil {
			t.Fatalf("read invitation: %v", err)
		}
		before := h.orgSeats(t)
		if resp := h.do(http.MethodDelete, "/v1/invitations/"+invID.String(), nil); resp.Status != http.StatusNoContent {
			t.Fatalf("revoke: status %d", resp.Status)
		}
		after := h.orgSeats(t)
		if after.Used != before.Used-1 {
			t.Fatalf("seats used went %d -> %d, want a drop of one", before.Used, after.Used)
		}
	})
}

func (h *harness) orgSeats(t *testing.T) seatsBody {
	t.Helper()
	resp := h.do(http.MethodGet, "/v1/organization", nil)
	if resp.Status != http.StatusOK {
		t.Fatalf("GET /organization: status %d body %s", resp.Status, resp.Body)
	}
	var got organizationBody
	resp.JSON(t, &got)
	return got.Seats
}

// An invitation that has lapsed frees its seat with no cron job, because the
// count carries expires_at > now().
func TestLapsedInvitationFreesItsSeat(t *testing.T) {
	h := newHarness(t)
	orgID, _ := h.freeOrg(t, "lapse-admin@example.test", "Lapse Co", "lapse-co")
	h.setPlan(orgID, "starter")

	if resp := h.invite(t, "lapse-one@example.test", "viewer"); resp.Status != http.StatusCreated {
		t.Fatalf("status %d body %s", resp.Status, resp.Body)
	}
	if used := h.orgSeats(t).Used; used != 2 {
		t.Fatalf("seats used = %d, want 2", used)
	}
	h.exec(`update invitations set expires_at = now() - interval '1 day'
	         where organization_id = $1`, orgID)
	if used := h.orgSeats(t).Used; used != 1 {
		t.Fatalf("seats used = %d after the invitation lapsed, want 1", used)
	}

	t.Run("the lapsed row is reported as expired and reaped on re-invite", func(t *testing.T) {
		resp := h.do(http.MethodGet, "/v1/invitations", nil)
		var page invitationsPage
		resp.JSON(t, &page)
		if len(page.Data) != 1 || page.Data[0].Status != "expired" {
			t.Fatalf("page = %+v", page)
		}
		if r := h.invite(t, "lapse-one@example.test", "manager"); r.Status != http.StatusCreated {
			t.Fatalf("re-inviting a lapsed address: status %d body %s", r.Status, r.Body)
		}
		if n := h.countInvitations(t, orgID); n != 1 {
			t.Fatalf("%d invitation rows, want exactly 1 after the lazy reap", n)
		}
	})
}

// ---------------------------------------------------------------------------
// TEAM-T01 / TEAM-T02 — lookup and accept
// ---------------------------------------------------------------------------

func TestTEAM_T01_AcceptWithAnExistingAccount(t *testing.T) {
	h := newHarness(t)
	orgID, _ := h.freeOrg(t, "join-admin@example.test", "Join Co", "join-co")
	h.setPlan(orgID, "pro")

	joinerID := h.account(t, "Joiner", "join-me@example.test", "Joiner Own Co")
	h.clearCookies()
	h.login("join-admin@example.test")
	_, token := h.inviteToken(t, "join-me@example.test", "manager")

	t.Run("the public lookup renders the invitation before any session exists", func(t *testing.T) {
		h.clearCookies()
		resp := h.do(http.MethodGet, "/v1/invitations/lookup?token="+token, nil)
		if resp.Status != http.StatusOK {
			t.Fatalf("status %d body %s", resp.Status, resp.Body)
		}
		var got invitationPreviewBody
		resp.JSON(t, &got)
		if got.Organization.Name != "Join Co" || got.Role != "manager" ||
			got.Email != "join-me@example.test" || got.InvitedBy == "" {
			t.Fatalf("preview = %+v", got)
		}
		if strings.Contains(string(resp.Body), orgID.String()) {
			t.Error("the public preview leaks the organization id")
		}
	})

	t.Run("POST /invitations/lookup keeps the token out of the query string", func(t *testing.T) {
		h.clearCookies()
		resp := h.do(http.MethodPost, "/v1/invitations/lookup", map[string]any{"token": token})
		if resp.Status != http.StatusOK {
			t.Fatalf("status %d body %s", resp.Status, resp.Body)
		}
	})

	t.Run("accept requires a session", func(t *testing.T) {
		h.clearCookies()
		resp := h.do(http.MethodPost, "/v1/invitations/accept", map[string]any{"token": token})
		if resp.Status != http.StatusUnauthorized {
			t.Fatalf("status %d body %s, want 401", resp.Status, resp.Body)
		}
	})

	t.Run("the invitation must match the session's address", func(t *testing.T) {
		h.clearCookies()
		h.login("join-admin@example.test")
		resp := h.do(http.MethodPost, "/v1/invitations/accept", map[string]any{"token": token})
		if resp.Status != http.StatusForbidden {
			t.Fatalf("status %d body %s, want 403", resp.Status, resp.Body)
		}
		issues := fieldIssues(t, resp.APIError(t))
		if len(issues) != 1 || issues[0].Issue != "invitation_mismatch" {
			t.Errorf("issues = %+v", issues)
		}
	})

	t.Run("the invitee joins", func(t *testing.T) {
		h.clearCookies()
		h.login("join-me@example.test")
		resp := h.do(http.MethodPost, "/v1/invitations/accept", map[string]any{"token": token})
		if resp.Status != http.StatusOK {
			t.Fatalf("status %d body %s", resp.Status, resp.Body)
		}
		var got acceptResultBody
		resp.JSON(t, &got)
		if got.Organization.ID != orgID || got.Organization.Slug != "join-co" || got.Role != "manager" {
			t.Fatalf("result = %+v", got)
		}
		if role := h.roleOf(t, orgID, joinerID); role != "manager" {
			t.Fatalf("membership role = %q", role)
		}
		var status string
		if err := h.db.AdminPool.QueryRow(context.Background(),
			`select status::text from invitations where token_hash = $1`,
			web.HashToken(token)).Scan(&status); err != nil {
			t.Fatalf("invitation status: %v", err)
		}
		if status != "accepted" {
			t.Fatalf("invitation status = %q", status)
		}
	})

	t.Run("the link is single use", func(t *testing.T) {
		resp := h.do(http.MethodPost, "/v1/invitations/accept", map[string]any{"token": token})
		if resp.Status != http.StatusBadRequest {
			t.Fatalf("status %d body %s, want 400", resp.Status, resp.Body)
		}
		issues := fieldIssues(t, resp.APIError(t))
		if len(issues) != 1 || issues[0].Issue != "invalid_or_expired" {
			t.Errorf("issues = %+v", issues)
		}
	})

	t.Run("the joiner keeps their own organization too", func(t *testing.T) {
		n := h.countRows(t, `select count(*) from memberships where user_id = $1`, joinerID)
		if n != 2 {
			t.Fatalf("the joiner has %d memberships, want 2", n)
		}
	})
}

// The new-account branch is auth's shipped signup path (docs/04 §2): signing up
// with an address that holds a pending invitation joins that organization with
// no organization-name step. This feature must be CONSISTENT with it, not
// duplicate it — so the assertion here is that an invitation created through
// OUR endpoint lands a new signup in the inviting organization with the
// invited role.
func TestTEAM_T01_AcceptByCreatingAnAccount(t *testing.T) {
	h := newHarness(t)
	orgID, _ := h.freeOrg(t, "signup-admin@example.test", "Signup Co", "signup-co")
	h.setPlan(orgID, "pro")

	_, token := h.inviteToken(t, "brand-new@example.test", "viewer")

	h.clearCookies()
	resp := h.do(http.MethodPost, "/v1/auth/signup", map[string]any{
		"full_name": "Brand New", "email": "brand-new@example.test",
		"password": testPassword, "invitation_token": token,
		// No organization_name at all: the org is pre-linked.
	})
	if resp.Status != http.StatusCreated {
		t.Fatalf("signup: status %d body %s", resp.Status, resp.Body)
	}
	var out struct {
		Organization struct {
			ID   uuid.UUID `json:"id"`
			Slug string    `json:"slug"`
		} `json:"organization"`
		JoinedViaInvitation bool `json:"joined_via_invitation"`
	}
	resp.JSON(t, &out)
	if !out.JoinedViaInvitation || out.Organization.ID != orgID {
		t.Fatalf("signup did not join the inviting organization: %+v", out)
	}
	if role := h.roleOf(t, orgID, h.userIDOf("brand-new@example.test")); role != "viewer" {
		t.Fatalf("role = %q, want viewer", role)
	}
	if n := h.countRows(t, `select count(*) from organizations`); n != 1 {
		t.Fatalf("%d organizations exist; the invited signup created one of its own", n)
	}
}

// TEAM-T02 — an expired or revoked link gives one friendly, indistinguishable
// error on both the lookup and the accept.
func TestTEAM_T02_DeadLinksAreIndistinguishable(t *testing.T) {
	h := newHarness(t)
	orgID, _ := h.freeOrg(t, "dead-admin@example.test", "Dead Co", "dead-co")
	h.setPlan(orgID, "pro")

	h.account(t, "Dead Link", "dead-link@example.test", "Dead Link Co")
	h.clearCookies()
	h.login("dead-admin@example.test")

	_, expiredToken := h.inviteToken(t, "dead-link@example.test", "viewer")
	h.exec(`update invitations set expires_at = now() - interval '1 day'
	         where organization_id = $1 and email = 'dead-link@example.test'`, orgID)

	// A second, then revoked, address.
	h.account(t, "Revoked", "revoked-link@example.test", "Revoked Co")
	h.clearCookies()
	h.login("dead-admin@example.test")
	revokedInv, revokedToken := h.inviteToken(t, "revoked-link@example.test", "viewer")
	if resp := h.do(http.MethodDelete, "/v1/invitations/"+revokedInv.ID.String(), nil); resp.Status != http.StatusNoContent {
		t.Fatalf("revoke: status %d", resp.Status)
	}

	cases := []struct{ name, token string }{
		{"expired", expiredToken},
		{"revoked", revokedToken},
		{"unknown", "a-token-that-was-never-issued"},
		{"empty", ""},
	}

	var bodies []string
	for _, c := range cases {
		t.Run("lookup/"+c.name, func(t *testing.T) {
			h.clearCookies()
			resp := h.do(http.MethodGet, "/v1/invitations/lookup?token="+c.token, nil)
			if resp.Status != http.StatusBadRequest {
				t.Fatalf("status %d body %s, want 400", resp.Status, resp.Body)
			}
			body := resp.APIError(t)
			if body.Error.Code != web.CodeValidation {
				t.Fatalf("code = %q, want VALIDATION_ERROR (400, never 422)", body.Error.Code)
			}
			issues := fieldIssues(t, body)
			if len(issues) != 1 || issues[0].Field != "token" || issues[0].Issue != "invalid_or_expired" {
				t.Fatalf("issues = %+v", issues)
			}
			bodies = append(bodies, string(resp.Body))
		})
	}
	for i := 1; i < len(bodies); i++ {
		if bodies[i] != bodies[0] {
			t.Fatalf("the failure modes are distinguishable:\n%s\n%s", bodies[0], bodies[i])
		}
	}

	t.Run("accept answers the same way", func(t *testing.T) {
		h.clearCookies()
		h.login("dead-link@example.test")
		for _, c := range cases {
			resp := h.do(http.MethodPost, "/v1/invitations/accept", map[string]any{"token": c.token})
			if resp.Status != http.StatusBadRequest {
				t.Fatalf("%s: status %d body %s", c.name, resp.Status, resp.Body)
			}
		}
	})
}

// ---------------------------------------------------------------------------
// Cross-tenant invitations
// ---------------------------------------------------------------------------

func TestInvitationTenantIsolation(t *testing.T) {
	h := newHarness(t)
	seed := testutil.SeedTwoOrgs(t, h.db)
	ctx := context.Background()

	var foreignInv uuid.UUID
	if err := h.db.AdminPool.QueryRow(ctx,
		`select id from invitations where organization_id = $1 limit 1`, seed.B.ID).
		Scan(&foreignInv); err != nil {
		t.Fatalf("read org B invitation: %v", err)
	}

	h.loginSeeded(t, seed.A.Admin)

	t.Run("another organization's invitations are not listed", func(t *testing.T) {
		resp := h.do(http.MethodGet, "/v1/invitations", nil)
		var page invitationsPage
		resp.JSON(t, &page)
		for _, inv := range page.Data {
			if inv.ID == foreignInv {
				t.Fatal("org B's invitation leaked into org A's list")
			}
			if strings.Contains(inv.Email, "org-b") {
				t.Fatalf("cross-tenant invitation leaked: %s", inv.Email)
			}
		}
	})

	t.Run("resending another organization's invitation is 404", func(t *testing.T) {
		resp := h.do(http.MethodPost, "/v1/invitations/"+foreignInv.String()+"/resend", nil)
		if resp.Status != http.StatusNotFound {
			t.Fatalf("status %d body %s, want 404", resp.Status, resp.Body)
		}
	})

	t.Run("revoking another organization's invitation is a no-op 204", func(t *testing.T) {
		resp := h.do(http.MethodDelete, "/v1/invitations/"+foreignInv.String(), nil)
		if resp.Status != http.StatusNoContent {
			t.Fatalf("status %d body %s, want 204", resp.Status, resp.Body)
		}
		if n := h.countRows(t, `select count(*) from invitations where id = $1`, foreignInv); n != 1 {
			t.Fatal("a cross-tenant revoke deleted the other organization's row")
		}
	})
}

// ---------------------------------------------------------------------------
// SET-01 — organization logo
// ---------------------------------------------------------------------------

func TestSET_01_OrganizationLogo(t *testing.T) {
	h := newHarness(t, harnessOpts{withMedia: true})
	orgID, _ := h.freeOrg(t, "logo-admin@example.test", "Logo Co", "logo-co")

	key := h.upload(t, "image/png", fixturePNG(t, 128, 128))
	resp := h.do(http.MethodPatch, "/v1/organization", map[string]any{"logo_storage_key": key})
	if resp.Status != http.StatusOK {
		t.Fatalf("status %d body %s", resp.Status, resp.Body)
	}
	var got organizationBody
	resp.JSON(t, &got)
	if got.LogoURL == nil {
		t.Fatal("logo_url is still null")
	}
	if !strings.Contains(*got.LogoURL, "/orgs/"+orgID.String()+"/logos/") {
		t.Fatalf("logo_url = %q, want the per-org logos prefix", *got.LogoURL)
	}
	if !strings.HasSuffix(*got.LogoURL, ".png") {
		t.Fatalf("logo_url = %q, want a server-derived extension", *got.LogoURL)
	}

	t.Run("no product_images row was written", func(t *testing.T) {
		if n := h.countRows(t, `select count(*) from product_images`); n != 0 {
			t.Fatalf("%d product_images rows exist; a logo is not a product image", n)
		}
	})

	t.Run("the pending object is gone and the promoted one is servable", func(t *testing.T) {
		if keys := h.objectsUnder(t, key); len(keys) != 0 {
			t.Errorf("the unverified copy survived: %v", keys)
		}
		if keys := h.objectsUnder(t, "orgs/"+orgID.String()+"/logos/"); len(keys) == 0 {
			t.Error("nothing was promoted into the logos prefix")
		}
	})

	t.Run("the same key cannot be replayed", func(t *testing.T) {
		resp := h.do(http.MethodPatch, "/v1/organization", map[string]any{"logo_storage_key": key})
		if resp.Status != http.StatusBadRequest {
			t.Fatalf("status %d body %s", resp.Status, resp.Body)
		}
	})

	t.Run("bytes that are not an accepted image are refused", func(t *testing.T) {
		// Declared as PNG at presign, but the bytes are a bomb header whose
		// dimensions blow the logo budget.
		p := h.presign(t, "bomb.png", "image/png", len(fixturePNGBomb()))
		var grant presignResponse
		p.JSON(t, &grant)
		if code := h.uploadToStorage(t, grant, fixturePNGBomb(), "image/png"); code >= 400 {
			t.Fatalf("storage rejected the fixture: %d", code)
		}
		resp := h.do(http.MethodPatch, "/v1/organization",
			map[string]any{"logo_storage_key": grant.StorageKey})
		if resp.Status != http.StatusBadRequest {
			t.Fatalf("status %d body %s", resp.Status, resp.Body)
		}
	})

	t.Run("another organization's key is refused", func(t *testing.T) {
		foreign := "orgs/" + uuid.NewString() + "/pending/AAAAAAAAAAAAAAAAAAAAAA"
		resp := h.do(http.MethodPatch, "/v1/organization",
			map[string]any{"logo_storage_key": foreign})
		if resp.Status != http.StatusBadRequest {
			t.Fatalf("status %d body %s", resp.Status, resp.Body)
		}
	})

	t.Run("null clears the logo", func(t *testing.T) {
		resp := h.do(http.MethodPatch, "/v1/organization", map[string]any{"logo_storage_key": nil})
		if resp.Status != http.StatusOK {
			t.Fatalf("status %d body %s", resp.Status, resp.Body)
		}
		var out organizationBody
		resp.JSON(t, &out)
		if out.LogoURL != nil {
			t.Fatalf("logo_url = %q, want null", *out.LogoURL)
		}
	})
}
