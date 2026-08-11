// Package plan owns plan limits. plans.json is the single source of truth for
// the whole product: it is embedded here and mirrored byte-for-byte to
// e-commerce-web/lib/plans.json, which CI diffs.
package plan

import (
	"context"
	"embed"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/jackc/pgx/v5"

	"github.com/escape/e-commerce-api/web"
)

//go:embed plans.json
var plansFS embed.FS

// Code is a plan identifier. It doubles as the public URL slug
// (/pricing/<id>) and matches the plan_code enum in Postgres.
type Code string

const (
	CodeFree    Code = "free"
	CodeStarter Code = "starter"
	CodePro     Code = "pro"
)

// Resource is a metered resource.
type Resource string

const (
	ResourceProducts   Resource = "products"
	ResourceCategories Resource = "categories"
	ResourceUsers      Resource = "users"
)

// Plan mirrors one entry of plans.json. A nil limit means unlimited.
type Plan struct {
	ID                Code   `json:"id"`
	Label             string `json:"label"`
	PriceMonthlyCents int    `json:"priceMonthlyCents"`
	MaxProducts       *int   `json:"maxProducts"`
	MaxCategories     *int   `json:"maxCategories"`
	MaxUsers          *int   `json:"maxUsers"`
}

// Limit returns the ceiling for r, or nil for unlimited.
func (p Plan) Limit(r Resource) *int {
	switch r {
	case ResourceProducts:
		return p.MaxProducts
	case ResourceCategories:
		return p.MaxCategories
	case ResourceUsers:
		return p.MaxUsers
	}
	return nil
}

type catalog struct {
	Version int    `json:"version"`
	Plans   []Plan `json:"plans"`
}

var (
	loaded   catalog
	byCode   map[Code]Plan
	rawBytes []byte
)

func init() {
	b, err := plansFS.ReadFile("plans.json")
	if err != nil {
		panic("plan: embedded plans.json unreadable: " + err.Error())
	}
	rawBytes = b
	if err := json.Unmarshal(b, &loaded); err != nil {
		panic("plan: plans.json is not valid JSON: " + err.Error())
	}
	byCode = make(map[Code]Plan, len(loaded.Plans))
	for _, p := range loaded.Plans {
		byCode[p.ID] = p
	}
	for _, required := range []Code{CodeFree, CodeStarter, CodePro} {
		if _, ok := byCode[required]; !ok {
			panic("plan: plans.json is missing plan " + string(required))
		}
	}
}

// Raw returns the embedded plans.json bytes. Used by the CI drift check and by
// GET /plans.
func Raw() []byte { return rawBytes }

// All returns every plan in display order (cheapest first).
func All() []Plan { return append([]Plan(nil), loaded.Plans...) }

// For returns the plan for code. An unknown or canceled code falls back to
// Free, which is the documented behaviour for a canceled subscription: data is
// retained but creation past the Free limits is blocked.
func For(code string) Plan {
	if p, ok := byCode[Code(code)]; ok {
		return p
	}
	return byCode[CodeFree]
}

// ---------------------------------------------------------------------------
// Enforcement
// ---------------------------------------------------------------------------

// countSQL is the per-resource usage query. Every table is RLS-scoped, so no
// organization argument is needed.
//
// products and categories live in migrations 0003 and 0002, owned by other
// features; the queries below are resolved at runtime, not at compile time, so
// this package does not depend on them existing yet.
type counter struct {
	table string
	query string
}

var counters = map[Resource]counter{
	ResourceProducts:   {table: "products", query: `select count(*) from products`},
	ResourceCategories: {table: "categories", query: `select count(*) from categories`},
	ResourceUsers:      {table: "memberships", query: `select count(*) from memberships`},
}

// RegisterCount overrides the usage query for a resource. A feature that owns
// the table calls this from an init() when the default plain count is wrong —
// e.g. the products feature excluding soft-deleted rows:
//
//	plan.RegisterCount(plan.ResourceProducts, "products",
//	    `select count(*) from products where deleted_at is null`)
//
// The query must return a single integer and must take no arguments; RLS
// already scopes it to the transaction's organization. table is probed with
// to_regclass first so a resource whose migration has not run yet counts as
// zero instead of aborting the caller's transaction.
func RegisterCount(r Resource, table, query string) {
	counters[r] = counter{table: table, query: query}
}

const planSQL = `select plan::text, status::text from subscriptions limit 1`

// CheckLimit runs inside the caller's transaction, before the INSERT. Returns
// nil when there is room, or a *web.APIError with status 402 and code
// PLAN_LIMIT_REACHED carrying {resource, used, limit, plan}.
func CheckLimit(ctx context.Context, tx pgx.Tx, r Resource) error {
	return CheckLimitN(ctx, tx, r, 1)
}

// CheckLimitN is the bulk form: it checks used+n against the limit. CSV import
// uses this.
func CheckLimitN(ctx context.Context, tx pgx.Tx, r Resource, n int) error {
	if n < 1 {
		n = 1
	}
	p, err := currentPlan(ctx, tx)
	if err != nil {
		return err
	}
	limit := p.Limit(r)
	if limit == nil {
		return nil
	}
	used, err := count(ctx, tx, r)
	if err != nil {
		return err
	}
	if used+n > *limit {
		return web.PlanLimit(string(r), used, limit, string(p.ID))
	}
	return nil
}

// UsageEntry is one row of the usage report.
type UsageEntry struct {
	Used  int  `json:"used"`
	Limit *int `json:"limit"`
}

// Usage powers GET /billing. Keys are the three Resource values.
func Usage(ctx context.Context, tx pgx.Tx) (map[Resource]UsageEntry, error) {
	p, err := currentPlan(ctx, tx)
	if err != nil {
		return nil, err
	}
	out := make(map[Resource]UsageEntry, 3)
	for _, r := range []Resource{ResourceProducts, ResourceCategories, ResourceUsers} {
		used, err := count(ctx, tx, r)
		if err != nil {
			return nil, err
		}
		out[r] = UsageEntry{Used: used, Limit: p.Limit(r)}
	}
	return out, nil
}

// Current returns the effective plan for the transaction's organization. A
// canceled subscription reports Free limits.
func Current(ctx context.Context, tx pgx.Tx) (Plan, error) {
	return currentPlan(ctx, tx)
}

func currentPlan(ctx context.Context, tx pgx.Tx) (Plan, error) {
	var code, status string
	if err := tx.QueryRow(ctx, planSQL).Scan(&code, &status); err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return For(string(CodeFree)), nil
		}
		return Plan{}, fmt.Errorf("plan: read subscription: %w", err)
	}
	if status == "canceled" {
		return For(string(CodeFree)), nil
	}
	return For(code), nil
}

func count(ctx context.Context, tx pgx.Tx, r Resource) (int, error) {
	c, ok := counters[r]
	if !ok {
		return 0, fmt.Errorf("plan: unknown resource %q", r)
	}
	var exists bool
	if err := tx.QueryRow(ctx, `select to_regclass($1) is not null`, c.table).Scan(&exists); err != nil {
		return 0, fmt.Errorf("plan: probe %s: %w", c.table, err)
	}
	if !exists {
		return 0, nil
	}
	var n int
	if err := tx.QueryRow(ctx, c.query).Scan(&n); err != nil {
		return 0, fmt.Errorf("plan: count %s: %w", r, err)
	}
	return n, nil
}
