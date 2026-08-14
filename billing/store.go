package billing

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/escape/e-commerce-api/activity"
	"github.com/escape/e-commerce-api/db"
	"github.com/escape/e-commerce-api/plan"
	"github.com/escape/e-commerce-api/web"
)

// Store owns every SQL statement in this feature. It never touches an
// http.ResponseWriter.
type Store struct {
	pool   *pgxpool.Pool
	prices *PriceMap
	grace  time.Duration
	// now is time.Now in production and a fake in tests, so the grace-period
	// clock (BIL-T04) can be advanced without sleeping for a week.
	now func() time.Time
}

// NewStore builds the store. grace is web.TenantConfig.PastDueGrace — the SAME
// constant the read-only guard applies, read from config in exactly one place,
// so grace_ends_at can never disagree with the moment writes actually stop.
func NewStore(pool *pgxpool.Pool, prices *PriceMap, grace time.Duration) *Store {
	if grace <= 0 {
		grace = 7 * 24 * time.Hour
	}
	return &Store{pool: pool, prices: prices, grace: grace, now: time.Now}
}

// SetClock replaces the store's clock. Tests only.
func (s *Store) SetClock(f func() time.Time) { s.now = f }

// row is the subscriptions projection as it currently stands.
type row struct {
	Plan              string
	Status            string
	CurrentPeriodEnd  *time.Time
	PastDueSince      *time.Time
	CancelAtPeriodEnd bool
	CustomerID        *string
	SubscriptionID    *string
	PriceID           *string
	// Provider is the adapter that owns this row (migration 0007). It is
	// PER-ROW and can legitimately read "stripe" on an old row while the
	// deployment runs "manual" — that combination is exactly what the
	// discriminator exists to express.
	Provider string
}

const selectRowSQL = `
	select plan::text, status::text, current_period_end, past_due_since,
	       cancel_at_period_end, stripe_customer_id, stripe_subscription_id,
	       stripe_price_id, provider
	  from subscriptions
	 where organization_id = app_current_org()`

func readRow(ctx context.Context, tx pgx.Tx) (row, error) {
	var r row
	err := tx.QueryRow(ctx, selectRowSQL).Scan(&r.Plan, &r.Status, &r.CurrentPeriodEnd,
		&r.PastDueSince, &r.CancelAtPeriodEnd, &r.CustomerID, &r.SubscriptionID, &r.PriceID,
		&r.Provider)
	if errors.Is(err, pgx.ErrNoRows) {
		// An organization with no subscriptions row is Free by definition, and
		// owned by nobody — which is what the column's own DEFAULT says too, so
		// the read side and the write side agree.
		return row{Plan: string(plan.CodeFree), Status: "active", Provider: ProviderManual}, nil
	}
	return r, err
}

// ---------------------------------------------------------------------------
// GET /billing
// ---------------------------------------------------------------------------

// Snapshot builds the billing summary inside ONE transaction, so the plan the
// page shows and the usage it shows are the same instant. Usage comes verbatim
// from plan.Usage — the shared counting seam — and is never cached: a stale
// count would make the usage bars disagree with what plan.CheckLimit enforces
// one statement later (BIL-T05).
func (s *Store) Snapshot(ctx context.Context) (Summary, error) {
	return db.WithTenantTx(ctx, s.pool, func(tx pgx.Tx) (Summary, error) {
		r, err := readRow(ctx, tx)
		if err != nil {
			return Summary{}, err
		}
		u, err := plan.Usage(ctx, tx)
		if err != nil {
			return Summary{}, err
		}
		return s.summaryOf(r, u), nil
	})
}

func (s *Store) summaryOf(r row, u map[plan.Resource]plan.UsageEntry) Summary {
	out := Summary{
		Plan:              plan.Code(r.Plan),
		Status:            r.Status,
		Provider:          r.Provider,
		CurrentPeriodEnd:  r.CurrentPeriodEnd,
		CancelAtPeriodEnd: r.CancelAtPeriodEnd,
		PastDueSince:      r.PastDueSince,
		HasStripeCustomer: r.CustomerID != nil && *r.CustomerID != "",
		Usage: Usage{
			Products:   UsageEntry(u[plan.ResourceProducts]),
			Categories: UsageEntry(u[plan.ResourceCategories]),
			Users:      UsageEntry(u[plan.ResourceUsers]),
		},
	}
	out.GraceEndsAt = GraceEndsAt(r.Status, r.PastDueSince, s.grace)
	return out
}

