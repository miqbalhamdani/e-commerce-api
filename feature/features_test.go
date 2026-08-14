package feature

import (
	"encoding/json"
	"errors"
	"reflect"
	"testing"
)

// FEAT-T01 (unit half) — the shipped defaults. The integration half proves the
// same values come back from a database with no organization_features rows.
func TestDefaultsAreTheShippedCatalogue(t *testing.T) {
	want := Set{Brands: true, Variants: false, Featured: true, MarketplaceLinks: true}
	got := Defaults()
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("Defaults() = %v, want %v", got, want)
	}
	if got[Variants] {
		t.Error("variants must ship OFF by default")
	}
	// A fresh copy every call: a caller mutating its Set must not move the
	// process-wide default.
	got[Brands] = false
	if !Defaults()[Brands] {
		t.Fatal("Defaults() returned a shared map")
	}
}

func TestKeysAndParseKey(t *testing.T) {
	if got, want := Keys(), []Key{Brands, Variants, Featured, MarketplaceLinks}; !reflect.DeepEqual(got, want) {
		t.Fatalf("Keys() = %v, want catalogue order %v", got, want)
	}
	if k, err := ParseKey("variants"); err != nil || k != Variants {
		t.Fatalf("ParseKey(variants) = %v, %v", k, err)
	}
	for _, bad := range []string{"", "brand", "Brands", "variants ", "brands;drop"} {
		if _, err := ParseKey(bad); !errors.Is(err, ErrUnknownKey) {
			t.Errorf("ParseKey(%q) = %v, want ErrUnknownKey — no partial match, no fallback", bad, err)
		}
	}
}

// Overlay is the COALESCE(row.enabled, default) of the data model, evaluated in
// Go because the defaults live in application config.
func TestOverlayAppliesSparseOverridesAndDiscardsUnknownKeys(t *testing.T) {
	got := Overlay(map[string]bool{
		"variants": true,
		"brands":   false,
		// An enum value added ahead of the code. Discarded, never surfaced.
		"time_travel": true,
	})
	want := Set{Brands: false, Variants: true, Featured: true, MarketplaceLinks: true}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("Overlay = %v, want %v", got, want)
	}
	if _, leaked := got[Key("time_travel")]; leaked {
		t.Error("Overlay surfaced an unknown key")
	}
	// A nil override map is an organization with no explicit choices.
	if !reflect.DeepEqual(Overlay(nil), Defaults()) {
		t.Error("Overlay(nil) must equal Defaults()")
	}
}

// B11 / B6 — three fail-closed layers meet here: a nil Set (a worker context
// with no Identity) and an unknown key both report false.
func TestSetEnabledFailsClosed(t *testing.T) {
	var nilSet Set
	if nilSet.Enabled(Brands) {
		t.Error("nil Set must report every module OFF")
	}
	s := Defaults()
	if s.Enabled(Key("nope")) {
		t.Error("unknown key must report false")
	}
	if !s.Enabled(Brands) || s.Enabled(Variants) {
		t.Error("Enabled disagrees with the catalogue")
	}
}

// FEAT-T13 at the type level: feature.Set is map[Key]bool, so the /auth/me
// field cannot carry usage, default, is_default, can_disable or
// disable_blocked_reason no matter what a later handler tries to add.
func TestSetSerialisesAsBooleansOnly(t *testing.T) {
	raw, err := json.Marshal(Defaults())
	if err != nil {
		t.Fatal(err)
	}
	var probe map[string]json.RawMessage
	if err := json.Unmarshal(raw, &probe); err != nil {
		t.Fatal(err)
	}
	if len(probe) != len(Keys()) {
		t.Fatalf("serialised %d keys, want all %d catalogue keys", len(probe), len(Keys()))
	}
	for k, v := range probe {
		var b bool
		if err := json.Unmarshal(v, &b); err != nil {
			t.Errorf("key %q serialised as %s, want a bare boolean", k, v)
		}
	}
}

func TestDecodeOverrides(t *testing.T) {
	got, err := DecodeOverrides([]byte(`{"variants":true}`))
	if err != nil || !got["variants"] {
		t.Fatalf("DecodeOverrides = %v, %v", got, err)
	}
	// An organization with no rows: '{}'::jsonb, and the nil case for safety.
	for _, empty := range [][]byte{[]byte(`{}`), nil} {
		if got, err := DecodeOverrides(empty); err != nil || len(got) != 0 {
			t.Errorf("DecodeOverrides(%q) = %v, %v; want empty and no error", empty, got, err)
		}
	}
}
