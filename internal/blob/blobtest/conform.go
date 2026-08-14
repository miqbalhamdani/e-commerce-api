// Package blobtest is the driver conformance suite: docs/05 §4.5f STO-T01..T11,
// written once and run against every driver.
//
// It ships NO implementation of blob.Store, and it never will. A conformance
// suite that also shipped an in-memory fake would let the policy assertions —
// which are the whole point — pass vacuously against a fake that enforces
// nothing. Every case here runs against a real store: MinIO for the s3 driver,
// a real scratch bucket for anything else.
//
// The upload cases post the grant with a real multipart HTTP POST built from
// Grant.Fields verbatim, exactly as a browser would. The happy path does not
// index the map by a single field name — that is what proves the opaque-fields
// contract in docs/03 §5 and what keeps the suite driver-agnostic.
package blobtest

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"log/slog"
	"mime/multipart"
	"net/http"
	"os"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/escape/e-commerce-api/internal/blob"
)

// Fixture is one driver under test.
type Fixture struct {
	Store blob.Store
	// Prefix is a unique scratch prefix. The suite cleans up after itself.
	Prefix string
}

// The two field names that are common to every POST-policy dialect by
// definition: S3 and OSS both call them `key` and `Content-Type` (see the
// branch-B notes in docs/design/storage-port-contract.md §8). They are used
// ONLY by the rejection cases, which have to tamper with a specific condition
// to prove it is enforced. The happy path indexes nothing.
const (
	fieldKey         = "key"
	fieldContentType = "Content-Type"
)

// Run executes the conformance suite against one driver.
func Run(t *testing.T, newFixture func(t *testing.T) Fixture) {
	t.Helper()

	cases := []struct {
		name string
		fn   func(*testing.T, Fixture)
	}{
		{"STO-T01_presigned_upload_round_trip", stoT01},
		{"STO-T02_oversize_rejected_by_storage", stoT02},
		{"STO-T03_wrong_key_rejected", stoT03},
		{"STO-T04_wrong_content_type_rejected", stoT04},
		{"STO-T05_expired_grant_rejected", stoT05},
		{"STO-T06_delete_and_prefix_sweep", stoT06},
		{"STO-T07_csv_upload_and_signed_download", stoT07},
		{"STO-T08_pending_prefix_not_publicly_readable", stoT08},
		{"STO-T09_bucket_cors", stoT09},
		{"STO-T10_server_side_copy_replaces_type", stoT10},
		{"STO-T11_capabilities_match_observed_behaviour", stoT11},
		{"key_round_trip_is_byte_exact", keyFidelity},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f := newFixture(t)
			t.Cleanup(func() {
				if err := f.Store.DeletePrefix(context.WithoutCancel(context.Background()), f.Prefix); err != nil {
					t.Logf("cleanup %s: %v", f.Prefix, err)
				}
			})
			tc.fn(t, f)
		})
	}
}

// ---------------------------------------------------------------------------
// The cases
// ---------------------------------------------------------------------------

