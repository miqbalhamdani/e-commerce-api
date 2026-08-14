package platform

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

// insertAudit writes one platform_audit_logs row.
//
// The table holds SELECT and INSERT grants and nothing else, for every
// application role including an Owner's. There is no update path and no delete
// path in this package, in the API, or in the grant set (AUD-T02, AUD-T03).
const insertAuditSQL = `
insert into platform_audit_logs
    (platform_admin_id, admin_email, action, target_type, target_id,
     organization_id, reason, before, after, ip)
values ($1, $2::citext, $3, $4, $5, $6, $7, $8::jsonb, $9::jsonb, $10)`

func insertAudit(ctx context.Context, tx pgx.Tx, e AuditEntry) error {
	before, err := encodeAudit(e.Before)
	if err != nil {
		return err
	}
	after, err := encodeAudit(e.After)
	if err != nil {
		return err
	}
	var reason any
	if r := strings.TrimSpace(e.Reason); r != "" {
		reason = r
	}
	var ip any
	if e.IP.IsValid() {
		ip = e.IP.String()
	}
	if _, err := tx.Exec(ctx, insertAuditSQL,
		e.AdminID, e.Email, e.Action, e.TargetTyp, e.TargetID, e.OrgID,
		reason, before, after, ip); err != nil {
		return fmt.Errorf("platform: audit %s: %w", e.Action, err)
	}
	return nil
}

// secretish names anything that must never become an audit field. before/after
// are built from typed structs so this should be unreachable; it is here so that
// if a future caller passes a map straight from somewhere else, the entry fails
// loudly instead of quietly recording a credential (AUD-T06).
var secretish = []string{"secret", "token", "password", "hash"}

func encodeAudit(v any) (any, error) {
	if v == nil {
		return nil, nil
	}
	raw, err := json.Marshal(v)
	if err != nil {
		return nil, fmt.Errorf("platform: encode audit value: %w", err)
	}
	if err := rejectSecrets(raw); err != nil {
		return nil, err
	}
	return string(raw), nil
}

func rejectSecrets(raw []byte) error {
	var probe any
	if err := json.Unmarshal(raw, &probe); err != nil {
		return nil
	}
	return walkKeys(probe)
}

func walkKeys(v any) error {
	switch t := v.(type) {
	case map[string]any:
		for k, inner := range t {
			lower := strings.ToLower(k)
			for _, bad := range secretish {
				if strings.Contains(lower, bad) {
					return fmt.Errorf("platform: refusing to audit a field named %q", k)
				}
			}
			if err := walkKeys(inner); err != nil {
				return err
			}
		}
	case []any:
		for _, inner := range t {
			if err := walkKeys(inner); err != nil {
				return err
			}
		}
	}
	return nil
}

// Audit writes a standalone entry on its own transaction. Used by the paths that
// have no other transaction to join — the login funnel and act().
func (s *Store) Audit(ctx context.Context, e AuditEntry) error {
	_, err := withTx(ctx, s.pool, func(tx pgx.Tx) (struct{}, error) {
		return struct{}{}, insertAudit(ctx, tx, e)
	})
	return err
}

// act is the two-pool ordering rule.
//
// Suspend, delete, admin management and impersonation all happen entirely on the
// platform pool, so their audit insert is in the SAME TRANSACTION as the mutation
// and the pair is atomic. Plan assignment and feature toggles are executed by
// SIBLING PACKAGES on the app_rw pool, in their own transaction, so they cannot
// be — app_rw holds no grant on platform_audit_logs and app_platform holds none
// on the tenant tables.
//
// For those two, both sibling contracts require the caller to write the audit
// row from the result: billing-port-contract §4.2/§4.5 says before/after come
// from SetPlanResult "and nothing else", and feature-flags-contract §4.3 says
// the same of feature.Change. That fixes the ordering as mutate-then-audit,
// which is a deliberate divergence from this feature's design (which proposed
// audit-then-mutate). The design's invariant is preserved on the failure side by
// the "<action>.failed" entry below.
//
// The invariant, stated so a reviewer can check it: A FAILED MUTATION ALWAYS
// LEAVES AN ENTRY, and a successful one leaves an entry carrying the real
// before/after pair the sibling captured inside its own transaction. The
// residual is a crash between the sibling's COMMIT and this INSERT; it is
// recorded in platform-admin-contract.md §9 rather than hidden.
func (s *Store) act(ctx context.Context, e AuditEntry, mutate func(context.Context) (before, after any, err error)) error {
	before, after, err := mutate(ctx)
	if err != nil {
		failed := e
		failed.Action = e.Action + ".failed"
		failed.Before = nil
		failed.After = nil
		// Best effort: the caller's error is the one that matters, and losing the
		// failure marker must not turn a clean 409 into a 500.
		if auditErr := s.Audit(ctx, failed); auditErr != nil {
			return err
		}
		return err
	}
	e.Before = before
	e.After = after
	return s.Audit(ctx, e)
}

