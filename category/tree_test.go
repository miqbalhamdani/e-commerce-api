package category

import (
	"encoding/json"
	"testing"

	"github.com/google/uuid"
)

// tree_test.go is pure: no database, no containers.

var (
	apparel  = uuid.MustParse("11111111-1111-1111-1111-111111111111")
	men      = uuid.MustParse("22222222-2222-2222-2222-222222222222")
	women    = uuid.MustParse("33333333-3333-3333-3333-333333333333")
	tshirts  = uuid.MustParse("44444444-4444-4444-4444-444444444444")
	homeware = uuid.MustParse("55555555-5555-5555-5555-555555555555")
)

func cat(id uuid.UUID, name string, parent *uuid.UUID, depth, sortOrder int, status Status) Category {
	return Category{ID: id, Name: name, Slug: Slugify(name), ParentID: parent,
		Depth: depth, SortOrder: sortOrder, Status: status}
}

func ptr(id uuid.UUID) *uuid.UUID { return &id }

// fixture: Apparel > (Men > T-Shirts, Women), Homeware
func fixture() []Category {
	return []Category{
		cat(apparel, "Apparel", nil, 0, 0, StatusActive),
		cat(homeware, "Homeware", nil, 0, 1, StatusArchived),
		cat(men, "Men", ptr(apparel), 1, 0, StatusActive),
		cat(women, "Women", ptr(apparel), 1, 1, StatusActive),
		cat(tshirts, "T-Shirts", ptr(men), 2, 0, StatusActive),
	}
}

func TestBuildTreeShape(t *testing.T) {
	roots := BuildTree(fixture(), nil)

	if len(roots) != 2 {
		t.Fatalf("roots = %d, want 2", len(roots))
	}
	if roots[0].Name != "Apparel" || roots[1].Name != "Homeware" {
		t.Fatalf("root order = %s, %s", roots[0].Name, roots[1].Name)
	}
	if len(roots[0].Children) != 2 {
		t.Fatalf("Apparel children = %d, want 2", len(roots[0].Children))
	}
	if roots[0].Children[0].Name != "Men" || roots[0].Children[1].Name != "Women" {
		t.Errorf("children out of sort_order: %v", []string{
			roots[0].Children[0].Name, roots[0].Children[1].Name})
	}
	if len(roots[0].Children[0].Children) != 1 {
		t.Fatalf("Men children = %d, want 1", len(roots[0].Children[0].Children))
	}
	// Leaves must serialise as [], never null — the UI maps over them.
	raw, err := json.Marshal(roots[1])
	if err != nil {
		t.Fatal(err)
	}
	var decoded map[string]any
	_ = json.Unmarshal(raw, &decoded)
	if decoded["children"] == nil {
		t.Error("children serialised as null, want []")
	}
}

// CAT-T07 — total_product_count is COUNT(DISTINCT product_id) across the
// subtree. A product linked to two sibling categories counts ONCE at the shared
// parent; naively summing children would double it.
func TestRollupCountsDistinctProducts(t *testing.T) {
	p1 := uuid.New() // in Men and Women — the double-count trap
	p2 := uuid.New() // in T-Shirts only
	p3 := uuid.New() // directly on Apparel

	links := []Link{
		{CategoryID: men, ProductID: p1},
		{CategoryID: women, ProductID: p1},
		{CategoryID: tshirts, ProductID: p2},
		{CategoryID: men, ProductID: p2},
		{CategoryID: apparel, ProductID: p3},
	}

	roots := BuildTree(fixture(), links)
	byName := map[string]*Node{}
	var walk func([]*Node)
	walk = func(ns []*Node) {
		for _, n := range ns {
			byName[n.Name] = n
			walk(n.Children)
		}
	}
	walk(roots)

	tests := []struct {
		name        string
		wantDirect  int
		wantSubtree int
	}{
		{"T-Shirts", 1, 1},
		{"Men", 2, 2},
		{"Women", 1, 1},
		{"Apparel", 1, 3}, // p1, p2, p3 — each counted once
		{"Homeware", 0, 0},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			n := byName[tt.name]
			if n == nil {
				t.Fatal("node missing from tree")
			}
			if n.ProductCount != tt.wantDirect {
				t.Errorf("product_count = %d, want %d", n.ProductCount, tt.wantDirect)
			}
			if n.TotalProductCount != tt.wantSubtree {
				t.Errorf("total_product_count = %d, want %d", n.TotalProductCount, tt.wantSubtree)
			}
		})
	}
}

