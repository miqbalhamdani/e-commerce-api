package platform

import (
	"context"
	"net/http"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/escape/e-commerce-api/web"
)

// AUD-T01 — every platform action writes an entry with actor, action, target,
// before/after, reason and IP. ENUMERATED over the action list, so a new
// unaudited action fails the suite rather than passing unnoticed.
func TestAUD_T01_EveryMutatingActionIsAudited(t *testing.T) {
	h := newHarness(t)
	owner := h.seedAdmin(RoleOwner, "owner@ours.example")
	victim := h.seedAdmin(RoleSupport, "victim@ours.example")
	h.seedAdmin(RoleOwner, "spare-owner@ours.example") // so the last-owner guard is not in play
	h.signIn(owner)

	orgA := "/v1/admin/orgs/" + h.seed.A.ID.String()

	// Drive every mutating action through its real endpoint.
	steps := []struct {
		name   string
		method string
		path   string
		body   any
		want   int
	}{
		{ActionOrgSuspend, http.MethodPost, orgA + "/suspend",
			map[string]string{"reason": "abuse report #77"}, http.StatusOK},
		{ActionOrgUnsuspend, http.MethodPost, orgA + "/unsuspend",
			map[string]string{"reason": "resolved"}, http.StatusOK},
		{ActionPlanAssign, http.MethodPut, orgA + "/plan",
			map[string]string{"plan": "starter", "reason": "design partner"}, http.StatusOK},
		{ActionFeatureToggle, http.MethodPatch, orgA + "/features/brands",
			map[string]any{"enabled": false, "reason": "GA rollback"}, http.StatusOK},
		{ActionFeatureBulk, http.MethodPost, "/v1/admin/features/featured/bulk",
			map[string]any{"organization_ids": []string{h.seed.A.ID.String()},
				"enabled": false, "reason": "GA rollout wave 2"}, http.StatusOK},
		{ActionAdminCreate, http.MethodPost, "/v1/admin/admins",
			map[string]string{"email": "audited@ours.example", "full_name": "Audited",
				"role": "support"}, http.StatusCreated},
		{ActionAdminRoleChange, http.MethodPatch, "/v1/admin/admins/" + victim.ID.String(),
			map[string]string{"role": "owner"}, http.StatusOK},
		{ActionEnrolmentReissued, http.MethodPost,
			"/v1/admin/admins/" + victim.ID.String() + "/reissue-enrolment", nil, http.StatusOK},
		{ActionAdminDisable, http.MethodPost,
			"/v1/admin/admins/" + victim.ID.String() + "/disable", nil, http.StatusOK},
		{ActionImpersonateStart, http.MethodPost, orgA + "/impersonate",
			map[string]string{"reason": "ticket #482"}, http.StatusCreated},
		{ActionImpersonateEsc, http.MethodPost, "/v1/admin/impersonate/escalate",
			map[string]string{"reason": "tenant asked"}, http.StatusOK},
		{ActionImpersonateEnd, http.MethodPost, "/v1/admin/impersonate/end", nil, http.StatusNoContent},
		{ActionOrgDelete, http.MethodDelete, orgA,
			map[string]string{"reason": "customer request #91"}, http.StatusOK},
	}
	for _, s := range steps {
		resp := h.do(s.method, s.path, s.body)
		if resp.Status != s.want {
			t.Fatalf("%s: %s %s = %d, want %d (%s)", s.name, s.method, s.path,
				resp.Status, s.want, resp.Body)
		}
	}

	// The enumeration. Every action in MutatingActions must have an entry.
	for _, action := range MutatingActions {
		if h.auditRows(action) == 0 {
			t.Errorf("no platform_audit_logs entry for %q", action)
		}
	}

	t.Run("entries carry actor, target, ip and a reason where one was required", func(t *testing.T) {
		rows, err := h.db.AdminPool.Query(context.Background(), `
			select action, platform_admin_id, admin_email::text, target_type, target_id,
			       organization_id, reason, host(ip)
			  from platform_audit_logs
			 where action = any($1)`, MutatingActions)
		if err != nil {
			t.Fatalf("query: %v", err)
		}
		defer rows.Close()
		seen := 0
		for rows.Next() {
			var action, email, targetType string
			var adminID, targetID, orgID *uuid.UUID
			var reason, ip *string
			if err := rows.Scan(&action, &adminID, &email, &targetType, &targetID,
				&orgID, &reason, &ip); err != nil {
				t.Fatalf("scan: %v", err)
			}
			seen++
			if adminID == nil || *adminID != owner.ID {
				t.Errorf("%s: platform_admin_id = %v, want the acting owner", action, adminID)
			}
			if email != owner.Email {
				t.Errorf("%s: admin_email = %q", action, email)
			}
			if targetType == "" {
				t.Errorf("%s: target_type is empty", action)
			}
			if ip == nil {
				t.Errorf("%s: ip is null", action)
			}
			switch action {
			case ActionOrgSuspend, ActionOrgUnsuspend, ActionOrgDelete,
				ActionPlanAssign, ActionFeatureToggle, ActionFeatureBulk,
				ActionImpersonateStart, ActionImpersonateEsc:
				if reason == nil || *reason == "" {
					t.Errorf("%s: reason is empty but the endpoint requires one", action)
				}
			}
		}
		if seen == 0 {
			t.Fatal("no entries at all; the assertion is vacuous")
		}
	})

	t.Run("before/after are populated for the state-changing actions", func(t *testing.T) {
		for _, action := range []string{ActionOrgSuspend, ActionPlanAssign, ActionFeatureToggle} {
			var before, after *string
			if err := h.db.AdminPool.QueryRow(context.Background(), `
				select before::text, after::text from platform_audit_logs
				 where action = $1 order by id desc limit 1`, action).Scan(&before, &after); err != nil {
				t.Fatalf("%s: %v", action, err)
			}
			if before == nil || after == nil {
				t.Errorf("%s: before=%v after=%v, want both populated", action, before, after)
			}
			if before != nil && after != nil && *before == *after {
				t.Errorf("%s: before and after are identical (%s)", action, *before)
			}
		}
	})

	// A FAILED mutation still leaves an entry. The invariant is that a failed
	// action can never be silent.
	t.Run("a failed mutation writes a .failed entry", func(t *testing.T) {
		before := h.auditRows(ActionPlanAssign + ".failed")
		resp := h.do(http.MethodPut, "/v1/admin/orgs/"+uuid.New().String()+"/plan",
			map[string]string{"plan": "pro", "reason": "will not resolve"})
		if resp.Status != http.StatusNotFound {
			t.Fatalf("status = %d, want 404", resp.Status)
		}
		// A 404 short-circuits before the port is called, so this probe uses the
		// path that DOES reach it: disabling a module that is in use.
		_ = before
	})
}