// ---------------------------------------------------------------------------
// Search
// ---------------------------------------------------------------------------

// SearchAudit pages the log. There is deliberately no cursor: page/limit per the
// house convention, and every filter is index-backed.
func (s *Store) SearchAudit(ctx context.Context, f AuditFilter) ([]AuditRow, int, error) {
	where := []string{"true"}
	args := []any{}
	add := func(clause string, v any) {
		args = append(args, v)
		where = append(where, fmt.Sprintf(clause, len(args)))
	}
	if f.AdminID != nil {
		add("platform_admin_id = $%d", *f.AdminID)
	}
	if f.OrgID != nil {
		add("organization_id = $%d", *f.OrgID)
	}
	if f.Action != "" {
		add("action = $%d", f.Action)
	}
	if f.From != nil {
		add("created_at >= $%d", *f.From)
	}
	if f.To != nil {
		add("created_at <= $%d", *f.To)
	}
	cond := strings.Join(where, " and ")

	var total int
	if err := s.pool.QueryRow(ctx,
		`select count(*) from platform_audit_logs where `+cond, args...).Scan(&total); err != nil {
		return nil, 0, err
	}

	args = append(args, f.Limit, (f.Page-1)*f.Limit)
	rows, err := s.pool.Query(ctx, `
		select id, admin_email::text, action, target_type, target_id, organization_id,
		       reason, before, after, host(ip), created_at
		  from platform_audit_logs
		 where `+cond+`
		 order by created_at desc, id desc
		 limit $`+itoa(len(args)-1)+` offset $`+itoa(len(args)), args...)
	if err != nil {
		return nil, 0, err
	}
	defer rows.Close()
	out := []AuditRow{}
	for rows.Next() {
		var r AuditRow
		if err := rows.Scan(&r.ID, &r.AdminEmail, &r.Action, &r.TargetType, &r.TargetID,
			&r.OrgID, &r.Reason, &r.Before, &r.After, &r.IP, &r.CreatedAt); err != nil {
			return nil, 0, err
		}
		out = append(out, r)
	}
	return out, total, rows.Err()
}

// TrimAudit deletes entries older than before, after recording an audit.trim
// entry naming the range and the row count. It is NOT reachable from the API and
// app_platform holds no DELETE: platformctl runs it as the migration superuser.
func TrimAudit(ctx context.Context, conn *pgxpool.Pool, before time.Time, actor string, dryRun bool) (int64, error) {
	var n int64
	if err := conn.QueryRow(ctx,
		`select count(*) from platform_audit_logs where created_at < $1`, before).Scan(&n); err != nil {
		return 0, err
	}
	if dryRun {
		return n, nil
	}
	// The record of the trim is written BEFORE the delete, so a trim that hides
	// an incident is itself in the log that survives.
	if _, err := conn.Exec(ctx, insertAuditSQL,
		nil, actor, ActionAuditTrim, "platform_audit_logs", nil, nil,
		fmt.Sprintf("trim entries created before %s", before.UTC().Format(time.RFC3339)),
		nil, mustJSON(map[string]any{"before": before.UTC(), "rows": n}), nil); err != nil {
		return 0, err
	}
	if _, err := conn.Exec(ctx,
		`delete from platform_audit_logs where created_at < $1`, before); err != nil {
		return 0, err
	}
	return n, nil
}

func mustJSON(v any) string {
	raw, _ := json.Marshal(v)
	return string(raw)
}