// STO-T01 — request a grant, upload with a browser-equivalent multipart POST,
// read the object back, promote it, and read the promoted copy.
func stoT01(t *testing.T, f Fixture) {
	ctx := t.Context()
	key := f.Prefix + "pending/tok-01"
	body := pngBytes()

	grant := presign(t, f, blob.UploadSpec{
		Key: key, ContentType: "image/png", MinBytes: 1, MaxBytes: 5 << 20,
	})
	mustUpload(t, grant, nil, body)

	info, err := f.Store.Head(ctx, key)
	if err != nil {
		t.Fatalf("Head after upload: %v", err)
	}
	if info.Size != int64(len(body)) {
		t.Errorf("size = %d, want %d", info.Size, len(body))
	}
	if info.ContentType != "image/png" {
		t.Errorf("content type = %q, want image/png", info.ContentType)
	}

	rc, err := f.Store.Get(ctx, key)
	if err != nil {
		t.Fatalf("Get: %v", err)
	}
	got, err := io.ReadAll(rc)
	_ = rc.Close()
	if err != nil {
		t.Fatalf("read: %v", err)
	}
	if !bytes.Equal(got, body) {
		t.Fatal("the bytes read back are not the bytes uploaded")
	}

	// Promote, and read the promoted key back — the served copy.
	dst := f.Prefix + "img/tok-01/orig.png"
	if err := f.Store.Copy(ctx, key, dst, blob.CopyOptions{ContentType: "image/png"}); err != nil {
		t.Fatalf("Copy: %v", err)
	}
	if _, err := f.Store.Head(ctx, dst); err != nil {
		t.Fatalf("Head promoted: %v", err)
	}
	if u := f.Store.PublicURL(dst); u == "" || !strings.HasSuffix(u, dst) {
		t.Errorf("PublicURL = %q, want a URL ending in the key", u)
	}

	// A missing object is the sentinel, not an SDK error type.
	if _, err := f.Store.Head(ctx, f.Prefix+"nope"); !blob.IsNotFound(err) {
		t.Errorf("Head of a missing key = %v, want blob.ErrNotFound", err)
	}
	if _, err := f.Store.Get(ctx, f.Prefix+"nope"); !blob.IsNotFound(err) {
		t.Errorf("Get of a missing key = %v, want blob.ErrNotFound", err)
	}
}

// STO-T02 — oversize is rejected BY STORAGE at the edge, not by us. The
// application's own size pre-check is UX; content-length-range is the control.
func stoT02(t *testing.T, f Fixture) {
	ctx := t.Context()
	key := f.Prefix + "pending/tok-02"

	grant := presign(t, f, blob.UploadSpec{
		Key: key, ContentType: "text/plain", MinBytes: 1, MaxBytes: 1024,
	})
	resp := upload(t, grant, nil, bytes.Repeat([]byte("A"), 4096))
	if resp.status < 400 {
		t.Fatalf("storage ACCEPTED an oversize upload (HTTP %d): the "+
			"content-length-range condition is not enforced on this endpoint, "+
			"so the size cap does not exist. body: %s", resp.status, resp.body)
	}
	assertAbsent(t, ctx, f, key)

	// And the same grant with a body inside the range still works, so the
	// rejection above is the size and not the grant.
	mustUpload(t, presign(t, f, blob.UploadSpec{
		Key: key, ContentType: "text/plain", MinBytes: 1, MaxBytes: 1024,
	}), nil, []byte("small"))
}

// STO-T03 — the policy pins ONE EXACT key. A `starts-with` prefix would let a
// leaked grant overwrite another product's image.
func stoT03(t *testing.T, f Fixture) {
	ctx := t.Context()
	signed := f.Prefix + "pending/tok-03"
	other := f.Prefix + "pending/tok-03-victim"

	grant := presign(t, f, blob.UploadSpec{
		Key: signed, ContentType: "text/plain", MinBytes: 1, MaxBytes: 1024,
	})
	resp := upload(t, grant, map[string]string{fieldKey: other}, []byte("hostile"))
	if resp.status < 400 {
		t.Fatalf("storage ACCEPTED an upload to a key the policy did not sign "+
			"(HTTP %d): one leaked grant is write access to the whole prefix. body: %s",
			resp.status, resp.body)
	}
	assertAbsent(t, ctx, f, other)

	// Sibling escapes, not just a different leaf.
	for _, k := range []string{
		f.Prefix + "img/tok-03/orig.png",
		signed + "/../tok-03-victim",
		strings.TrimSuffix(f.Prefix, "/") + "-other/pending/tok-03",
	} {
		r := upload(t, grant, map[string]string{fieldKey: k}, []byte("hostile"))
		if r.status < 400 {
			t.Errorf("upload to unsigned key %q accepted (HTTP %d)", k, r.status)
		}
	}
}

