// Package feature owns the per-tenant module flags: the key set, the shipped
// defaults, resolution against organization_features, and the usage counters
// the platform-admin console reads.
//
// Dependency tier. feature sits BELOW web and imports db and nothing else of
// ours:
//
//	db              -> nothing
//	feature         -> db
//	web             -> db, feature
//	plan, activity  -> web, db
//	features        -> all
//
// feature MUST NOT import web. That is what makes web.RequireFeature(feature.Brands)
// compile. The consequence is that this package cannot construct a
// *web.APIError: its admin API returns typed sentinel errors (ErrUnknownKey,
// *InUseError) and the platform-admin HTTP handler maps them to the envelope.
// If you find yourself importing web from here, you have put a handler concern
// in the wrong file.
package feature

import (
	"context"
	"embed"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/jackc/pgx/v5"
)

//go:embed features.json
var featuresFS embed.FS

// Key is one gated module. It matches the feature_key enum in Postgres and the
// keys of the features map in GET /auth/me.
type Key string

const (
	Brands           Key = "brands"
	Variants         Key = "variants"
	Featured         Key = "featured"
	MarketplaceLinks Key = "marketplace_links"
)

// ErrUnknownKey is returned by ParseKey and by the admin API for a key that is
// not in the catalogue. The platform-admin handler maps it to 404, not 400: it
// is an unknown path segment, not a malformed field.
var ErrUnknownKey = errors.New("feature: unknown key")

// declaredKeys is the compile-time key set. features.json must match it exactly.
var declaredKeys = []Key{Brands, Variants, Featured, MarketplaceLinks}

type catalogEntry struct {
	Key     Key  `json:"key"`
	Default bool `json:"default"`
}

type catalog struct {
	Version  int            `json:"version"`
	Features []catalogEntry `json:"features"`
}

var (
	loaded     catalog
	order      []Key
	defaultsBy map[Key]bool
	rawBytes   []byte
)

// init fails fast, exactly as plan's does: the embedded catalogue and the
// declared constants are two lists that must agree, and a silent mismatch would
// produce a key the gate discards or a default nobody ships.
func init() {
	b, err := featuresFS.ReadFile("features.json")
	if err != nil {
		panic("feature: embedded features.json unreadable: " + err.Error())
	}
	rawBytes = b
	if err := json.Unmarshal(b, &loaded); err != nil {
		panic("feature: features.json is not valid JSON: " + err.Error())
	}

	defaultsBy = make(map[Key]bool, len(loaded.Features))
	order = make([]Key, 0, len(loaded.Features))
	for _, e := range loaded.Features {
		if _, dup := defaultsBy[e.Key]; dup {
			panic("feature: features.json declares " + string(e.Key) + " twice")
		}
		defaultsBy[e.Key] = e.Default
		order = append(order, e.Key)
	}
	for _, k := range declaredKeys {
		if _, ok := defaultsBy[k]; !ok {
			panic("feature: features.json is missing key " + string(k))
		}
	}
	for _, k := range order {
		if !containsKey(declaredKeys, k) {
			panic("feature: features.json declares unknown key " + string(k))
		}
	}
}

func containsKey(ks []Key, k Key) bool {
	for _, v := range ks {
		if v == k {
			return true
		}
	}
	return false
}

// Raw returns the embedded features.json bytes. Used by the enum-drift test.
func Raw() []byte { return rawBytes }

// Keys returns every key in catalogue order. Stable; used to enumerate.
func Keys() []Key { return append([]Key(nil), order...) }

// Valid reports whether k is a known key.
func (k Key) Valid() bool {
	_, ok := defaultsBy[k]
	return ok
}

// ParseKey validates a string from the wire (an admin path segment). Returns
// ErrUnknownKey — never a partial match, never a fallback.
func ParseKey(s string) (Key, error) {
	k := Key(s)
	if !k.Valid() {
		return "", fmt.Errorf("%w: %q", ErrUnknownKey, s)
	}
	return k, nil
}

// Default is the shipped default for k, from features.json. An unknown key
// reports false — fail closed.
func Default(k Key) bool { return defaultsBy[k] }

// Defaults returns a fresh copy of the shipped default Set.
func Defaults() Set {
	out := make(Set, len(order))
	for _, k := range order {
		out[k] = defaultsBy[k]
	}
	return out
}

// Set is a resolved flag map: every known key present, booleans only. It is
// serialised directly as the `features` object of GET /auth/me, which is what
// makes "booleans only" a property of the type rather than of a review comment.
type Set map[Key]bool

// Enabled fails closed: an unknown key and a nil Set both report false.
func (s Set) Enabled(k Key) bool {
	if s == nil {
		return false
	}
	return s[k]
}

// ---------------------------------------------------------------------------
// Resolution
// ---------------------------------------------------------------------------

// ResolveColumn is the SQL expression web.Tenant splices into the query that
// already loads the membership role — one extra column, no extra round trip.
// It returns the SPARSE override map as jsonb (never NULL); the defaults are
// applied in Go by Overlay.
//
// The query is already inside the tenant transaction, so RLS scopes it. No
// organization_id predicate is written and none may be added (ISO-T11): adding
// one would let a bug in the caller's org plumbing read another tenant's flags
// while looking correct.
const ResolveColumn = `coalesce((select jsonb_object_agg(f.feature::text, f.enabled)
                                   from organization_features f), '{}'::jsonb)`

const resolveSQL = `select ` + ResolveColumn

// Overlay applies a sparse override map onto the shipped defaults. This IS the
// COALESCE(row.enabled, default) of the data model, evaluated in Go because the
// defaults live in application config rather than in the database.
//
// Unknown keys in the override map — an enum value added ahead of the code —
// are DISCARDED. The result always has exactly the catalogue's keys.
func Overlay(overrides map[string]bool) Set {
	out := Defaults()
	for name, enabled := range overrides {
		k := Key(name)
		if !k.Valid() {
			continue
		}
		out[k] = enabled
	}
	return out
}

// Resolve is the same resolution for callers that are not an HTTP request:
// background workers under auth.RunAsTenant, and the platform-admin store. It
// runs inside the caller's tenant transaction.
//
// An HTTP request NEVER calls this — its Set is already on web.Identity,
// resolved by the Tenant middleware in the query it was running anyway.
func Resolve(ctx context.Context, tx pgx.Tx) (Set, error) {
	raw, err := scanOverrides(ctx, tx)
	if err != nil {
		return nil, err
	}
	return Overlay(raw), nil
}

// scanOverrides reads the sparse override map for the transaction's tenant.
func scanOverrides(ctx context.Context, tx pgx.Tx) (map[string]bool, error) {
	var buf []byte
	if err := tx.QueryRow(ctx, resolveSQL).Scan(&buf); err != nil {
		return nil, fmt.Errorf("feature: resolve: %w", err)
	}
	return DecodeOverrides(buf)
}

// DecodeOverrides turns the jsonb produced by ResolveColumn into a sparse
// override map. Exported so web.Tenant, which scans the column as part of a
// larger row, does not have to duplicate the JSON handling.
//
// A nil or empty payload is not an error: it is an organization with no
// explicit choices, i.e. every module at its shipped default.
func DecodeOverrides(buf []byte) (map[string]bool, error) {
	if len(buf) == 0 {
		return nil, nil
	}
	var out map[string]bool
	if err := json.Unmarshal(buf, &out); err != nil {
		return nil, fmt.Errorf("feature: decode overrides: %w", err)
	}
	return out, nil
}
