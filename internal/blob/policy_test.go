package blob_test

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/escape/e-commerce-api/internal/blob"
)

const (
	testAccessKey = "AKIAEXAMPLE"
	testSecretKey = "secretsecretsecretsecret"
	maxImageBytes = 5 << 20
)

func testStore(t *testing.T, sse string) blob.Store {
	t.Helper()
	s, err := blob.Open(blob.Config{
		Bucket: "product-images", Region: "eu-west-1",
		AccessKey: testAccessKey, SecretKey: testSecretKey,
		CDNBaseURL: "https://cdn.example.com", SSE: sse,
		PresignTTL: 5 * time.Minute,
	})
	if err != nil {
		t.Fatalf("blob.Open: %v", err)
	}
	return s
}

type policyDoc struct {
	Expiration string            `json:"expiration"`
	Conditions []json.RawMessage `json:"conditions"`
}

func decodePolicy(t *testing.T, encoded string) policyDoc {
	t.Helper()
	raw, err := base64.StdEncoding.DecodeString(encoded)
	if err != nil {
		t.Fatalf("decode policy: %v", err)
	}
	var doc policyDoc
	if err := json.Unmarshal(raw, &doc); err != nil {
		t.Fatalf("unmarshal policy: %v", err)
	}
	return doc
}

// The policy IS the security boundary. Every one of these conditions closes a
// specific attack, so each is asserted individually.
func TestPresignUploadPolicyPinsEverything(t *testing.T) {
	s := testStore(t, "AES256")
	key := "orgs/0f9c1a2b-3c4d-5e6f-7081-92a3b4c5d6e7/pending/Xq7fabc"
	now := time.Date(2026, 8, 11, 10, 0, 0, 0, time.UTC)

	grant, err := s.PresignUpload(context.Background(), blob.UploadSpec{
		Key: key, ContentType: "image/jpeg", MinBytes: 1, MaxBytes: maxImageBytes, Now: now,
	})
	if err != nil {
		t.Fatalf("PresignUpload: %v", err)
	}

	for _, f := range []string{"key", "Content-Type", "acl", "policy",
		"x-amz-algorithm", "x-amz-credential", "x-amz-date", "x-amz-signature",
		"x-amz-server-side-encryption"} {
		if grant.Fields[f] == "" {
			t.Errorf("field %q is missing from the grant", f)
		}
	}
	if grant.Fields["key"] != key {
		t.Errorf("key field = %q, want %q", grant.Fields["key"], key)
	}
	if want := now.Add(5 * time.Minute); !grant.ExpiresAt.Equal(want) {
		t.Errorf("expires at %s, want %s", grant.ExpiresAt, want)
	}

	doc := decodePolicy(t, grant.Fields["policy"])
	if doc.Expiration != "2026-08-11T10:05:00Z" {
		t.Errorf("policy expiration = %q", doc.Expiration)
	}

	found := map[string]string{}
	var lengthRange []any
	for _, c := range doc.Conditions {
		var obj map[string]string
		if err := json.Unmarshal(c, &obj); err == nil {
			for k, v := range obj {
				found[k] = v
			}
			continue
		}
		var arr []any
		if err := json.Unmarshal(c, &arr); err == nil && len(arr) == 3 {
			lengthRange = arr
		}
	}

	tests := []struct {
		cond, want, why string
	}{
		{"bucket", "product-images", "the policy is bound to one bucket"},
		{"key", key, "an exact key, never starts-with: a prefix grant lets the client overwrite another product's image"},
		{"acl", "private", "the client cannot self-grant public-read"},
		{"Content-Type", "image/jpeg", "the stored object's served type cannot become text/html"},
		{"x-amz-server-side-encryption", "AES256", "encryption cannot be omitted"},
	}
	for _, tt := range tests {
		t.Run(tt.cond, func(t *testing.T) {
			if found[tt.cond] != tt.want {
				t.Fatalf("policy condition %s = %q, want %q (%s)", tt.cond, found[tt.cond], tt.want, tt.why)
			}
		})
	}

	t.Run("content-length-range", func(t *testing.T) {
		if len(lengthRange) != 3 || lengthRange[0] != "content-length-range" {
			t.Fatalf("content-length-range condition missing: %v", lengthRange)
		}
		if lengthRange[1].(float64) != 1 || int64(lengthRange[2].(float64)) != maxImageBytes {
			t.Fatalf("range = [%v %v], want [1 %d]; storage must reject oversize at the edge",
				lengthRange[1], lengthRange[2], maxImageBytes)
		}
	})
}

func TestPresignUploadIsDeterministicAndKeyBound(t *testing.T) {
	s := testStore(t, "")
	now := time.Date(2026, 8, 11, 10, 0, 0, 0, time.UTC)
	sign := func(key string) *blob.Grant {
		t.Helper()
		g, err := s.PresignUpload(context.Background(), blob.UploadSpec{
			Key: key, ContentType: "image/png", MinBytes: 1, MaxBytes: maxImageBytes, Now: now,
		})
		if err != nil {
			t.Fatalf("presign: %v", err)
		}
		return g
	}

	a, again, b := sign("orgs/x/pending/aaaa"), sign("orgs/x/pending/aaaa"), sign("orgs/x/pending/bbbb")

	if a.Fields["x-amz-signature"] != again.Fields["x-amz-signature"] {
		t.Fatal("the same inputs produced two signatures")
	}
	if a.Fields["x-amz-signature"] == b.Fields["x-amz-signature"] {
		t.Fatal("two different keys share a signature; the key is not covered by the policy")
	}
	if _, ok := a.Fields["x-amz-server-side-encryption"]; ok {
		t.Fatal("SSE field present although SSE is disabled")
	}
}

