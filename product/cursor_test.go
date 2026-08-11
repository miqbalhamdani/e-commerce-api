package product

import (
	"strings"
	"testing"

	"github.com/google/uuid"
)

func TestPageCursorRoundTrip(t *testing.T) {
	id := uuid.New()
	tests := []struct {
		name  string
		value string
	}{
		{"a timestamp", "2026-08-10 14:30:00+00"},
		{"a numeric", "19.99"},
		{"a name with a comma", "Blue, Cotton"},
		{"a name with a colon", "Tee: Blue"},
		{"an empty sort value", ""},
		{"a name with a newline", "line\nbreak"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			in := pageCursor{SortValue: tt.value, ID: id}
			out, ok := decodeCursor(in.encode())
			if !ok {
				t.Fatalf("decode(%q) failed", in.encode())
			}
			if out.SortValue != tt.value || out.ID != id {
				t.Fatalf("round trip = %+v, want %+v", out, in)
			}
		})
	}
}

func TestDecodeCursorRejectsGarbage(t *testing.T) {
	for _, raw := range []string{
		"",
		"no-separator",
		"value\x1fnot-a-uuid",
		"value\x1f",
	} {
		if _, ok := decodeCursor(raw); ok {
			t.Errorf("decodeCursor(%q) succeeded, want a rejection", raw)
		}
	}
}

// The cache key is the one place an RLS-correct system still leaks: a
// tenant-unscoped key is a cross-tenant read. The org must appear in the key
// AND be hashed into the filter part, so a bug in either half is not enough.
func TestCursorKeyIsTenantScoped(t *testing.T) {
	orgA, orgB := uuid.New(), uuid.New()
	q := ListQuery{SortKey: "updated_at", SortDir: dirDESC, Limit: 25, Page: 2}
	c := &cursorStore{}

	keyA, keyB := c.key(orgA, q), c.key(orgB, q)
	if keyA == keyB {
		t.Fatal("two organizations produced the same cursor key")
	}
	if !strings.HasPrefix(keyA, "prod:cur:"+orgA.String()+":") {
		t.Fatalf("key %q does not carry the org in its prefix", keyA)
	}
	// The hashed half must differ too, not just the prefix.
	if filterKey(orgA, q) == filterKey(orgB, q) {
		t.Fatal("filterKey ignores the organization")
	}
}

// A cursor is only meaningful within the ordering that produced it, so every
// dimension of the query must change the key.
func TestFilterKeyCoversEveryDimension(t *testing.T) {
	org := uuid.New()
	catA, catB := uuid.New(), uuid.New()
	statusActive, statusDraft := StatusActive, StatusDraft

	base := ListQuery{
		Q: "shirt", SortKey: "updated_at", SortDir: dirDESC, Limit: 25,
	}

	variants := []struct {
		name string
		q    ListQuery
	}{
		{"q", func() ListQuery { v := base; v.Q = "shoes"; return v }()},
		{"category_id set", func() ListQuery { v := base; v.CategoryID = &catA; return v }()},
		{"category_id different", func() ListQuery { v := base; v.CategoryID = &catB; return v }()},
		{"status set", func() ListQuery { v := base; v.Status = &statusActive; return v }()},
		{"status different", func() ListQuery { v := base; v.Status = &statusDraft; return v }()},
		{"price_min", func() ListQuery { v := base; v.PriceMin = ptr("10"); return v }()},
		{"price_max", func() ListQuery { v := base; v.PriceMax = ptr("90"); return v }()},
		{"tags", func() ListQuery { v := base; v.Tags = []string{"summer"}; return v }()},
		{"more tags", func() ListQuery { v := base; v.Tags = []string{"summer", "cotton"}; return v }()},
		{"sort key", func() ListQuery { v := base; v.SortKey = "price"; return v }()},
		{"sort direction", func() ListQuery { v := base; v.SortDir = dirASC; return v }()},
		{"limit", func() ListQuery { v := base; v.Limit = 50; return v }()},
	}

	seen := map[string]string{filterKey(org, base): "base"}
	for _, v := range variants {
		k := filterKey(org, v.q)
		if prev, dup := seen[k]; dup {
			t.Errorf("%q collides with %q", v.name, prev)
		}
		seen[k] = v.name
	}
}

// Page number must NOT be part of the filter key: one HASH holds every page of
// one ordering, keyed by page number inside it.
func TestFilterKeyIgnoresPage(t *testing.T) {
	org := uuid.New()
	q1 := ListQuery{Q: "x", SortKey: "name", SortDir: dirASC, Limit: 25, Page: 1}
	q9 := q1
	q9.Page = 9
	if filterKey(org, q1) != filterKey(org, q9) {
		t.Fatal("page number leaked into the filter key; every page would get its own HASH")
	}
}

// ?tags=a,b and ?tags=b,a describe the same result set and must share one
// cursor set.
func TestFilterKeyIsOrderInsensitiveForTags(t *testing.T) {
	org := uuid.New()
	ab := ListQuery{Tags: []string{"a", "b", "c"}, SortKey: "name", SortDir: dirASC, Limit: 25}
	ba := ListQuery{Tags: []string{"c", "a", "b"}, SortKey: "name", SortDir: dirASC, Limit: 25}
	if filterKey(org, ab) != filterKey(org, ba) {
		t.Fatal("tag order changed the filter key")
	}
	// And the caller's slice must not be mutated by the sort.
	if ba.Tags[0] != "c" {
		t.Fatalf("filterKey sorted the caller's slice in place: %v", ba.Tags)
	}
}

// A nil cursorStore, or one with no Redis, disables the optimisation without
// panicking: the store degrades to bounded OFFSET.
func TestCursorStoreDegradesWithoutRedis(t *testing.T) {
	org := uuid.New()
	q := ListQuery{SortKey: "name", SortDir: dirASC, Limit: 25, Page: 2}

	var nilStore *cursorStore
	if got := nilStore.get(t.Context(), org, q); got != nil {
		t.Errorf("nil store returned a cursor: %+v", got)
	}
	nilStore.put(t.Context(), org, q, &pageCursor{SortValue: "x", ID: uuid.New()})

	empty := &cursorStore{}
	if got := empty.get(t.Context(), org, q); got != nil {
		t.Errorf("store with no redis returned a cursor: %+v", got)
	}
	empty.put(t.Context(), org, q, &pageCursor{SortValue: "x", ID: uuid.New()})
}

// Page 1 never has a start cursor, so it must not even talk to Redis.
func TestCursorGetSkipsPageOne(t *testing.T) {
	c := &cursorStore{} // nil rdb: a lookup would be a nil dereference if attempted
	if got := c.get(t.Context(), uuid.New(), ListQuery{Page: 1}); got != nil {
		t.Fatalf("page 1 produced a cursor: %+v", got)
	}
}