// GraceEndsAt is the one place the grace clock is computed. It is exported
// because GET /auth/me renders the same field for every role (the past-due
// banner is not admin-only, and /billing is), and duplicating the arithmetic is
// how the banner and the guard end up disagreeing.
func GraceEndsAt(status string, pastDueSince *time.Time, grace time.Duration) *time.Time {
	if status != "past_due" || pastDueSince == nil {
		return nil
	}
	if grace <= 0 {
		grace = 7 * 24 * time.Hour
	}
	t := pastDueSince.Add(grace)
	return &t
}

// ---------------------------------------------------------------------------
// POST /billing/checkout — the downgrade guard
// ---------------------------------------------------------------------------

// planChange is what the handler needs to talk to Stripe, gathered in one
// transaction alongside the guard that authorises it.
type planChange struct {
	Target         plan.Code
	CustomerID     string
	SubscriptionID string
}

// PrecheckPlanChange validates a requested plan change and returns the Stripe
// correlation keys for the ORGANIZATION IN THE CALLER'S TENANT CONTEXT. The
// customer id is read inside WithTenantTx, so another org's customer is
// unreachable by construction rather than by a check that could be forgotten —
// this is what makes "admin of org A cannot obtain a session for org B" a
// property of the schema, not of the handler.
//
// The usage count is uncached and taken in the same transaction as the
// decision, exactly as plan.CheckLimit does. A race that lets a downgrade
// through leaves the org over-limit, which plan.CheckLimit then handles by
// blocking creation: degraded, coherent, no data loss.
func (s *Store) PrecheckPlanChange(ctx context.Context, target plan.Code) (planChange, error) {
	return db.WithTenantTx(ctx, s.pool, func(tx pgx.Tx) (planChange, error) {
		r, err := readRow(ctx, tx)
		if err != nil {
			return planChange{}, err
		}
		if plan.Code(r.Plan) == target && r.Status != "canceled" {
			return planChange{}, web.Conflict(
				fmt.Sprintf("You are already on the %s plan.", plan.For(string(target)).Label),
				map[string]string{"issue": "already_on_plan", "plan": string(target)})
		}

		usage, err := plan.Usage(ctx, tx)
		if err != nil {
			return planChange{}, err
		}
		if blocked := overLimit(target, usage); len(blocked) > 0 {
			return planChange{}, web.Conflict(
				fmt.Sprintf("Your current usage exceeds the %s plan.", plan.For(string(target)).Label),
				DowngradeBlocked{
					Issue:      "usage_exceeds_target_plan",
					TargetPlan: string(target),
					Blocking:   blocked,
				})
		}

		out := planChange{Target: target}
		if r.CustomerID != nil {
			out.CustomerID = *r.CustomerID
		}
		if r.SubscriptionID != nil {
			out.SubscriptionID = *r.SubscriptionID
		}
		return out, nil
	})
}

// overLimit returns every resource whose current usage exceeds the target
// plan's ceiling. It is an array because a downgrade can exceed on products AND
// users at once, and the dialog must name all of them.
func overLimit(target plan.Code, usage map[plan.Resource]plan.UsageEntry) []BlockingResource {
	p := plan.For(string(target))
	var out []BlockingResource
	for _, r := range []plan.Resource{plan.ResourceProducts, plan.ResourceCategories, plan.ResourceUsers} {
		limit := p.Limit(r)
		if limit == nil {
			continue
		}
		if usage[r].Used > *limit {
			out = append(out, BlockingResource{Resource: string(r), Used: usage[r].Used, Limit: *limit})
		}
	}
	return out
}

// PortalContext returns the Stripe customer for the caller's org, or a 409 when
// the org never went through Checkout — there is nothing to manage.
func (s *Store) PortalContext(ctx context.Context) (string, error) {
	return db.WithTenantTx(ctx, s.pool, func(tx pgx.Tx) (string, error) {
		r, err := readRow(ctx, tx)
		if err != nil {
			return "", err
		}
		if r.CustomerID == nil || *r.CustomerID == "" {
			return "", web.Conflict("There is no billing account to manage yet.",
				map[string]string{"issue": "no_stripe_customer"})
		}
		return *r.CustomerID, nil
	})
}

// ---------------------------------------------------------------------------
// Tenant resolution for a verified webhook event
// ---------------------------------------------------------------------------

