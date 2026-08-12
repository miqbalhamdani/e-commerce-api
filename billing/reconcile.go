package billing

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"

	"github.com/google/uuid"
	"github.com/hibiken/asynq"
)

// TaskTypeReconcile is the hourly drift sweep. It is the real safety net: even
// if every webhook for an organization is lost, the organization converges
// within one sweep interval.
const TaskTypeReconcile = "billing:reconcile"

// ReconcileLimit is how many Stripe subscriptions one sweep visits. Bounded
// Stripe API spend per hour.
const ReconcileLimit = 200

// Deps wires the worker.
type Deps struct {
	Store  *Store
	Client Client
}

// Worker runs the periodic reconciliation.
type Worker struct {
	store  *Store
	client Client
}

// RegisterTasks attaches the reconcile handler to the mux and returns the
// worker so tests can drive it directly.
func RegisterTasks(mux *asynq.ServeMux, d Deps) *Worker {
	w := &Worker{store: d.Store, client: d.Client}
	if mux != nil {
		mux.HandleFunc(TaskTypeReconcile, func(ctx context.Context, _ *asynq.Task) error {
			_, err := w.Reconcile(ctx)
			return err
		})
	}
	return w
}

// ReconcileResult summarises one sweep.
type ReconcileResult struct {
	Visited  int `json:"visited"`
	Applied  int `json:"applied"`
	Drifted  int `json:"drifted"`
	Unmapped int `json:"unmapped"`
	Mismatch int `json:"mismatch"`
}

// Reconcile pulls authoritative state from Stripe and converges the local
// projection onto it.
//
// The work list comes from STRIPE, not from a database sweep. That is the
// deliberate consequence of "Stripe is the source of truth for the lifecycle":
// it needs no second SECURITY DEFINER function to enumerate tenants, and it
// also catches subscriptions we never recorded — which a DB-driven work list
// cannot see by construction.
//
// We NEVER write to Stripe from here. Drift is corrected locally and logged. A
// reconciler that pushes to Stripe is a reconciler that can double-charge.
func (w *Worker) Reconcile(ctx context.Context) (ReconcileResult, error) {
	var res ReconcileResult

	subs, err := w.client.ListSubscriptions(ctx, ReconcileLimit)
	if err != nil {
		return res, err
	}

	for _, sub := range subs {
		res.Visited++

		// The same resolution the webhook uses, with the same cross-check.
		in := intent{
			Kind:           intentSyncSubscription,
			Type:           "billing.reconcile",
			MetadataOrg:    sub.Metadata["organization_id"],
			CustomerID:     sub.CustomerID,
			SubscriptionID: sub.ID,
		}
		orgID, err := w.store.ResolveOrg(ctx, in)
		switch {
		case errors.Is(err, ErrTenantMismatch):
			res.Mismatch++
			slog.ErrorContext(ctx, "billing_reconcile_mismatch",
				"subscription_id", sub.ID, "error", err.Error())
			continue
		case errors.Is(err, ErrTenantUnresolved):
			res.Unmapped++
			slog.WarnContext(ctx, "billing_reconcile_unmapped", "subscription_id", sub.ID)
			continue
		case err != nil:
			return res, err
		}

		drift, err := w.store.DiffAgainst(ctx, orgID, sub)
		if err != nil {
			return res, err
		}
		for _, d := range drift {
			res.Drifted++
			// billing_reconcile_drift_total is THE alert. A steady non-zero
			// rate means webhooks are being lost systematically; a spike on
			// status means subscriptions are changing outside our flows.
			slog.WarnContext(ctx, "billing_reconcile_drift",
				"org_id", orgID.String(), "field", d.Field, "was", d.Was, "now", d.Now)
		}

		// Per organization, never one giant transaction.
		if _, err := w.store.Apply(ctx, orgID, intent{}, &sub); err != nil {
			return res, err
		}
		res.Applied++
	}

	out, _ := json.Marshal(res)
	slog.InfoContext(ctx, "billing_reconcile_done", "result", string(out))
	return res, nil
}

var _ = uuid.Nil
