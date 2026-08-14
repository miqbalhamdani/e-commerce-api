package tests

import (
	"go/ast"
	"go/parser"
	"go/token"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"testing"

	"github.com/google/uuid"

	"github.com/escape/e-commerce-api/internal/testutil"
)

// MKT-T06, LAYER 1 — the static assertion.
//
// THE SERVER NEVER DEREFERENCES A STORED MARKETPLACE URL (PRD §1.4). The control
// is TOTAL ABSTENTION, not filtering: no allowlist, no DNS-rebinding-safe
// resolver, no egress proxy. A stored URL is a string that travels
// database -> JSON -> browser, parsed exactly once by net/url.Parse during
// validation, which performs no I/O and no DNS resolution.
//
// Why a static test and not only the runtime one. The runtime test
// (TestMKTT06...) proves that TODAY'S code paths issue no request. This one fails
// on the CODE, so it catches the feature the day it is written rather than the day
// somebody remembers to exercise it — a link-preview fetcher behind a config flag,
// a nightly link-health crawl in a worker, an OG scrape in the exporter.
//
// Why the https CHECK is not this control: https://127.0.0.1/,
// https://169.254.169.254/ and https://billing.internal.svc/ all satisfy it. The
// CHECK defends the browser's href; abstention defends the network.
//
// DOCUMENTED REFUSALS. Link previews, favicons, thumbnails and a link-health
// badge are each a separate feature with their own threat model and their own
// ADR — never an addition here. exporter/writer.go carries the matching precedent
// for the inverse direction: "A URL is not an upload."

// guardedPackages are the four packages that can see a stored marketplace URL.
var guardedPackages = []string{"marketplacelink", "product", "exporter", "importer"}

// bannedSymbols are dereference primitives, keyed by "package.Symbol".
//
// The ban is on SYMBOLS, not on the `net/http` import: product, exporter and
// importer all legitimately import net/http as HTTP *servers* — http.Request,
// http.StatusOK, http.ResponseWriter. Banning the import would be unenforceable
// and would therefore be dropped; banning the client-side symbols is precise.
var bannedSymbols = map[string]string{
	"http.Get":                    "an outbound GET",
	"http.Post":                   "an outbound POST",
	"http.PostForm":               "an outbound POST",
	"http.Head":                   "an outbound HEAD — a reachability probe is still a fetch",
	"http.Client":                 "an HTTP client",
	"http.Transport":              "an HTTP transport",
	"http.RoundTripper":           "an HTTP transport",
	"http.NewRequest":             "an outbound request",
	"http.NewRequestWithContext":  "an outbound request",
	"http.DefaultClient":          "an HTTP client",
	"http.DefaultTransport":       "an HTTP transport",
	"net.Dial":                    "a raw dial",
	"net.DialTimeout":             "a raw dial",
	"net.LookupHost":              "a DNS resolution — resolving a tenant host is already a leak",
	"net.LookupIP":                "a DNS resolution",
	"net.LookupAddr":              "a DNS resolution",
	"net.Resolver":                "a DNS resolver",
	"httputil.ReverseProxy":       "a proxy to a tenant-supplied host",
	"httputil.NewSingleHostProxy": "a proxy to a tenant-supplied host",
	"tls.Dial":                    "a raw dial",
	"exec.Command":                "a subprocess, which is how curl gets in",
}

func TestMKTT06NoPackageThatSeesAStoredURLCanDereferenceIt(t *testing.T) {
	root := testutil.RepoRoot()
	for _, pkg := range guardedPackages {
		t.Run(pkg, func(t *testing.T) {
			files := nonTestGoFiles(t, filepath.Join(root, pkg))
			if len(files) == 0 {
				t.Fatalf("no non-test .go files found in %s — the guard would be vacuous", pkg)
			}
			for _, path := range files {
				for _, found := range selectorsIn(t, path) {
					if why, banned := bannedSymbols[found.symbol]; banned {
						t.Errorf("%s:%d references %s (%s).\n"+
							"The server must never dereference a tenant-supplied URL (PRD §1.4). "+
							"A link preview, favicon, thumbnail or link-health badge is a separate "+
							"feature with its own threat model and its own ADR — not an addition here.",
							relTo(root, path), found.line, found.symbol, why)
					}
				}
			}
		})
	}
}

// marketplacelinkImports is the COMPLETE import set of the marketplacelink
// package, non-test files only.
//
// Asserting the whole set rather than only the absence of a few names is the
// point: adding ANY import to the one package whose entire job is to hold
// tenant-supplied URLs becomes a deliberate, reviewed act. A future maintainer who
// needs a new import edits this list and, in doing so, reads why it exists.
var marketplacelinkImports = map[string]bool{
	"bytes":                   true,
	"context":                 true,
	"encoding/json":           true,
	"fmt":                     true,
	"net/http":                true, // status codes only — see bannedSymbols
	"net/url":                 true, // Parse: no I/O, no DNS
	"strings":                 true,
	"unicode/utf8":            true,
	"github.com/google/uuid":  true,
	"github.com/jackc/pgx/v5": true,
	"github.com/escape/e-commerce-api/feature": true,
	"github.com/escape/e-commerce-api/web":     true,
}