// STO-T04 — the declared content type is pinned with `eq`.
func stoT04(t *testing.T, f Fixture) {
	ctx := t.Context()
	key := f.Prefix + "pending/tok-04"

	grant := presign(t, f, blob.UploadSpec{
		Key: key, ContentType: "image/png", MinBytes: 1, MaxBytes: 1 << 20,
	})
	resp := upload(t, grant, map[string]string{fieldContentType: "text/html"}, pngBytes())
	if resp.status < 400 {
		t.Fatalf("storage ACCEPTED an upload declaring a content type the policy "+
			"did not sign (HTTP %d). body: %s", resp.status, resp.body)
	}
	assertAbsent(t, ctx, f, key)
}

// STO-T05 — an expired grant is refused. The clock is the server's, injected
// through UploadSpec.Now so the test does not sleep.
func stoT05(t *testing.T, f Fixture) {
	ctx := t.Context()
	key := f.Prefix + "pending/tok-05"

	grant := presign(t, f, blob.UploadSpec{
		Key: key, ContentType: "text/plain", MinBytes: 1, MaxBytes: 1024,
		TTL: time.Minute, Now: time.Now().Add(-30 * time.Minute),
	})
	if !grant.ExpiresAt.Before(time.Now()) {
		t.Fatalf("the fixture grant is not expired: %s", grant.ExpiresAt)
	}
	resp := upload(t, grant, nil, []byte("late"))
	if resp.status < 400 {
		t.Fatalf("storage ACCEPTED an expired grant (HTTP %d). body: %s", resp.status, resp.body)
	}
	assertAbsent(t, ctx, f, key)
}

// STO-T06 — delete plus the prefix sweep removes the original and both
// derivatives, and a replay of the same sweep succeeds. The media deletion
// outbox replays rows, so an error on an already-gone object would leave a row
// retrying forever.
func stoT06(t *testing.T, f Fixture) {
	ctx := t.Context()
	dir := f.Prefix + "img/tok-06/"
	keys := []string{dir + "orig.png", dir + "thumb-200.jpg", dir + "display-800.jpg"}
	for _, k := range keys {
		put(t, f, k, []byte("x"), "image/png")
	}
	if got := list(t, f, dir); len(got) != 3 {
		t.Fatalf("seeded %d objects, want 3", len(got))
	}

	if err := f.Store.DeletePrefix(ctx, dir); err != nil {
		t.Fatalf("DeletePrefix: %v", err)
	}
	if got := list(t, f, dir); len(got) != 0 {
		t.Fatalf("after DeletePrefix: %v", got)
	}

	// Idempotence, three ways — all three are outbox replay paths.
	if err := f.Store.DeletePrefix(ctx, dir); err != nil {
		t.Errorf("replayed DeletePrefix on an empty prefix: %v", err)
	}
	if err := f.Store.DeletePrefix(ctx, f.Prefix+"never-existed/"); err != nil {
		t.Errorf("DeletePrefix on a prefix that never existed: %v", err)
	}
	if err := f.Store.Delete(ctx, keys...); err != nil {
		t.Errorf("Delete of already-absent keys: %v", err)
	}
}