// ErrTenantMismatch means the event's own metadata and the stored Stripe
// customer resolve to DIFFERENT organizations. This is the check that stops
// "org A's admin causes a write to org B". The event is not applied.
var ErrTenantMismatch = errors.New("billing: event tenant mismatch")

// ErrTenantUnresolved means nothing in the verified event maps to an
// organization we know about.
var ErrTenantUnresolved = errors.New("billing: event tenant unresolved")

// ResolveOrg maps a verified event to exactly one organization.
//
// Precedence: metadata.organization_id (we set it at creation) →
// client_reference_id (the bootstrap: the only signal that can arrive before
// stripe_customer_id is stored) → billing_org_for_customer (the fallback, for
// subscriptions created by hand in the Stripe dashboard or before this feature
// shipped).
//
// When both a claimed org and the stored customer resolve, they must AGREE.
func (s *Store) ResolveOrg(ctx context.Context, in intent) (uuid.UUID, error) {
	claimed := firstUUID(in.MetadataOrg, in.ClientRefOrg)

	var stored uuid.UUID
	if in.CustomerID != "" {
		// billing_org_for_customer is SECURITY DEFINER and takes no tenant: it
		// is the step that DISCOVERS the tenant. db.WithTx is the untenanted
		// transaction helper, which is exactly the right shape here — the only
		// statement it runs is this resolver, never a table read.
		var got *uuid.UUID
		v, err := db.WithTx(ctx, s.pool, func(tx pgx.Tx) (*uuid.UUID, error) {
			var id *uuid.UUID
			err := tx.QueryRow(ctx, `select billing_org_for_customer($1)`, in.CustomerID).Scan(&id)
			return id, err
		})
		if err != nil {
			return uuid.Nil, fmt.Errorf("billing: resolve customer: %w", err)
		}
		got = v
		if got != nil {
			stored = *got
		}
	}

	switch {
	case claimed != uuid.Nil && stored != uuid.Nil && claimed != stored:
		return uuid.Nil, fmt.Errorf("%w: claimed=%s stored=%s", ErrTenantMismatch, claimed, stored)
	case claimed != uuid.Nil:
		return claimed, nil
	case stored != uuid.Nil:
		return stored, nil
	default:
		return uuid.Nil, ErrTenantUnresolved
	}
}

func firstUUID(candidates ...string) uuid.UUID {
	for _, c := range candidates {
		if c == "" {
			continue
		}
		if id, err := uuid.Parse(c); err == nil && id != uuid.Nil {
			return id
		}
	}
	return uuid.Nil
}

// ---------------------------------------------------------------------------
// The single write path
// ---------------------------------------------------------------------------

// Outcome is what happened to a webhook event, for logging and metrics.
type Outcome string

const (
	OutcomeApplied    Outcome = "applied"
	OutcomeDuplicate  Outcome = "duplicate"
	OutcomeUnhandled  Outcome = "unhandled"
	OutcomeUnresolved Outcome = "unresolved"
	OutcomeMismatch   Outcome = "mismatch"
	OutcomeRejected   Outcome = "rejected"
)

// next is the target projection computed from authoritative Stripe state.
type next struct {
	Plan              string
	Status            string
	CurrentPeriodEnd  *time.Time
	PastDueSince      *time.Time
	CancelAtPeriodEnd bool
	PriceID           *string
	SubscriptionID    *string
	CustomerID        *string
}