func TestRollupIgnoresLinksToUnknownCategories(t *testing.T) {
	roots := BuildTree(fixture(), []Link{{CategoryID: uuid.New(), ProductID: uuid.New()}})
	if roots[0].TotalProductCount != 0 {
		t.Errorf("total = %d, want 0", roots[0].TotalProductCount)
	}
}

// A parent excluded by ?status is kept as a skeleton when it still has a
// surviving descendant; otherwise a matching child would be orphaned out of the
// tree entirely.
func TestFilterStatus(t *testing.T) {
	rows := fixture()
	rows[0].Status = StatusArchived // Apparel archived, its children are not

	t.Run("archived parent kept to host active children", func(t *testing.T) {
		roots := FilterStatus(BuildTree(rows, nil), StatusActive)
		if len(roots) != 1 || roots[0].Name != "Apparel" {
			t.Fatalf("roots = %v", names(roots))
		}
		if roots[0].Filtered == nil || !*roots[0].Filtered {
			t.Error("kept-for-context parent is not flagged filtered:true")
		}
		if len(roots[0].Children) != 2 {
			t.Errorf("children = %d, want 2", len(roots[0].Children))
		}
	})

	t.Run("archived leaf with no surviving descendants is dropped", func(t *testing.T) {
		roots := FilterStatus(BuildTree(fixture(), nil), StatusActive)
		if got := names(roots); len(got) != 1 || got[0] != "Apparel" {
			t.Fatalf("roots = %v, want [Apparel] (Homeware is archived)", got)
		}
	})

	t.Run("no filter is a no-op", func(t *testing.T) {
		if got := len(FilterStatus(BuildTree(fixture(), nil), "")); got != 2 {
			t.Errorf("roots = %d, want 2", got)
		}
	})
}

// A search hit keeps its ancestors so the breadcrumb stays renderable; those
// ancestors are flagged matched:false.
func TestFilterSearch(t *testing.T) {
	roots := FilterSearch(BuildTree(fixture(), nil), "shirt")

	if len(roots) != 1 || roots[0].Name != "Apparel" {
		t.Fatalf("roots = %v, want [Apparel]", names(roots))
	}
	if roots[0].Matched == nil || *roots[0].Matched {
		t.Error("Apparel should be matched:false (ancestor kept for context)")
	}
	men := roots[0].Children
	if len(men) != 1 || men[0].Name != "Men" {
		t.Fatalf("Apparel children = %v, want [Men]", names(men))
	}
	hit := men[0].Children
	if len(hit) != 1 || hit[0].Name != "T-Shirts" {
		t.Fatalf("Men children = %v, want [T-Shirts]", names(hit))
	}
	if hit[0].Matched == nil || !*hit[0].Matched {
		t.Error("T-Shirts should be matched:true")
	}
}

func TestFilterSearchIsCaseInsensitiveAndCanMatchNothing(t *testing.T) {
	if got := len(FilterSearch(BuildTree(fixture(), nil), "APPAREL")); got != 1 {
		t.Errorf("case-insensitive search returned %d roots, want 1", got)
	}
	if got := len(FilterSearch(BuildTree(fixture(), nil), "zzz")); got != 0 {
		t.Errorf("no-match search returned %d roots, want 0", got)
	}
}

func TestFlattenOrdersByDepthAndCarriesPath(t *testing.T) {
	items := Flatten(BuildTree(fixture(), nil))

	wantOrder := []string{"Apparel", "Homeware", "Men", "Women", "T-Shirts"}
	if len(items) != len(wantOrder) {
		t.Fatalf("items = %d, want %d", len(items), len(wantOrder))
	}
	for i, want := range wantOrder {
		if items[i].Name != want {
			t.Fatalf("item %d = %s, want %s", i, items[i].Name, want)
		}
	}
	last := items[len(items)-1]
	wantPath := []string{"Apparel", "Men", "T-Shirts"}
	if len(last.Path) != 3 {
		t.Fatalf("path = %v, want %v", last.Path, wantPath)
	}
	for i, want := range wantPath {
		if last.Path[i] != want {
			t.Fatalf("path = %v, want %v", last.Path, wantPath)
		}
	}
}

func names(nodes []*Node) []string {
	out := make([]string, 0, len(nodes))
	for _, n := range nodes {
		out = append(out, n.Name)
	}
	return out
}