// STO-T07 — the CSV path: upload through a grant, read it as a stream, write
// one back with the streaming writer, and sign a download for it.
func stoT07(t *testing.T, f Fixture) {
	ctx := t.Context()
	key := f.Prefix + "imports/tok-07.csv"
	csv := []byte("sku,name\nA-1,Widget\n")

	mustUpload(t, presign(t, f, blob.UploadSpec{
		Key: key, ContentType: "text/csv", MinBytes: 1, MaxBytes: 25 << 20,
	}), nil, csv)

	rc, err := f.Store.Get(ctx, key)
	if err != nil {
		t.Fatalf("Get: %v", err)
	}
	got, err := io.ReadAll(rc)
	_ = rc.Close()
	if err != nil || !bytes.Equal(got, csv) {
		t.Fatalf("streamed read = %q (%v), want %q", got, err, csv)
	}

	// The streaming writer, across the part boundary: more than one PartSize
	// forces a real multipart upload rather than the single-PUT tail path.
	outKey := f.Prefix + "exports/tok-07.csv"
	w, err := f.Store.NewWriter(ctx, outKey, blob.PutOptions{ContentType: "text/csv; charset=utf-8"})
	if err != nil {
		t.Fatalf("NewWriter: %v", err)
	}
	chunk := bytes.Repeat([]byte("a"), 1<<20)
	var written int64
	for range 6 {
		n, err := w.Write(chunk)
		if err != nil {
			t.Fatalf("write: %v", err)
		}
		written += int64(n)
	}
	if err := w.Close(); err != nil {
		t.Fatalf("close writer: %v", err)
	}
	w.Abort() // a no-op after Close
	if w.Written() != written {
		t.Errorf("Written() = %d, want %d", w.Written(), written)
	}
	info, err := f.Store.Head(ctx, outKey)
	if err != nil {
		t.Fatalf("Head export: %v", err)
	}
	if info.Size != written {
		t.Errorf("stored size = %d, want %d", info.Size, written)
	}

	// A zero-byte export is a valid result (header-only, no products) and must
	// not fail the way an empty multipart upload would.
	emptyKey := f.Prefix + "exports/tok-07-empty.csv"
	ew, err := f.Store.NewWriter(ctx, emptyKey, blob.PutOptions{ContentType: "text/csv; charset=utf-8"})
	if err != nil {
		t.Fatalf("NewWriter empty: %v", err)
	}
	if err := ew.Close(); err != nil {
		t.Fatalf("close empty writer: %v", err)
	}
	if info, err := f.Store.Head(ctx, emptyKey); err != nil || info.Size != 0 {
		t.Errorf("empty export: info = %+v, err = %v", info, err)
	}

	// The signed download: the URL must fetch, and it must arrive as an
	// attachment so a CSV cannot render inline under the storage origin.
	url, err := f.Store.SignedGetURL(ctx, outKey, 5*time.Minute,
		blob.DownloadOptions{Filename: "products.csv", ContentType: "text/csv; charset=utf-8"})
	if err != nil {
		t.Fatalf("SignedGetURL: %v", err)
	}
	resp, err := http.Get(url) //nolint:gosec // the URL is the one under test
	if err != nil {
		t.Fatalf("GET signed url: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("signed download = HTTP %d", resp.StatusCode)
	}
	if cd := resp.Header.Get("Content-Disposition"); !strings.Contains(cd, "attachment") {
		t.Errorf("Content-Disposition = %q, want an attachment", cd)
	}
	if ct := resp.Header.Get("Content-Type"); !strings.HasPrefix(ct, "text/csv") {
		t.Errorf("Content-Type = %q, want text/csv", ct)
	}

	// The signature covers the key: editing it invalidates the URL rather than
	// pointing it at another organization's object.
	tampered := strings.Replace(url, "tok-07.csv", "tok-07x.csv", 1)
	if tampered != url {
		r, err := http.Get(tampered) //nolint:gosec // deliberately tampered
		if err == nil {
			defer r.Body.Close()
			if r.StatusCode < 400 {
				t.Errorf("a key-edited signed URL was honoured (HTTP %d)", r.StatusCode)
			}
		}
	}
}

// STO-T08 — the pending prefix is not readable through the unauthenticated
// origin. The other half of this control — excluding pending/, imports/ and
// exports/ from the CDN origin — is bucket configuration, not driver behaviour,
// and is tracked as open question 7 of the design.
func stoT08(t *testing.T, f Fixture) {
	key := f.Prefix + "pending/tok-08"
	put(t, f, key, pngBytes(), "image/png")

	for _, u := range []string{f.Store.ObjectURL(key), f.Store.PublicURL(key)} {
		resp, err := http.Get(u) //nolint:gosec // the URL is the one under test
		if err != nil {
			continue // unroutable origin (a real CDN host in config) is a pass
		}
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 512))
		_ = resp.Body.Close()
		if resp.StatusCode < 400 {
			t.Errorf("pending object is readable unauthenticated at %s (HTTP %d): %s",
				u, resp.StatusCode, body)
		}
	}
}