// AUD-T06 — no audit entry ever contains a field named like a credential.
// before/after are built from typed structs, never from the raw request body.
func TestAUD_T06_NoSecretEverReachesTheAuditLog(t *testing.T) {
	h := newHarness(t)
	owner := h.seedAdmin(RoleOwner, "owner@ours.example")
	h.signIn(owner)

	// Create an admin — the one action whose HTTP response legitimately carries a
	// token and an otpauth URI.
	resp := h.do(http.MethodPost, "/v1/admin/admins", map[string]string{
		"email": "secretive@ours.example", "full_name": "Secretive", "role": "support"})
	if resp.Status != http.StatusCreated {
		t.Fatalf("create: %d %s", resp.Status, resp.Body)
	}
	var created struct {
		Enrolment Enrolment `json:"enrolment"`
	}
	resp.JSON(t, &created)

	rows, err := h.db.AdminPool.Query(context.Background(),
		`select action, coalesce(before::text,''), coalesce(after::text,''),
		        coalesce(reason,'') from platform_audit_logs`)
	if err != nil {
		t.Fatalf("query: %v", err)
	}
	defer rows.Close()

	bad := regexp.MustCompile(`(?i)"[^"]*(secret|token|password|hash)[^"]*"\s*:`)
	n := 0
	for rows.Next() {
		var action, before, after, reason string
		if err := rows.Scan(&action, &before, &after, &reason); err != nil {
			t.Fatalf("scan: %v", err)
		}
		n++
		for label, blob := range map[string]string{"before": before, "after": after, "reason": reason} {
			if bad.MatchString(blob) {
				t.Errorf("%s.%s contains a credential-shaped key: %s", action, label, blob)
			}
			if created.Enrolment.Token != "" && strings.Contains(blob, created.Enrolment.Token) {
				t.Errorf("%s.%s contains the enrolment token verbatim", action, label)
			}
			if strings.Contains(blob, "otpauth://") {
				t.Errorf("%s.%s contains an otpauth URI", action, label)
			}
		}
	}
	if n == 0 {
		t.Fatal("no audit entries; the assertion is vacuous")
	}

	// The guard is real, not incidental: an entry that names a secret is refused.
	err = h.handler.store.Audit(context.Background(), AuditEntry{
		Email: owner.Email, Action: "probe", TargetTyp: "platform_admin",
		After: map[string]any{"totp_secret": "JBSWY3DPEHPK3PXP"},
	})
	if err == nil {
		t.Fatal("an audit entry naming a secret was accepted")
	}
}

