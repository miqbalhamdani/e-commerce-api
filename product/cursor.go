package product

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/redis/go-redis/v9"
)

// cursorTTL is roughly one browsing session. Longer buys nothing: a user who
// comes back after two minutes pays one bounded OFFSET query and is warm again.
const cursorTTL = 120 * time.Second

// pageCursor is the sort key of a page boundary: the ORDER BY expression
// rendered as text, plus the id tiebreaker.
type pageCursor struct {
	SortValue string
	ID        uuid.UUID
}

func (c pageCursor) encode() string { return c.SortValue + "\x1f" + c.ID.String() }

func decodeCursor(raw string) (*pageCursor, bool) {
	value, idPart, ok := strings.Cut(raw, "\x1f")
	if !ok {
		return nil, false
	}
	id, err := uuid.Parse(idPart)
	if err != nil {
		return nil, false
	}
	return &pageCursor{SortValue: value, ID: id}, true
}

// cursorStore is the page-cursor map that turns the externally paged API into
// internally keyset paging.
//
// The API surface is page/limit and never exposes a cursor token: the UI needs
// a page count and jump-to-page. Internally, Redis remembers where each page
// ended, so clicking Next is an O(limit) keyset scan instead of a growing
// OFFSET.
//
// It is a pure optimisation. Every miss silently degrades to the bounded
// OFFSET path, which then writes the cursor back — so a cold entry self-heals
// into a warm one. Staleness costs latency, never correctness, and nothing
// user-visible depends on a hit. A nil cursorStore disables it entirely.
//
// Product ROWS are deliberately not cached. A row cache would need invalidation
// on create/update/delete/duplicate/bulk/image-change/category-rename, it would
// sit OUTSIDE the RLS boundary (making a missing org prefix a cross-tenant
// disclosure rather than an empty result), and it buys nothing against a
// sub-300ms Postgres path on a 10k-row table.
type cursorStore struct{ rdb *redis.Client }

// key is `prod:cur:{org}:{filterKey}`.
//
// The org id appears in the key AND is hashed into filterKey, so even a bug in
// key assembly cannot collide two tenants. A tenant-unscoped cache key is a
// cross-tenant read and is the single most common way an otherwise
// RLS-correct system leaks anyway.
func (c *cursorStore) key(org uuid.UUID, q ListQuery) string {
	return "prod:cur:" + org.String() + ":" + filterKey(org, q)
}

// get returns the cursor for the START of page, i.e. the boundary written when
// page-1 was served.
func (c *cursorStore) get(ctx context.Context, org uuid.UUID, q ListQuery) *pageCursor {
	if c == nil || c.rdb == nil || q.Page <= 1 {
		return nil
	}
	raw, err := c.rdb.HGet(ctx, c.key(org, q), strconv.Itoa(q.Page)).Result()
	if err != nil || raw == "" {
		return nil
	}
	cur, ok := decodeCursor(raw)
	if !ok {
		return nil
	}
	return cur
}

// put records the boundary that starts page+1. Best effort: a Redis failure
// here must never fail the request.
func (c *cursorStore) put(ctx context.Context, org uuid.UUID, q ListQuery, cur *pageCursor) {
	if c == nil || c.rdb == nil || cur == nil {
		return
	}
	key := c.key(org, q)
	pipe := c.rdb.Pipeline()
	pipe.HSet(ctx, key, strconv.Itoa(q.Page+1), cur.encode())
	pipe.Expire(ctx, key, cursorTTL)
	_, _ = pipe.Exec(ctx)
}

// filterKey identifies one filter+sort+limit combination. Changing any of them
// invalidates every cursor in the set, which is exactly right: a cursor is only
// meaningful within the ordering that produced it.
func filterKey(org uuid.UUID, q ListQuery) string {
	h := sha256.New()
	write := func(parts ...string) {
		for _, p := range parts {
			_, _ = h.Write([]byte(p))
			_, _ = h.Write([]byte{0x1e})
		}
	}
	write(org.String(), q.Q)
	if q.CategoryID != nil {
		write(q.CategoryID.String())
	} else {
		write("")
	}
	write(deref(q.Status), derefStr(q.PriceMin), derefStr(q.PriceMax))
	// Every filter that narrows the set must be in the key, or two different
	// filters share one cursor set and page 2 of ?brand_id=X resumes from the
	// boundary of the unfiltered list.
	if q.BrandID != nil {
		write(q.BrandID.String())
	} else {
		write("")
	}
	write(fmt.Sprint(q.BrandNone), derefBool(q.HasVariants), derefBool(q.Featured))
	// Tags are already de-duplicated by the parser; sort so that ?tags=a,b and
	// ?tags=b,a share one cursor set.
	sorted := append([]string(nil), q.Tags...)
	for i := 1; i < len(sorted); i++ {
		for j := i; j > 0 && sorted[j] < sorted[j-1]; j-- {
			sorted[j], sorted[j-1] = sorted[j-1], sorted[j]
		}
	}
	write(sorted...)
	write(q.SortKey, q.SortDir, fmt.Sprint(q.Limit))
	return hex.EncodeToString(h.Sum(nil))
}

func deref(s *Status) string {
	if s == nil {
		return ""
	}
	return string(*s)
}

func derefStr(s *string) string {
	if s == nil {
		return ""
	}
	return *s
}

// derefBool renders a tri-state bool: "" for absent, "true"/"false" otherwise —
// the same three tokens the wire and the stored export filters use.
func derefBool(b *bool) string {
	if b == nil {
		return ""
	}
	if *b {
		return "true"
	}
	return "false"
}