// STO-T09 — bucket CORS. Deliberately not asserted here: CORS is bucket
// configuration provisioned by infrastructure, identically required for every
// driver and settable by none of them from Go. It skips LOUDLY rather than
// reporting a pass it did not earn.
func stoT09(t *testing.T, _ Fixture) {
	const msg = "STO-T09 (bucket CORS) is bucket configuration, not driver " +
		"behaviour: it is provisioned by infrastructure per bucket and is " +
		"tracked as unassigned bucket-side setup in " +
		"docs/design/storage-port-contract.md §10. " +
		"It is NOT covered by this suite."
	slog.Warn("blobtest: skipping STO-T09", "reason", msg)
	t.Skip(msg)
}

// STO-T10 — the promote copy sets the SERVER-CHOSEN content type with REPLACE.
// Inheriting the source's type would let an attacker-declared text/html survive
// onto the CDN origin: stored XSS on the CDN hostname.
func stoT10(t *testing.T, f Fixture) {
	ctx := t.Context()
	src := f.Prefix + "pending/tok-10"
	dst := f.Prefix + "img/tok-10/orig.png"

	// The source is stored with the type the CLIENT declared.
	put(t, f, src, pngBytes(), "application/octet-stream")

	if err := f.Store.Copy(ctx, src, dst, blob.CopyOptions{ContentType: "image/png"}); err != nil {
		t.Fatalf("Copy: %v", err)
	}
	info, err := f.Store.Head(ctx, dst)
	if err != nil {
		t.Fatalf("Head destination: %v", err)
	}
	if info.ContentType != "image/png" {
		t.Fatalf("copied object's stored type = %q, want the server-set image/png; "+
			"the driver inherited the source's type", info.ContentType)
	}
	// The source is untouched: promote copies, it does not move.
	if si, err := f.Store.Head(ctx, src); err != nil || si.ContentType != "application/octet-stream" {
		t.Errorf("source after copy: %+v (%v)", si, err)
	}
	// An empty content type must be an error, never a silent fall back to
	// inheriting the source's.
	if err := f.Store.Copy(ctx, src, dst+".2", blob.CopyOptions{}); err == nil {
		t.Error("Copy accepted an empty content type")
	}
}

// STO-T11 — Capabilities() must match observed behaviour. A claim is not a
// capability.
func stoT11(t *testing.T, f Fixture) {
	ctx := t.Context()
	caps := f.Store.Capabilities()

	if !caps.PresignedPOST {
		t.Fatal("this suite only knows how to exercise a POST-policy driver")
	}

	if caps.ExactKeyPolicy {
		// The claim is only worth what STO-T03 proves. Re-assert the core of it
		// here so a driver cannot pass T11 while T03 is skipped.
		key := f.Prefix + "pending/tok-11"
		grant := presign(t, f, blob.UploadSpec{
			Key: key, ContentType: "text/plain", MinBytes: 1, MaxBytes: 1024,
		})
		if r := upload(t, grant, map[string]string{fieldKey: key + "-elsewhere"}, []byte("x")); r.status < 400 {
			t.Errorf("driver claims ExactKeyPolicy but accepted a mismatched key (HTTP %d)", r.status)
		}
	}

	if caps.ServerSideCopy {
		src := f.Prefix + "pending/tok-11-copy"
		put(t, f, src, []byte("copy me"), "text/plain")
		if err := f.Store.Copy(ctx, src, f.Prefix+"img/tok-11/orig.txt",
			blob.CopyOptions{ContentType: "text/plain"}); err != nil {
			t.Errorf("driver claims ServerSideCopy but Copy failed: %v", err)
		}
	}

	if caps.SSE {
		key := f.Prefix + "pending/tok-11-sse"
		put(t, f, key, []byte("secret"), "text/plain")
		grant := presign(t, f, blob.UploadSpec{
			Key: key, ContentType: "text/plain", MinBytes: 1, MaxBytes: 1024,
		})
		// A driver claiming SSE must pin it in the policy, so the grant carries
		// an encryption field. It is the one place the suite counts fields
		// instead of naming one.
		if len(grant.Fields) < 8 {
			t.Errorf("driver claims SSE but the grant carries only %d fields", len(grant.Fields))
		}
	}
}