// Both are required, because a grant without them is a grant without a size cap
// or without a destination.
func TestPresignUploadRequiresKeyAndMaxBytes(t *testing.T) {
	s := testStore(t, "")
	tests := []struct {
		name string
		spec blob.UploadSpec
	}{
		{"no key", blob.UploadSpec{ContentType: "image/png", MaxBytes: 10}},
		{"no max bytes", blob.UploadSpec{Key: "orgs/x/pending/a", ContentType: "image/png"}},
		{"negative max bytes", blob.UploadSpec{Key: "orgs/x/pending/a", MaxBytes: -1}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if _, err := s.PresignUpload(context.Background(), tt.spec); err == nil {
				t.Fatal("want an error")
			}
		})
	}
}

func TestUploadURLShape(t *testing.T) {
	tests := []struct {
		name string
		cfg  blob.Config
		want string
	}{
		{"aws virtual-hosted",
			blob.Config{Bucket: "b", Region: "eu-west-1"},
			"https://b.s3.eu-west-1.amazonaws.com"},
		{"minio path-style",
			blob.Config{Bucket: "b", Region: "us-east-1", Endpoint: "http://localhost:9000", PathStyle: true},
			"http://localhost:9000/b"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			s, err := blob.Open(tt.cfg)
			if err != nil {
				t.Fatalf("Open: %v", err)
			}
			g, err := s.PresignUpload(context.Background(), blob.UploadSpec{
				Key: "orgs/x/pending/y", ContentType: "image/png", MaxBytes: 10,
			})
			if err != nil {
				t.Fatalf("presign: %v", err)
			}
			if g.URL != tt.want {
				t.Fatalf("upload url = %q, want %q", g.URL, tt.want)
			}
		})
	}
}

// PublicURL prefixes the CDN and does not escape; ObjectURL always uses the
// origin and does escape. They are two methods on purpose — imports/ and
// exports/ are excluded from the CDN origin — and the escaping divergence is
// pre-existing behaviour this merge preserved deliberately.
func TestPublicURLObjectURLAndCDNHost(t *testing.T) {
	s := testStore(t, "")
	key := "orgs/0f9c1a2b-3c4d-5e6f-7081-92a3b4c5d6e7/img/Xq7f/orig.jpg"

	if got, want := s.PublicURL(key), "https://cdn.example.com/"+key; got != want {
		t.Fatalf("PublicURL = %q, want %q", got, want)
	}
	if got := s.ObjectURL(key); !strings.HasPrefix(got, "https://product-images.s3.eu-west-1.amazonaws.com/") ||
		!strings.Contains(got, "%2F") {
		t.Fatalf("ObjectURL = %q, want the escaped origin URL", got)
	}
	if got := s.CDNHost(); got != "cdn.example.com" {
		t.Fatalf("CDNHost = %q, want cdn.example.com", got)
	}
}

// Content-Disposition is built by string interpolation, so a filename carrying
// CR, LF, a quote or a backslash could break out of the header. Both callers
// sanitise already; this is the defence that survives a third caller.
func TestSignedGetURLValidatesTheFilename(t *testing.T) {
	s := testStore(t, "")
	hostile := []string{
		"a\r\nX-Injected: 1",
		"a\nb.csv",
		`quote".csv`,
		`back\slash.csv`,
		"nul\x00.csv",
		strings.Repeat("a", 200) + ".csv",
	}
	for _, name := range hostile {
		if _, err := s.SignedGetURL(context.Background(), "orgs/x/exports/a.csv",
			time.Minute, blob.DownloadOptions{Filename: name}); err == nil {
			t.Errorf("filename %q was accepted", name)
		}
	}

	// Behaviour-preserving for every caller that exists: these are the shapes
	// importer.ErrorReportFilename and exporter.FilenameOf produce.
	for _, name := range []string{"", "products-aug-errors.csv", "products-2026-08-12-abc.csv"} {
		if _, err := s.SignedGetURL(context.Background(), "orgs/x/exports/a.csv",
			time.Minute, blob.DownloadOptions{Filename: name}); err != nil {
			t.Errorf("filename %q rejected: %v", name, err)
		}
	}
}

// Structural, not documentary: the invariant is that no code path in this
// package can EMIT `starts-with` for a key. Comments are allowed to name it —
// that is how the rule stays legible — so this walks the AST and inspects
// string literals only, which is the set of things that can reach a policy
// document.
func TestNoStartsWithLiteralAnywhereInThePackage(t *testing.T) {
	fset := token.NewFileSet()
	pkgs, err := parser.ParseDir(fset, ".", func(fi os.FileInfo) bool {
		return !strings.HasSuffix(fi.Name(), "_test.go")
	}, 0)
	if err != nil {
		t.Fatalf("parse package: %v", err)
	}
	if len(pkgs) == 0 {
		t.Fatal("no package parsed; this test would pass vacuously")
	}
	for _, pkg := range pkgs {
		for name, file := range pkg.Files {
			ast.Inspect(file, func(n ast.Node) bool {
				lit, ok := n.(*ast.BasicLit)
				if ok && lit.Kind == token.STRING && strings.Contains(lit.Value, "starts-with") {
					t.Errorf("%s:%s emits the literal `starts-with`: a prefix grant lets "+
						"one leaked policy overwrite every image in the organization",
						filepath.Base(name), fset.Position(lit.Pos()).String())
				}
				return true
			})
		}
	}
}
