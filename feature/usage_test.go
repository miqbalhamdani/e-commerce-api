package feature

import (
	"reflect"
	"testing"
)

// Registration is additive and idempotent PER LABEL: a package imported twice,
// or a test that re-registers, must not double-count.
func TestRegisterUsageIsIdempotentPerLabel(t *testing.T) {
	const key = Featured
	t.Cleanup(func() {
		usageMu.Lock()
		delete(counters, key)
		usageMu.Unlock()
	})

	RegisterUsage(key, Counter{Label: "curated", Table: "product_curations",
		Query: `select count(*) from product_curations`})
	RegisterUsage(key, Counter{Label: "curated", Table: "product_curations",
		Query: `select count(distinct product_id) from product_curations`})
	RegisterUsage(key, Counter{Label: "collections", Table: "collections",
		Query: `select count(*) from collections`})

	got := registered(key)
	if len(got) != 2 {
		t.Fatalf("registered %d counters, want 2 (same Label replaces)", len(got))
	}
	// registered() sorts by Label, so the usage object is deterministic
	// regardless of package import order.
	if !reflect.DeepEqual([]string{got[0].Label, got[1].Label}, []string{"collections", "curated"}) {
		t.Fatalf("counters not in Label order: %v %v", got[0].Label, got[1].Label)
	}
	if got[1].Query != `select count(distinct product_id) from product_curations` {
		t.Errorf("re-registering a Label must REPLACE it, got %q", got[1].Query)
	}
}

// A typo must not become a counter nobody ever runs, or a key that silently
// never blocks a disable.
func TestRegisterUsageRejectsBadInput(t *testing.T) {
	cases := []struct {
		name string
		fn   func()
	}{
		{"unknown key", func() { RegisterUsage(Key("brandz"), Counter{Label: "x", Query: "select 0"}) }},
		{"empty label", func() { RegisterUsage(Brands, Counter{Query: "select 0"}) }},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			defer func() {
				if recover() == nil {
					t.Fatal("want panic")
				}
			}()
			tc.fn()
		})
	}
}

// A key with no registered counter reports an EMPTY usage object and
// can_disable = true — which is every key today, since none of the four modules
// has shipped. UsageFor never touches the database in that case, so this is a
// pure unit test.
func TestUsageForUnregisteredKeyIsEmptyAndUnblocked(t *testing.T) {
	u, err := UsageFor(t.Context(), nil, MarketplaceLinks)
	if err != nil {
		t.Fatalf("UsageFor: %v", err)
	}
	if u.Counts == nil {
		t.Error("Counts must never be nil")
	}
	if len(u.Counts) != 0 || u.BlockingCount != 0 || u.BlockedReason != nil {
		t.Fatalf("want an empty, unblocked Usage, got %+v", u)
	}
}