// keyFidelity — a driver that rewrites keys (strips a leading slash, collapses
// //, percent-decodes %2F, normalises Unicode) could collapse two distinct keys
// into one, or make Head miss what Put wrote. Isolation depends on the key
// surviving byte for byte.
func keyFidelity(t *testing.T, f Fixture) {
	ctx := t.Context()
	// Every character class the key derivation can produce: UUID hyphens, path
	// separators, the base64url token alphabet, and a dot before the extension.
	key := f.Prefix + "orgs/0f9c1a2b-3c4d-5e6f-7081-92a3b4c5d6e7/img/aZ09-_xY/orig.jpg"
	body := []byte("fidelity")

	put(t, f, key, body, "image/jpeg")
	if _, err := f.Store.Head(ctx, key); err != nil {
		t.Fatalf("Head the key just written: %v", err)
	}
	rc, err := f.Store.Get(ctx, key)
	if err != nil {
		t.Fatalf("Get: %v", err)
	}
	got, _ := io.ReadAll(rc)
	_ = rc.Close()
	if !bytes.Equal(got, body) {
		t.Fatalf("read %q, want %q", got, body)
	}

	keys := list(t, f, f.Prefix+"orgs/")
	if len(keys) != 1 || keys[0] != key {
		t.Fatalf("List returned %v, want exactly [%q]", keys, key)
	}

	// Ranged reads, including the past-the-end case the importer relies on.
	head, err := f.Store.GetRange(ctx, key, 0, 3)
	if err != nil || string(head) != "fide" {
		t.Errorf("GetRange(0,3) = %q (%v), want \"fide\"", head, err)
	}
	past, err := f.Store.GetRange(ctx, key, 10_000, 10_100)
	if err != nil || past != nil {
		t.Errorf("GetRange past the end = %q (%v), want (nil, nil)", past, err)
	}

	if err := f.Store.Delete(ctx, key); err != nil {
		t.Fatalf("Delete: %v", err)
	}
	if _, err := f.Store.Head(ctx, key); !blob.IsNotFound(err) {
		t.Errorf("after Delete, Head = %v, want blob.ErrNotFound", err)
	}
}

// ---------------------------------------------------------------------------
// Helpers
// ---------------------------------------------------------------------------

func presign(t *testing.T, f Fixture, spec blob.UploadSpec) *blob.Grant {
	t.Helper()
	g, err := f.Store.PresignUpload(t.Context(), spec)
	if err != nil {
		t.Fatalf("PresignUpload(%s): %v", spec.Key, err)
	}
	return g
}

type postResult struct {
	status int
	body   string
}