// project is the transition table of §6.2, and it is a pure function of
// (current row, authoritative Stripe subscription, now). That purity is what
// makes it safe to call repeatedly, in any order, from the webhook or from the
// reconciler.
//
// Three rules that are easy to get wrong and are the substance of this table:
//
//  1. COALESCE(past_due_since, now()) — NEVER now(). Stripe retries a failed
//     invoice up to four times over ~two weeks, emitting invoice.payment_failed
//     each time. Writing now() on each one restarts the 7-day clock forever and
//     the org never goes read-only.
//  2. past_due_since = NULL on recovery — ALWAYS. Forgetting this means the
//     NEXT payment failure inherits an already-expired clock and the org goes
//     read-only instantly, with no grace at all.
//  3. past_due does not change plan. The org has paid for the current period
//     and is being given a chance to fix its card; dropping them to Free limits
//     during grace would block creation immediately, which is precisely what
//     the grace window exists to avoid.
func (s *Store) project(cur row, sub Subscription, now time.Time) next {
	n := next{
		Plan:              cur.Plan,
		Status:            cur.Status,
		CurrentPeriodEnd:  cur.CurrentPeriodEnd,
		PastDueSince:      cur.PastDueSince,
		CancelAtPeriodEnd: sub.CancelAtPeriodEnd,
	}
	if sub.PriceID != "" {
		p := sub.PriceID
		n.PriceID = &p
	}
	if sub.ID != "" {
		id := sub.ID
		n.SubscriptionID = &id
	}
	if sub.CustomerID != "" {
		c := sub.CustomerID
		n.CustomerID = &c
	}

	// Stripe wins on the plan, always. An unknown price id keeps the current
	// plan and is reported as drift rather than silently trusted.
	target := plan.Code(cur.Plan)
	if code, ok := s.prices.PlanFor(sub.PriceID); ok {
		target = code
	}

	switch sub.Status {
	case StatusActive, StatusTrialing:
		n.Plan = string(target)
		n.Status = "active"
		n.PastDueSince = nil
		n.CurrentPeriodEnd = sub.CurrentPeriodEnd

	case StatusPastDue, StatusUnpaid, StatusPaused:
		n.Plan = string(target) // limits unchanged during grace — rule 3
		n.Status = "past_due"
		if cur.Status != "past_due" || cur.PastDueSince == nil {
			t := now
			n.PastDueSince = &t
		} // else: keep the existing clock — rule 1
		n.CurrentPeriodEnd = sub.CurrentPeriodEnd

	case StatusCanceled, StatusIncompleteExpired:
		n.Plan = string(plan.CodeFree)
		n.Status = "canceled"
		n.PastDueSince = nil
		n.CurrentPeriodEnd = nil

	case StatusIncomplete:
		// The first payment has not settled. Wait; change nothing that the user
		// can feel. The correlation keys are still recorded.

	default:
		// An unknown Stripe status. Record the keys, change nothing else.
	}
	return n
}

// canceledProjection is the terminal state written by
// customer.subscription.deleted. plan is set to 'free' EXPLICITLY, in addition
// to plan.For() already mapping a canceled subscription to Free, so
// GET /billing's usage limits are obviously correct without depending on a
// mapping the reader has to go look up.
func canceledProjection(cur row) next {
	return next{
		Plan:              string(plan.CodeFree),
		Status:            "canceled",
		CurrentPeriodEnd:  nil,
		PastDueSince:      nil,
		CancelAtPeriodEnd: false,
		PriceID:           cur.PriceID,
		SubscriptionID:    cur.SubscriptionID,
		CustomerID:        cur.CustomerID,
	}
}

const insertEventSQL = `
	insert into billing_events
	    (event_id, organization_id, type, stripe_created_at, payload_digest,
	     applied_plan, applied_status)
	values ($1, app_current_org(), $2, $3, $4, $5::plan_code, $6::subscription_status)
	on conflict (event_id) do nothing
	returning event_id`

const updateSubscriptionSQL = `
	update subscriptions
	   set plan                   = $1::plan_code,
	       status                 = $2::subscription_status,
	       current_period_end     = $3,
	       past_due_since         = $4,
	       cancel_at_period_end   = $5,
	       stripe_price_id        = coalesce($6, stripe_price_id),
	       stripe_subscription_id = coalesce($7, stripe_subscription_id),
	       stripe_customer_id     = coalesce($8, stripe_customer_id),
	       provider               = 'stripe',
	       last_synced_at         = now()
	 where organization_id = app_current_org()`

// prune keeps billing_events bounded without a separate cron. It runs inside
// the tenant transaction, so it is RLS-scoped to the org being written and can
// never sweep another tenant's ledger.
const pruneEventsSQL = `
	delete from billing_events
	 where organization_id = app_current_org()
	   and received_at < now() - interval '90 days'`

