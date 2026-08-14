// Package dashboard implements GET /dashboard/stats: catalog counts plus the
// org-wide recent-activity feed.
//
// Two layers, one folder, per the foundation contract:
//   - handler.go is HTTP only. It reads identity, consults the cache, calls the
//     store and writes JSON. It never writes SQL.
//   - store.go owns SQL. It never touches an http.ResponseWriter.
//
// counts.go is the cross-feature seam: it exports the catalog measure and the
// cache-invalidation hook that every feature mutating a counted resource must
// call after its transaction commits. It has no HTTP types, so any feature can
// import it. The dependency direction is other-feature -> dashboard; dashboard
// imports no feature package.
//
// This feature owns no table and adds no migration.
package dashboard

import (
	"github.com/google/uuid"

	"github.com/escape/e-commerce-api/curation"
)

// Totals is the catalog measure: every row, archived included.
//
// This is deliberately NOT the quota measure. plan.Usage is the single
// authority on quota, and it excludes archived products (product/model.go
// registers `status <> 'archived'`). The two numbers differ by design and the
// by-status split below is what makes the quota number derivable from this
// response: quota_products == products_by_status.draft + .active.
type Totals struct {
	Products   int `json:"products"`
	Categories int `json:"categories"`
}

// StatusBreakdown is products_by_status. All three keys are always present and
// serialise as 0 when empty — never a partial object.
type StatusBreakdown struct {
	Draft    int `json:"draft"`
	Active   int `json:"active"`
	Archived int `json:"archived"`
}

// ActivityUser is the attributed actor. id and full_name only: email is not
// selected, not in the query, and not on the wire. A viewer has no /members
// access, so widening this projection would disclose data the RBAC matrix
// denies them.
type ActivityUser struct {
	ID       uuid.UUID `json:"id"`
	FullName string    `json:"full_name"`
}

// ActivityItem is one row of the feed.
//
// EntityName and EntityDeleted are orthogonal, and the frontend needs both:
//
//	name != nil, deleted == false -> link to the entity
//	name != nil, deleted == true  -> plain muted text + a visible "(deleted)"
//	name == nil, deleted == true  -> "Deleted product", muted, not a link
//	name == nil, deleted == false -> an entity type this feature does not
//	                                 resolve (organization/member/media/
//	                                 import/export). Rendered, never a link.
type ActivityItem struct {
	ID            uuid.UUID     `json:"id"`
	EntityType    string        `json:"entity_type"`
	EntityID      uuid.UUID     `json:"entity_id"`
	EntityName    *string       `json:"entity_name"`
	EntityDeleted bool          `json:"entity_deleted"`
	Action        string        `json:"action"`
	User          *ActivityUser `json:"user"`
	CreatedAt     string        `json:"created_at"`
}

// StatsResponse is the 200 body of GET /dashboard/stats. There is no meta: the
// feed is a fixed 20 and the endpoint takes no parameters.
//
// Featured is DASH-02 (featured-curation-contract.md §8). It is a POINTER to a
// slice, not a slice, because the key has three states and `omitempty` can only
// express two: absent when the module is off, `[]` when it is on and nothing is
// curated, and the ordered strip otherwise. `omitempty` on a bare slice would
// collapse the first two, and without it a disabled module would emit `null` and
// advertise itself. `curation.Strip` already returns a non-nil empty slice, so
// the only thing to get right is here.
//
// This is the one place `dashboard` names another feature's type, and the
// direction still holds: `curation` does not import `dashboard`, and the strip is
// read through the seam `curation` exports for exactly this purpose.
type StatsResponse struct {
	Totals           Totals                `json:"totals"`
	ProductsByStatus StatusBreakdown       `json:"products_by_status"`
	RecentActivity   []ActivityItem        `json:"recent_activity"`
	Featured         *[]curation.StripItem `json:"featured,omitempty"`
}