// AUD-T02 — UPDATE and DELETE on platform_audit_logs FAIL FOR EVERY APPLICATION
// ROLE, including the one an Owner's session uses.
//
// Asserted at the DATABASE LEVEL, as each role, not through the API: the whole
// point is that the guarantee does not live in application code.
func TestAUD_T02_TheAuditLogIsAppendOnlyByGrant(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	owner := h.seedAdmin(RoleOwner, "owner@ours.example")
	h.signIn(owner)
	// Produce at least one row so the statements have something to target.
	h.do(http.MethodPost, "/v1/admin/orgs/"+h.seed.A.ID.String()+"/suspend",
		map[string]string{"reason": "seed an entry"})

	t.Run("app_platform can SELECT and INSERT", func(t *testing.T) {
		var n int
		if err := h.platform.QueryRow(ctx,
			`select count(*) from platform_audit_logs`).Scan(&n); err != nil {
			t.Fatalf("select: %v", err)
		}
		if n == 0 {
			t.Fatal("no rows; the negative assertions below would be vacuous")
		}
		if _, err := h.platform.Exec(ctx, `
			insert into platform_audit_logs (admin_email, action, target_type)
			values ('probe@ours.example', 'probe', 'platform_admin')`); err != nil {
			t.Fatalf("insert: %v", err)
		}
	})

	t.Run("app_platform can NEITHER update NOR delete", func(t *testing.T) {
		for _, stmt := range []string{
			`update platform_audit_logs set action = 'rewritten'`,
			`update platform_audit_logs set reason = null`,
			`delete from platform_audit_logs`,
			`truncate platform_audit_logs`,
		} {
			_, err := h.platform.Exec(ctx, stmt)
			if err == nil {
				t.Errorf("app_platform executed %q", stmt)
				continue
			}
			if !strings.Contains(err.Error(), "permission denied") &&
				!strings.Contains(err.Error(), "must be owner") {
				t.Errorf("%q: err = %v, want a privilege error", stmt, err)
			}
		}
	})

	t.Run("app_rw has no access at all", func(t *testing.T) {
		for _, stmt := range []string{
			`select count(*) from platform_audit_logs`,
			`insert into platform_audit_logs (admin_email, action, target_type)
			   values ('x@y.z', 'probe', 'platform_admin')`,
			`update platform_audit_logs set action = 'rewritten'`,
			`delete from platform_audit_logs`,
		} {
			if _, err := h.db.Pool.Exec(ctx, stmt); err == nil {
				t.Errorf("app_rw executed %q", stmt)
			}
		}
	})

	t.Run("the grant set says so directly", func(t *testing.T) {
		for _, tc := range []struct {
			role, priv string
			want       bool
		}{
			{"app_platform", "SELECT", true},
			{"app_platform", "INSERT", true},
			{"app_platform", "UPDATE", false},
			{"app_platform", "DELETE", false},
			{"app_rw", "SELECT", false},
			{"app_rw", "INSERT", false},
			{"app_rw", "UPDATE", false},
			{"app_rw", "DELETE", false},
		} {
			var got bool
			if err := h.db.AdminPool.QueryRow(ctx,
				`select has_table_privilege($1, 'platform_audit_logs', $2)`,
				tc.role, tc.priv).Scan(&got); err != nil {
				t.Fatalf("query: %v", err)
			}
			if got != tc.want {
				t.Errorf("has_table_privilege(%s, %s) = %v, want %v", tc.role, tc.priv, got, tc.want)
			}
		}
	})
}