// Apply is the ONE write path. It is called by the webhook, by the reconciler,
// and by nothing else.
//
// The marker insert and the state change are the SAME transaction, marker
// first:
//
//   - mark, then apply in a second transaction: a crash between them
//     permanently loses the event, because Stripe's retry sees the marker and
//     skips. This is the common bug.
//   - apply, then mark: a crash between them re-applies on retry (harmless
//     here) but leaves no audit row and makes duplicate detection untestable.
//   - one transaction: a crash rolls back BOTH, so Stripe's retry reprocesses
//     cleanly. Two concurrent deliveries serialise on the primary key — the
//     second blocks, then gets DO NOTHING, zero rows, 200. No advisory lock is
//     needed; the key IS the lock.
//
// in.EventID == "" means "no event", which is how the reconciler calls it: it
// writes state without a ledger row, because there was no event.
func (s *Store) Apply(ctx context.Context, orgID uuid.UUID, in intent, sub *Subscription) (Outcome, error) {
	return db.WithTenantTxAs(ctx, s.pool, orgID, uuid.Nil, func(tx pgx.Tx) (Outcome, error) {
		cur, err := readRow(ctx, tx)
		if err != nil {
			return OutcomeRejected, err
		}

		var n next
		if sub == nil {
			n = canceledProjection(cur)
		} else {
			n = s.project(cur, *sub, s.now())
		}

		if in.EventID != "" {
			var marker string
			err := tx.QueryRow(ctx, insertEventSQL, in.EventID, in.Type, in.CreatedAt,
				in.Digest, n.Plan, n.Status).Scan(&marker)
			if errors.Is(err, pgx.ErrNoRows) {
				// Duplicate. The transaction commits having done nothing.
				return OutcomeDuplicate, nil
			}
			if err != nil {
				return OutcomeRejected, fmt.Errorf("billing: record event: %w", err)
			}
		}

		if _, err := tx.Exec(ctx, updateSubscriptionSQL,
			n.Plan, n.Status, n.CurrentPeriodEnd, n.PastDueSince, n.CancelAtPeriodEnd,
			n.PriceID, n.SubscriptionID, n.CustomerID); err != nil {
			return OutcomeRejected, fmt.Errorf("billing: update subscription: %w", err)
		}

		// Repudiation defence: every plan or status change writes an
		// activity_logs entry in the SAME transaction, so a rolled-back change
		// leaves no log entry and a logged change was definitely applied.
		if n.Plan != cur.Plan || n.Status != cur.Status {
			diff := activity.Diff{}
			if n.Plan != cur.Plan {
				diff["plan"] = activity.Change{Old: cur.Plan, New: n.Plan}
			}
			if n.Status != cur.Status {
				diff["status"] = activity.Change{Old: cur.Status, New: n.Status}
			}
			if err := activity.Record(ctx, tx, activity.EntityOrganization, orgID,
				activity.ActionUpdated, diff); err != nil {
				return OutcomeRejected, fmt.Errorf("billing: record activity: %w", err)
			}
		}

		if _, err := tx.Exec(ctx, pruneEventsSQL); err != nil {
			return OutcomeRejected, fmt.Errorf("billing: prune events: %w", err)
		}
		return OutcomeApplied, nil
	})
}

// ---------------------------------------------------------------------------
// Manual plan assignment — the platform-admin write path
// ---------------------------------------------------------------------------

// ErrNoBillingAccount means the organization never went through Checkout, so
// there is no provider-side account to manage.
var ErrNoBillingAccount = errors.New("billing: no billing account for this organization")

const selectOrgSQL = `select 1 from organizations where id = app_current_org()`

// assignPlanSQL is the ONE SQL statement for a manual plan assignment.
//
// The UPSERT matters: an organization created before this feature, or one whose
// subscriptions row was never written, must not make assignment fail. readRow
// already treats a missing row as Free; the write side has to agree.
//
// Note what is NOT in the SET list: stripe_customer_id, stripe_subscription_id,
// stripe_price_id, current_period_end, past_due_since, cancel_at_period_end and
// last_synced_at. A manual assignment is not a statement about a payment
// provider's state.
const assignPlanSQL = `
	insert into subscriptions
	    (organization_id, plan, status, provider,
	     assigned_by_admin_id, assigned_reason, assigned_at)
	values (app_current_org(), $1::plan_code, $2::subscription_status, $3, $4, $5, now())
	on conflict (organization_id) do update
	   set plan                 = excluded.plan,
	       status               = excluded.status,
	       provider             = excluded.provider,
	       assigned_by_admin_id = excluded.assigned_by_admin_id,
	       assigned_reason      = excluded.assigned_reason,
	       assigned_at          = excluded.assigned_at
	returning assigned_at`