// upload posts the grant as a browser would: every field of Grant.Fields, in
// map order, then the file part last. override tampers with named fields and is
// used ONLY by the rejection cases.
func upload(t *testing.T, g *blob.Grant, override map[string]string, body []byte) postResult {
	t.Helper()

	var buf bytes.Buffer
	mw := multipart.NewWriter(&buf)
	// Sorted for reproducibility of a failure, not because order matters: S3
	// requires only that the file part comes last.
	names := make([]string, 0, len(g.Fields))
	for k := range g.Fields {
		names = append(names, k)
	}
	sort.Strings(names)
	for _, k := range names {
		v := g.Fields[k]
		if o, ok := override[k]; ok {
			v = o
		}
		if err := mw.WriteField(k, v); err != nil {
			t.Fatalf("write field: %v", err)
		}
	}
	part, err := mw.CreateFormFile("file", "upload.bin")
	if err != nil {
		t.Fatalf("create file part: %v", err)
	}
	if _, err := part.Write(body); err != nil {
		t.Fatalf("write file part: %v", err)
	}
	if err := mw.Close(); err != nil {
		t.Fatalf("close multipart: %v", err)
	}

	req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, g.URL, &buf)
	if err != nil {
		t.Fatalf("new request: %v", err)
	}
	req.Header.Set("Content-Type", mw.FormDataContentType())

	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("POST %s: %v", g.URL, err)
	}
	defer resp.Body.Close()
	rb, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
	return postResult{status: resp.StatusCode, body: string(rb)}
}

func mustUpload(t *testing.T, g *blob.Grant, override map[string]string, body []byte) {
	t.Helper()
	r := upload(t, g, override, body)
	if r.status >= 300 {
		t.Fatalf("upload failed: HTTP %d: %s", r.status, r.body)
	}
}

func put(t *testing.T, f Fixture, key string, body []byte, contentType string) {
	t.Helper()
	if err := f.Store.Put(t.Context(), key, bytes.NewReader(body),
		blob.PutOptions{ContentType: contentType}); err != nil {
		t.Fatalf("Put %s: %v", key, err)
	}
}

func list(t *testing.T, f Fixture, prefix string) []string {
	t.Helper()
	keys, err := f.Store.List(t.Context(), prefix)
	if err != nil {
		t.Fatalf("List %s: %v", prefix, err)
	}
	sort.Strings(keys)
	return keys
}

func assertAbsent(t *testing.T, ctx context.Context, f Fixture, key string) {
	t.Helper()
	if _, err := f.Store.Head(ctx, key); !blob.IsNotFound(err) {
		t.Errorf("object %s exists after a rejected upload (Head err = %v)", key, err)
	}
}

// pngBytes is the smallest valid PNG: enough for a magic-byte sniff and a
// content-type assertion, small enough to post a hundred times.
func pngBytes() []byte {
	return []byte{
		0x89, 'P', 'N', 'G', 0x0d, 0x0a, 0x1a, 0x0a,
		0x00, 0x00, 0x00, 0x0d, 'I', 'H', 'D', 'R',
		0x00, 0x00, 0x00, 0x01, 0x00, 0x00, 0x00, 0x01,
		0x08, 0x06, 0x00, 0x00, 0x00, 0x1f, 0x15, 0xc4, 0x89,
		0x00, 0x00, 0x00, 0x0a, 'I', 'D', 'A', 'T',
		0x78, 0x9c, 0x63, 0x00, 0x01, 0x00, 0x00, 0x05, 0x00, 0x01,
		0x0d, 0x0a, 0x2d, 0xb4,
		0x00, 0x00, 0x00, 0x00, 'I', 'E', 'N', 'D', 0xae, 0x42, 0x60, 0x82,
	}
}

// SkipUnlessEnv is how an environment-gated driver suite skips LOUDLY. A silent
// pass is the failure mode the whole conformance tier exists to prevent: a
// release gate everyone has learned to ignore is worse than no gate.
func SkipUnlessEnv(t *testing.T, driver string, vars ...string) {
	t.Helper()
	var missing []string
	for _, v := range vars {
		if strings.TrimSpace(os.Getenv(v)) == "" {
			missing = append(missing, v)
		}
	}
	if len(missing) == 0 {
		return
	}
	msg := fmt.Sprintf(
		"SKIPPING the %s live smoke suite: %s not set. This driver is therefore "+
			"UNVERIFIED against a real bucket by this run.",
		driver, strings.Join(missing, ", "))
	slog.Warn("blobtest: live driver suite skipped", "driver", driver, "missing", missing)
	fmt.Fprintln(os.Stderr, "blobtest: "+msg)
	t.Skip(msg)
}