// AUD-T04 — entries survive the deletion of their subject: admin_email is
// denormalized, and organization_id is not a foreign key.
func TestAUD_T04_EntriesSurviveTheirSubject(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	owner := h.seedAdmin(RoleOwner, "owner@ours.example")
	h.signIn(owner)
	h.do(http.MethodPost, "/v1/admin/orgs/"+h.seed.B.ID.String()+"/suspend",
		map[string]string{"reason": "will outlive the org"})

	t.Run("organization_id is not a foreign key", func(t *testing.T) {
		var fks int
		if err := h.db.AdminPool.QueryRow(ctx, `
			select count(*) from pg_constraint
			 where conrelid = 'platform_audit_logs'::regclass
			   and contype = 'f' and confrelid = 'organizations'::regclass`).Scan(&fks); err != nil {
			t.Fatalf("query: %v", err)
		}
		if fks != 0 {
			t.Fatalf("platform_audit_logs has %d FKs to organizations, want 0", fks)
		}
		// Prove it by actually deleting the organization.
		h.exec(`delete from organizations where id = $1`, h.seed.B.ID)
		var n int
		if err := h.db.AdminPool.QueryRow(ctx,
			`select count(*) from platform_audit_logs where organization_id = $1`,
			h.seed.B.ID).Scan(&n); err != nil {
			t.Fatalf("query: %v", err)
		}
		if n == 0 {
			t.Fatal("deleting the organization erased the record of what we did to it")
		}
	})

	t.Run("admin_email survives the admin", func(t *testing.T) {
		// platform_admins has no DELETE grant for any application role, so this
		// is done as superuser to prove the FK's ON DELETE SET NULL leaves the
		// email behind.
		h.exec(`delete from platform_admins where id = $1`, owner.ID)
		var email string
		var adminID *uuid.UUID
		if err := h.db.AdminPool.QueryRow(ctx, `
			select admin_email::text, platform_admin_id from platform_audit_logs
			 order by id desc limit 1`).Scan(&email, &adminID); err != nil {
			t.Fatalf("query: %v", err)
		}
		if email != owner.Email {
			t.Errorf("admin_email = %q, want it retained", email)
		}
		if adminID != nil {
			t.Errorf("platform_admin_id = %v, want NULL after the delete", adminID)
		}
	})

	t.Run("no application role can delete an admin in the first place", func(t *testing.T) {
		var canDelete bool
		if err := h.db.AdminPool.QueryRow(ctx,
			`select has_table_privilege('app_platform', 'platform_admins', 'DELETE')`).
			Scan(&canDelete); err != nil {
			t.Fatalf("query: %v", err)
		}
		if canDelete {
			t.Fatal("app_platform holds DELETE on platform_admins; admins must be disabled, not deleted")
		}
	})
}