// AssignPlan is the ONE SQL path for a manual plan assignment. It runs inside
// db.WithTenantTxAs as app_rw (NOBYPASSRLS) with app.current_org pinned to
// orgID, so it can write exactly ONE organization — the one it was handed — and
// RLS enforces that rather than an application check that could be forgotten.
//
// It is NOT app_platform, which holds no grant on tenant tables, and no
// BYPASSRLS role is involved, so the tenant-isolation suite keeps its full
// value.
//
// platform_audit_logs is written by the CALLER, after this returns: it is a
// platform table, app_rw has no grant on it, and it is a different transaction
// on a different role.
//
// Idempotency: assigning the plan an organization is already on is a SUCCESS
// with no diff — no activity row, Warnings still computed, assigned_* still
// refreshed. It is not a 409.
func (s *Store) AssignPlan(ctx context.Context, orgID uuid.UUID, target plan.Code,
	status SubscriptionStatus, by Assignment, provider string) (SetPlanResult, error) {
	if orgID == uuid.Nil {
		return SetPlanResult{}, ErrOrgNotFound
	}
	if err := ValidateAssignment(by); err != nil {
		return SetPlanResult{}, err
	}
	if !ValidProviderName(provider) {
		return SetPlanResult{}, fmt.Errorf("billing: refusing to store provider name %q", provider)
	}
	reason := strings.TrimSpace(by.Reason)

	return db.WithTenantTxAs(ctx, s.pool, orgID, uuid.Nil, func(tx pgx.Tx) (SetPlanResult, error) {
		// 1. Prove the organization exists. A missing subscriptions row is NOT
		//    "not found" — it is upserted below — so "org exists but has no
		//    subscription" is never distinguishable from "org exists on Free".
		var probe int
		if err := tx.QueryRow(ctx, selectOrgSQL).Scan(&probe); err != nil {
			if errors.Is(err, pgx.ErrNoRows) {
				return SetPlanResult{}, ErrOrgNotFound
			}
			return SetPlanResult{}, fmt.Errorf("billing: read organization: %w", err)
		}

		cur, err := readRow(ctx, tx)
		if err != nil {
			return SetPlanResult{}, err
		}
		before := PlanState{
			Plan:     plan.Code(cur.Plan),
			Status:   SubscriptionStatus(cur.Status),
			Provider: cur.Provider,
		}

		// 2. Upsert the projection plus the attribution.
		var assignedAt time.Time
		if err := tx.QueryRow(ctx, assignPlanSQL, string(target), string(status), provider,
			by.AdminID, reason).Scan(&assignedAt); err != nil {
			return SetPlanResult{}, fmt.Errorf("billing: assign plan: %w", err)
		}

		// 3. Warnings come from plan.Usage in the SAME transaction, so the
		//    warning and the assignment describe one instant. plan.Usage is the
		//    single authority for every quota number (ADR 0024) — there is no
		//    per-feature count here.
		usage, err := plan.Usage(ctx, tx)
		if err != nil {
			return SetPlanResult{}, err
		}
		warnings := usageWarnings(target, status, usage)

		// 4. Repudiation defence, same transaction: a rolled-back assignment
		//    leaves no activity row, so a logged change was definitely applied.
		after := PlanState{Plan: target, Status: status, Provider: provider}
		if before.Plan != after.Plan || before.Status != after.Status {
			diff := activity.Diff{}
			if before.Plan != after.Plan {
				diff["plan"] = activity.Change{Old: string(before.Plan), New: string(after.Plan)}
			}
			if before.Status != after.Status {
				diff["status"] = activity.Change{Old: string(before.Status), New: string(after.Status)}
			}
			if err := activity.Record(ctx, tx, activity.EntityOrganization, orgID,
				activity.ActionUpdated, diff); err != nil {
				return SetPlanResult{}, fmt.Errorf("billing: record activity: %w", err)
			}
		}

		return SetPlanResult{
			Before:     before,
			After:      after,
			AssignedAt: assignedAt.UTC(),
			Warnings:   warnings,
		}, nil
	})
}

// usageWarnings turns the shared overLimit helper — the same one the downgrade
// guard uses — into the non-blocking warnings API Spec §10.3 returns.
//
// It is never nil: an empty slice serialises as [], and the platform console
// renders "warnings" unconditionally.
//
// A canceled subscription reports Free limits (plan.For), so a Cancel is
// measured against Free rather than against the plan being left.
func usageWarnings(target plan.Code, status SubscriptionStatus,
	usage map[plan.Resource]plan.UsageEntry) []Warning {
	effective := target
	if status == StatusSubCanceled {
		effective = plan.CodeFree
	}
	blocked := overLimit(effective, usage)
	out := make([]Warning, 0, len(blocked))
	for _, b := range blocked {
		out = append(out, Warning{
			Code:     WarningUsageExceedsLimit,
			Resource: b.Resource,
			Used:     b.Used,
			Limit:    b.Limit,
			Message: fmt.Sprintf("This organization has %d %s, which is over the %s plan limit of %d. Nothing was removed; new %s cannot be created until usage is back under the limit.",
				b.Used, b.Resource, plan.For(string(effective)).Label, b.Limit, b.Resource),
		})
	}
	return out
}

