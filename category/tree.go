package category

import (
	"sort"
	"strings"

	"github.com/google/uuid"
)

// tree.go is pure: flat rows in, nested nodes out. No I/O, no SQL, no context.
// Everything here is unit-testable without a database.

// Link is one (category, product) row of product_categories. The store hands
// the raw pairs to BuildTree rather than pre-grouped counts because
// total_product_count is COUNT(DISTINCT product_id) over a subtree: a product
// sitting in both Men and T-Shirts must count once under Apparel, and that
// cannot be recovered from per-node counts.
type Link struct {
	CategoryID uuid.UUID
	ProductID  uuid.UUID
}

// BuildTree assembles rows into a forest and fills in both count fields.
//
// No recursive CTE and no recursive SQL: depth is hard-capped at 2, so the tree
// is at most three ranks. Building the parent→children map in Go is simpler to
// read and provably terminating.
func BuildTree(rows []Category, links []Link) []*Node {
	byID := make(map[uuid.UUID]*Node, len(rows))
	order := make([]uuid.UUID, 0, len(rows))
	for _, c := range rows {
		n := &Node{Category: c, Children: []*Node{}}
		byID[c.ID] = n
		order = append(order, c.ID)
	}

	// Direct product sets, keyed by category.
	direct := make(map[uuid.UUID]map[uuid.UUID]struct{}, len(rows))
	for _, l := range links {
		if _, known := byID[l.CategoryID]; !known {
			continue
		}
		set, ok := direct[l.CategoryID]
		if !ok {
			set = make(map[uuid.UUID]struct{})
			direct[l.CategoryID] = set
		}
		set[l.ProductID] = struct{}{}
	}

	var roots []*Node
	for _, id := range order {
		n := byID[id]
		// A node whose parent is not in the row set is treated as a root. That
		// happens legitimately when a filter removed the parent.
		if n.ParentID == nil {
			roots = append(roots, n)
			continue
		}
		parent, ok := byID[*n.ParentID]
		if !ok {
			roots = append(roots, n)
			continue
		}
		parent.Children = append(parent.Children, n)
	}

	sortNodes(roots)
	for _, n := range byID {
		sortNodes(n.Children)
	}
	for _, r := range roots {
		rollup(r, direct)
	}
	return roots
}

// rollup fills ProductCount (direct) and TotalProductCount (distinct across the
// subtree) and returns the subtree's product set so the parent can union it.
func rollup(n *Node, direct map[uuid.UUID]map[uuid.UUID]struct{}) map[uuid.UUID]struct{} {
	total := make(map[uuid.UUID]struct{}, len(direct[n.ID]))
	for pid := range direct[n.ID] {
		total[pid] = struct{}{}
	}
	n.ProductCount = len(direct[n.ID])

	for _, c := range n.Children {
		for pid := range rollup(c, direct) {
			total[pid] = struct{}{}
		}
	}
	n.TotalProductCount = len(total)
	return total
}

// sortNodes puts siblings in their display order: sort_order, then name as a
// stable tie-break.
func sortNodes(nodes []*Node) {
	sort.SliceStable(nodes, func(i, j int) bool {
		if nodes[i].SortOrder != nodes[j].SortOrder {
			return nodes[i].SortOrder < nodes[j].SortOrder
		}
		return nodes[i].Name < nodes[j].Name
	})
}

// FilterStatus prunes nodes that do not match status. A parent that does not
// match is kept as a skeleton, flagged `filtered: true`, when it still has a
// surviving descendant — otherwise a matching child would be orphaned out of
// the tree and become unreachable in the UI.
func FilterStatus(roots []*Node, status Status) []*Node {
	if status == "" {
		return roots
	}
	var keep func(nodes []*Node) []*Node
	keep = func(nodes []*Node) []*Node {
		out := make([]*Node, 0, len(nodes))
		for _, n := range nodes {
			n.Children = keep(n.Children)
			matches := n.Status == status
			switch {
			case matches:
				out = append(out, n)
			case len(n.Children) > 0:
				flagged := true
				n.Filtered = &flagged
				out = append(out, n)
			}
		}
		return out
	}
	return keep(roots)
}

// FilterSearch keeps nodes whose name contains q (case-insensitive) together
// with all of their ancestors, so the breadcrumb stays renderable. Ancestors
// kept only for context are flagged `matched: false`; every other surviving
// node is flagged `matched: true`.
func FilterSearch(roots []*Node, q string) []*Node {
	q = strings.TrimSpace(q)
	if q == "" {
		return roots
	}
	needle := strings.ToLower(q)

	var keep func(nodes []*Node) []*Node
	keep = func(nodes []*Node) []*Node {
		out := make([]*Node, 0, len(nodes))
		for _, n := range nodes {
			n.Children = keep(n.Children)
			hit := strings.Contains(strings.ToLower(n.Name), needle)
			if !hit && len(n.Children) == 0 {
				continue
			}
			matched := hit
			n.Matched = &matched
			out = append(out, n)
		}
		return out
	}
	return keep(roots)
}

// Flatten produces the ?view=flat rows: every node with its breadcrumb path,
// ordered by depth, then sort_order, then name.
func Flatten(roots []*Node) []FlatItem {
	var out []FlatItem
	var walk func(nodes []*Node, path []string)
	walk = func(nodes []*Node, path []string) {
		for _, n := range nodes {
			full := append(append([]string{}, path...), n.Name)
			out = append(out, FlatItem{Category: n.Category, Path: full})
			walk(n.Children, full)
		}
	}
	walk(roots, nil)

	sort.SliceStable(out, func(i, j int) bool {
		if out[i].Depth != out[j].Depth {
			return out[i].Depth < out[j].Depth
		}
		if out[i].SortOrder != out[j].SortOrder {
			return out[i].SortOrder < out[j].SortOrder
		}
		return out[i].Name < out[j].Name
	})
	return out
}

// find locates one node anywhere in the forest.
func find(roots []*Node, id uuid.UUID) (*Node, []string, bool) {
	var hit *Node
	var hitPath []string
	var walk func(nodes []*Node, path []string)
	walk = func(nodes []*Node, path []string) {
		for _, n := range nodes {
			if hit != nil {
				return
			}
			full := append(append([]string{}, path...), n.Name)
			if n.ID == id {
				hit, hitPath = n, full
				return
			}
			walk(n.Children, full)
		}
	}
	walk(roots, nil)
	return hit, hitPath, hit != nil
}