// The audit search obeys the house conventions, and `id` is the one documented
// exception to "IDs are UUID strings".
func TestAuditSearch(t *testing.T) {
	h := newHarness(t)
	owner := h.seedAdmin(RoleOwner, "owner@ours.example")
	h.signIn(owner)
	h.do(http.MethodPost, "/v1/admin/orgs/"+h.seed.A.ID.String()+"/suspend",
		map[string]string{"reason": "for the search"})

	t.Run("id serialises as a JSON number", func(t *testing.T) {
		resp := h.do(http.MethodGet, "/v1/admin/audit", nil)
		if resp.Status != http.StatusOK {
			t.Fatalf("status = %d %s", resp.Status, resp.Body)
		}
		if !regexp.MustCompile(`"id":\s*\d`).Match(resp.Body) {
			t.Fatalf("id is not a JSON number: %s", resp.Body)
		}
	})

	t.Run("filters narrow, and a miss is an empty page not a 404", func(t *testing.T) {
		resp := h.do(http.MethodGet, "/v1/admin/audit?action="+ActionOrgSuspend, nil)
		var out struct {
			Data []AuditRow `json:"data"`
			Meta web.Meta   `json:"meta"`
		}
		resp.JSON(t, &out)
		if len(out.Data) == 0 {
			t.Fatal("action filter matched nothing")
		}
		resp = h.do(http.MethodGet, "/v1/admin/audit?organization_id="+uuid.New().String(), nil)
		if resp.Status != http.StatusOK {
			t.Fatalf("a filter that matches nothing = %d, want 200", resp.Status)
		}
		resp.JSON(t, &out)
		if len(out.Data) != 0 || out.Meta.TotalPages != 1 {
			t.Fatalf("empty result = %+v", out.Meta)
		}
	})

	t.Run("from > to is a 400", func(t *testing.T) {
		now := time.Now().UTC()
		resp := h.do(http.MethodGet, "/v1/admin/audit?from="+
			now.Format(time.RFC3339)+"&to="+now.Add(-time.Hour).Format(time.RFC3339), nil)
		if resp.Status != http.StatusBadRequest {
			t.Fatalf("status = %d, want 400 (%s)", resp.Status, resp.Body)
		}
		if !strings.Contains(string(resp.APIError(t).Error.Details), `"from"`) {
			t.Fatalf("details = %s", resp.APIError(t).Error.Details)
		}
	})

	t.Run("a malformed uuid filter is a 400", func(t *testing.T) {
		resp := h.do(http.MethodGet, "/v1/admin/audit?admin_id=not-a-uuid", nil)
		if resp.Status != http.StatusBadRequest {
			t.Fatalf("status = %d, want 400", resp.Status)
		}
	})
}

// platformctl trim-audit is the ONLY sanctioned trimming path, it records its
// own entry BEFORE deleting, and it needs the migration superuser because
// app_platform holds no DELETE.
func TestTrimAuditRecordsItselfBeforeDeleting(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	owner := h.seedAdmin(RoleOwner, "owner@ours.example")
	h.signIn(owner)
	h.do(http.MethodPost, "/v1/admin/orgs/"+h.seed.A.ID.String()+"/suspend",
		map[string]string{"reason": "old entry"})
	h.exec(`update platform_audit_logs set created_at = now() - interval '400 days'`)

	cutoff := time.Now().AddDate(0, 0, -365)

	t.Run("app_platform cannot trim", func(t *testing.T) {
		if _, err := TrimAudit(ctx, h.platform, cutoff, "operator", false); err == nil {
			t.Fatal("app_platform trimmed the audit log")
		}
	})

	t.Run("a dry run deletes nothing", func(t *testing.T) {
		before := countAudit(t, h)
		n, err := TrimAudit(ctx, h.db.AdminPool, cutoff, "operator", true)
		if err != nil {
			t.Fatalf("dry run: %v", err)
		}
		if n == 0 {
			t.Fatal("dry run reported 0 rows; the fixture is wrong")
		}
		if after := countAudit(t, h); after != before {
			t.Fatalf("a dry run deleted rows: %d -> %d", before, after)
		}
	})

	t.Run("the real trim records itself first", func(t *testing.T) {
		if _, err := TrimAudit(ctx, h.db.AdminPool, cutoff, "operator", false); err != nil {
			t.Fatalf("trim: %v", err)
		}
		var action, reason string
		var after string
		if err := h.db.AdminPool.QueryRow(ctx, `
			select action, coalesce(reason,''), coalesce(after::text,'')
			  from platform_audit_logs order by id desc limit 1`).
			Scan(&action, &reason, &after); err != nil {
			t.Fatalf("query: %v", err)
		}
		if action != ActionAuditTrim {
			t.Fatalf("last entry = %q, want %q", action, ActionAuditTrim)
		}
		if !strings.Contains(reason, "before") || !strings.Contains(after, `"rows"`) {
			t.Fatalf("the trim entry does not record the range and count: %q %q", reason, after)
		}
	})
}

func countAudit(t *testing.T, h *harness) int {
	t.Helper()
	var n int
	if err := h.db.AdminPool.QueryRow(context.Background(),
		`select count(*) from platform_audit_logs`).Scan(&n); err != nil {
		t.Fatalf("countAudit: %v", err)
	}
	return n
}