// StripeKeysFor returns the Stripe correlation keys for one organization,
// read inside that organization's tenant transaction. It exists for the stripe
// adapter's port methods, which are handed an OrgRef rather than a request
// context carrying a tenant.
func (s *Store) StripeKeysFor(ctx context.Context, orgID uuid.UUID) (customerID, subscriptionID string, err error) {
	if orgID == uuid.Nil {
		return "", "", ErrOrgNotFound
	}
	type keys struct{ customer, subscription string }
	out, err := db.WithTenantTxAs(ctx, s.pool, orgID, uuid.Nil, func(tx pgx.Tx) (keys, error) {
		r, err := readRow(ctx, tx)
		if err != nil {
			return keys{}, err
		}
		return keys{customer: fmtStr(r.CustomerID), subscription: fmtStr(r.SubscriptionID)}, nil
	})
	if err != nil {
		return "", "", err
	}
	return out.customer, out.subscription, nil
}

// Drift reports how the local projection differed from authoritative Stripe
// state before Apply corrected it. The reconciler logs and meters this; a
// steady non-zero rate means webhooks are being lost systematically.
type Drift struct {
	Field string
	Was   string
	Now   string
}

// DiffAgainst returns the drift Apply would correct, without writing anything.
func (s *Store) DiffAgainst(ctx context.Context, orgID uuid.UUID, sub Subscription) ([]Drift, error) {
	return db.WithTenantTxAs(ctx, s.pool, orgID, uuid.Nil, func(tx pgx.Tx) ([]Drift, error) {
		cur, err := readRow(ctx, tx)
		if err != nil {
			return nil, err
		}
		n := s.project(cur, sub, s.now())
		var out []Drift
		if n.Plan != cur.Plan {
			out = append(out, Drift{Field: "plan", Was: cur.Plan, Now: n.Plan})
		}
		if n.Status != cur.Status {
			out = append(out, Drift{Field: "status", Was: cur.Status, Now: n.Status})
		}
		if !sameTime(n.CurrentPeriodEnd, cur.CurrentPeriodEnd) {
			out = append(out, Drift{Field: "current_period_end",
				Was: fmtTime(cur.CurrentPeriodEnd), Now: fmtTime(n.CurrentPeriodEnd)})
		}
		if !sameStr(n.PriceID, cur.PriceID) {
			out = append(out, Drift{Field: "stripe_price_id",
				Was: fmtStr(cur.PriceID), Now: fmtStr(n.PriceID)})
		}
		return out, nil
	})
}

func sameTime(a, b *time.Time) bool {
	switch {
	case a == nil && b == nil:
		return true
	case a == nil || b == nil:
		return false
	default:
		return a.Equal(*b)
	}
}

func sameStr(a, b *string) bool {
	switch {
	case a == nil && b == nil:
		return true
	case a == nil || b == nil:
		return false
	default:
		return *a == *b
	}
}

func fmtTime(t *time.Time) string {
	if t == nil {
		return ""
	}
	return t.UTC().Format(time.RFC3339)
}

func fmtStr(s *string) string {
	if s == nil {
		return ""
	}
	return *s
}

// logOutcome is the structured log line every webhook emits. Never logged: the
// raw body, customer email, address, or any card field.
func logOutcome(ctx context.Context, in intent, orgID uuid.UUID, outcome Outcome, extra ...any) {
	args := []any{
		"event_id", in.EventID,
		"event_type", in.Type,
		"org_id", orgIDString(orgID),
		"outcome", string(outcome),
		"request_id", web.RequestIDOf(ctx),
	}
	args = append(args, extra...)
	if outcome == OutcomeMismatch || outcome == OutcomeRejected {
		slog.ErrorContext(ctx, "billing_webhook", args...)
		return
	}
	slog.InfoContext(ctx, "billing_webhook", args...)
}

func orgIDString(id uuid.UUID) string {
	if id == uuid.Nil {
		return ""
	}
	return id.String()
}