func TestMarketplacelinkImportSetIsClosed(t *testing.T) {
	root := testutil.RepoRoot()
	seen := map[string]bool{}
	for _, path := range nonTestGoFiles(t, filepath.Join(root, "marketplacelink")) {
		fset := token.NewFileSet()
		file, err := parser.ParseFile(fset, path, nil, parser.ImportsOnly)
		if err != nil {
			t.Fatalf("parse %s: %v", path, err)
		}
		for _, spec := range file.Imports {
			p, err := strconv.Unquote(spec.Path.Value)
			if err != nil {
				t.Fatalf("%s: unquote %s: %v", path, spec.Path.Value, err)
			}
			seen[p] = true
			if !marketplacelinkImports[p] {
				t.Errorf("%s imports %q, which is not in the reviewed set.\n"+
					"marketplacelink holds tenant-supplied URLs and must import no HTTP "+
					"client, no dialer and no resolver. If this import is legitimate, add it "+
					"to marketplacelinkImports in tests/no_outbound_fetch_test.go and record "+
					"why in docs/design/marketplace-links-contract.md.",
					relTo(root, path), p)
			}
		}
	}

	// The list must not rot in the other direction either: an entry nobody imports
	// any more is a permission left lying around.
	var stale []string
	for p := range marketplacelinkImports {
		if !seen[p] {
			stale = append(stale, p)
		}
	}
	sort.Strings(stale)
	if len(stale) > 0 {
		t.Errorf("marketplacelinkImports allows imports the package no longer has: %v.\n"+
			"Remove them — a stale allowance is a permission left lying around.", stale)
	}
}

// TestNoRouteIsMountedForMarketplaceLinks is the structural half of "links are a
// field, not a resource".
//
// There is no /products/{id}/marketplace-links and there will not be one:
// a replace-set field on the product payload is the whole surface, which is what
// makes ids-are-not-stable and one-query-per-page true by construction. A route
// would also need its own RequireFeature, and the product routes must stay
// reachable when the module is off.
func TestNoRouteIsMountedForMarketplaceLinks(t *testing.T) {
	h := newHarness(t)
	h.signupAndVerify("Admin", "admin@noroute.test", "NoRoute")
	product := h.createProduct(t, map[string]any{"name": "P", "sku": "NOROUTE-1", "price": "1.00"})

	base := "/v1/products/" + product.ID.String() + "/marketplace-links"
	for _, path := range []string{base, base + "/", base + "/" + uuid.NewString(), "/v1/marketplace-links"} {
		for _, method := range []string{
			http.MethodGet, http.MethodPost, http.MethodPut,
			http.MethodPatch, http.MethodDelete,
		} {
			resp := h.do(method, path, nil)
			if resp.Status != http.StatusNotFound && resp.Status != http.StatusMethodNotAllowed {
				t.Errorf("%s %s answered %d; marketplace links have no routes of their own",
					method, path, resp.Status)
			}
		}
	}
}

// ---------------------------------------------------------------------------
// Helpers
// ---------------------------------------------------------------------------

type selectorRef struct {
	symbol string
	line   int
}

// selectorsIn returns every `pkg.Symbol` reference in a file, resolved against
// that file's own import aliases so an aliased import cannot slip past.
func selectorsIn(t *testing.T, path string) []selectorRef {
	t.Helper()
	fset := token.NewFileSet()
	file, err := parser.ParseFile(fset, path, nil, parser.AllErrors)
	if err != nil {
		t.Fatalf("parse %s: %v", path, err)
	}

	// local name -> last path segment, so `foo "net/http"` still reads as `http`.
	names := map[string]string{}
	for _, spec := range file.Imports {
		p, err := strconv.Unquote(spec.Path.Value)
		if err != nil {
			continue
		}
		base := p
		if i := strings.LastIndex(p, "/"); i >= 0 {
			base = p[i+1:]
		}
		local := base
		if spec.Name != nil {
			local = spec.Name.Name
		}
		names[local] = base
	}

	var out []selectorRef
	ast.Inspect(file, func(n ast.Node) bool {
		sel, ok := n.(*ast.SelectorExpr)
		if !ok {
			return true
		}
		ident, ok := sel.X.(*ast.Ident)
		if !ok {
			return true
		}
		canonical, imported := names[ident.Name]
		if !imported {
			return true
		}
		out = append(out, selectorRef{
			symbol: canonical + "." + sel.Sel.Name,
			line:   fset.Position(sel.Pos()).Line,
		})
		return true
	})
	return out
}

func nonTestGoFiles(t *testing.T, dir string) []string {
	t.Helper()
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatalf("read %s: %v", dir, err)
	}
	var out []string
	for _, e := range entries {
		name := e.Name()
		if e.IsDir() || !strings.HasSuffix(name, ".go") || strings.HasSuffix(name, "_test.go") {
			continue
		}
		out = append(out, filepath.Join(dir, name))
	}
	sort.Strings(out)
	return out
}

func relTo(root, path string) string {
	rel, err := filepath.Rel(root, path)
	if err != nil {
		return path
	}
	return rel
}
