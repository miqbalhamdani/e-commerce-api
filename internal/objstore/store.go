// Package objstore is the generic S3 mechanics shared by the importer and the
// exporter.
//
// It holds ONLY what is genuinely storage-generic: a presigned POST signer, a
// head, two read paths (ranged and streaming), a streaming multipart writer, a
// signed GET minter and a delete. Every policy decision — which key, which
// prefix, which size cap, which content types, which TTL — belongs to the
// feature that owns the object and lives in importer/keys.go or
// exporter/keys.go.
//
// media/storage.go is deliberately NOT refactored onto this. Six of its seven
// security-relevant knobs differ from CSV's and its pending/->promote step does
// not apply at all; generalising it would produce a function whose body is
// `if isImage { … } else { … }`, where an edit for images can silently loosen
// CSV. objstore earns its place in internal/ because it has two consumers at
// birth, which is the stated trigger for promoting shared code.
//
// Concrete struct, no interface: MinIO is the real second implementation and it
// speaks the same protocol.
package objstore

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	awscreds "github.com/aws/aws-sdk-go-v2/credentials"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/aws-sdk-go-v2/service/s3/types"
	"github.com/aws/smithy-go"
)

// ErrNotFound is returned when an object does not exist.
var ErrNotFound = errors.New("objstore: object not found")

// Config configures the store. Mirrors media's StorageConfig minus the
// image-specific knobs, so a single set of environment variables serves both.
type Config struct {
	Bucket    string
	Region    string
	Endpoint  string // empty = real AWS S3
	AccessKey string
	SecretKey string
	// PathStyle addresses the bucket as {endpoint}/{bucket}/{key}. MinIO needs
	// it unless DNS is configured for virtual-host style.
	PathStyle bool
	// SSE is the server-side-encryption algorithm pinned into presign policies
	// and set on written objects. Empty disables it (MinIO in tests).
	SSE string
}

// Store is the S3 wrapper.
type Store struct {
	cfg       Config
	client    *s3.Client
	presign   *s3.PresignClient
	uploadURL string
}

// New builds the client. It never dials.
func New(cfg Config) (*Store, error) {
	if cfg.Bucket == "" {
		return nil, errors.New("objstore: bucket is required")
	}
	if cfg.Region == "" {
		cfg.Region = "us-east-1"
	}

	client := s3.New(s3.Options{
		Region:       cfg.Region,
		Credentials:  awscreds.NewStaticCredentialsProvider(cfg.AccessKey, cfg.SecretKey, ""),
		UsePathStyle: cfg.PathStyle,
		BaseEndpoint: endpointPtr(cfg.Endpoint),
	})

	s := &Store{cfg: cfg, client: client, presign: s3.NewPresignClient(client)}

	switch {
	case cfg.Endpoint != "" && cfg.PathStyle:
		s.uploadURL = strings.TrimRight(cfg.Endpoint, "/") + "/" + cfg.Bucket
	case cfg.Endpoint != "":
		s.uploadURL = strings.TrimRight(cfg.Endpoint, "/")
	default:
		s.uploadURL = fmt.Sprintf("https://%s.s3.%s.amazonaws.com", cfg.Bucket, cfg.Region)
	}
	return s, nil
}

func endpointPtr(s string) *string {
	if s == "" {
		return nil
	}
	return aws.String(s)
}

// Bucket is the configured bucket name.
func (s *Store) Bucket() string { return s.cfg.Bucket }

// ---------------------------------------------------------------------------
// Presigned POST
// ---------------------------------------------------------------------------

// PostSpec is a presigned-POST request. Every field is a policy condition, and
// the policy IS the security boundary — the caller decides all of them.
type PostSpec struct {
	// Key is pinned with `eq`, never `starts-with`. starts-with is the classic
	// mistake: it lets a client write anywhere under the prefix.
	Key string
	// ContentType is pinned with `eq`, so the stored object cannot later be
	// served as text/html.
	ContentType string
	// MinBytes/MaxBytes become the content-length-range condition, which object
	// storage enforces AT THE EDGE regardless of what the client declared.
	MinBytes int64
	MaxBytes int64
	// TTL bounds a leaked policy's usefulness.
	TTL time.Duration
	// Now is the signing time. Injected so tests are deterministic.
	Now time.Time
}

// PostGrant is a form action plus the fields to post with it.
type PostGrant struct {
	URL       string
	Fields    map[string]string
	ExpiresAt time.Time
}

// PresignPost issues a single-key upload grant.
//
// aws-sdk-go-v2 presigns PUT and GET but has no POST-policy signer, so this is
// SigV4 by hand — the same ~40 lines media proved, minus the image-specific
// caps. Handing the browser a POST policy rather than a PUT grant is what makes
// the size cap enforceable at the edge.
func (s *Store) PresignPost(_ context.Context, spec PostSpec) (PostGrant, error) {
	if spec.Key == "" {
		return PostGrant{}, errors.New("objstore: presign post: key is required")
	}
	if spec.MaxBytes <= 0 {
		return PostGrant{}, errors.New("objstore: presign post: max_bytes is required")
	}
	if spec.MinBytes < 0 {
		spec.MinBytes = 0
	}
	if spec.TTL <= 0 {
		spec.TTL = 10 * time.Minute
	}
	now := spec.Now
	if now.IsZero() {
		now = time.Now()
	}
	now = now.UTC()
	expires := now.Add(spec.TTL)

	amzDate := now.Format("20060102T150405Z")
	scope := strings.Join([]string{now.Format("20060102"), s.cfg.Region, "s3", "aws4_request"}, "/")
	credential := s.cfg.AccessKey + "/" + scope

	fields := map[string]string{
		"key":              spec.Key,
		"Content-Type":     spec.ContentType,
		"acl":              "private",
		"x-amz-algorithm":  "AWS4-HMAC-SHA256",
		"x-amz-credential": credential,
		"x-amz-date":       amzDate,
	}
	conditions := []any{
		map[string]string{"bucket": s.cfg.Bucket},
		map[string]string{"key": spec.Key},
		map[string]string{"acl": "private"},
		map[string]string{"Content-Type": spec.ContentType},
		map[string]string{"x-amz-algorithm": "AWS4-HMAC-SHA256"},
		map[string]string{"x-amz-credential": credential},
		map[string]string{"x-amz-date": amzDate},
		[]any{"content-length-range", spec.MinBytes, spec.MaxBytes},
	}
	if s.cfg.SSE != "" {
		fields["x-amz-server-side-encryption"] = s.cfg.SSE
		conditions = append(conditions,
			map[string]string{"x-amz-server-side-encryption": s.cfg.SSE})
	}

	raw, err := json.Marshal(map[string]any{
		"expiration": expires.Format("2006-01-02T15:04:05Z"),
		"conditions": conditions,
	})
	if err != nil {
		return PostGrant{}, fmt.Errorf("objstore: marshal policy: %w", err)
	}
	policy := base64.StdEncoding.EncodeToString(raw)

	signing := hmacSHA256(hmacSHA256(hmacSHA256(hmacSHA256(
		[]byte("AWS4"+s.cfg.SecretKey), now.Format("20060102")),
		s.cfg.Region), "s3"), "aws4_request")

	fields["policy"] = policy
	fields["x-amz-signature"] = hex.EncodeToString(hmacSHA256(signing, policy))

	return PostGrant{URL: s.uploadURL, Fields: fields, ExpiresAt: expires}, nil
}

func hmacSHA256(key []byte, data string) []byte {
	m := hmac.New(sha256.New, key)
	m.Write([]byte(data))
	return m.Sum(nil)
}

// ---------------------------------------------------------------------------
// Reads
// ---------------------------------------------------------------------------

// ObjectInfo is what Head reports.
type ObjectInfo struct {
	Size        int64
	ContentType string
	ETag        string
}

// Head returns an object's size and stored content type without reading it.
func (s *Store) Head(ctx context.Context, key string) (ObjectInfo, error) {
	out, err := s.client.HeadObject(ctx, &s3.HeadObjectInput{Bucket: &s.cfg.Bucket, Key: &key})
	if err != nil {
		if IsNotFound(err) {
			return ObjectInfo{}, ErrNotFound
		}
		return ObjectInfo{}, err
	}
	info := ObjectInfo{}
	if out.ContentLength != nil {
		info.Size = *out.ContentLength
	}
	info.ContentType = aws.ToString(out.ContentType)
	info.ETag = aws.ToString(out.ETag)
	return info, nil
}

// GetRange reads bytes [from, to] inclusive. Sniffing a 25 MB object must not
// pull 25 MB into API memory.
func (s *Store) GetRange(ctx context.Context, key string, from, to int64) ([]byte, error) {
	if to < from {
		return nil, errors.New("objstore: get range: to < from")
	}
	rng := fmt.Sprintf("bytes=%d-%d", from, to)
	out, err := s.client.GetObject(ctx, &s3.GetObjectInput{
		Bucket: &s.cfg.Bucket, Key: &key, Range: &rng,
	})
	if err != nil {
		if IsNotFound(err) {
			return nil, ErrNotFound
		}
		// A range entirely past the end is a 416, not a missing object.
		var api smithy.APIError
		if errors.As(err, &api) && api.ErrorCode() == "InvalidRange" {
			return nil, nil
		}
		return nil, err
	}
	defer out.Body.Close()
	return io.ReadAll(io.LimitReader(out.Body, to-from+1))
}

// GetStream opens the object for sequential reading. THIS is the import read
// path: the caller wraps it in a bufio.Reader and a csv.Reader and never
// materialises the file.
//
// The caller must Close the returned reader.
func (s *Store) GetStream(ctx context.Context, key string) (io.ReadCloser, error) {
	out, err := s.client.GetObject(ctx, &s3.GetObjectInput{Bucket: &s.cfg.Bucket, Key: &key})
	if err != nil {
		if IsNotFound(err) {
			return nil, ErrNotFound
		}
		return nil, err
	}
	return out.Body, nil
}

// ---------------------------------------------------------------------------
// Streaming write
// ---------------------------------------------------------------------------

// PartSize is one multipart part. S3's minimum for a non-final part is 5 MiB,
// and one buffer of that size is the entire steady-state cost of the write path.
const PartSize = 5 << 20

// MultipartWriter streams bytes into an object without ever holding more than
// one part in memory.
type MultipartWriter struct {
	ctx      context.Context
	store    *Store
	key      string
	uploadID string

	buf   bytes.Buffer
	parts []types.CompletedPart
	num   int32

	written int64
	once    sync.Once
	err     error
	closed  bool
}

// NewMultipartWriter starts a multipart upload. Close completes it; Abort
// cancels it. A writer that is neither closed nor aborted leaves an incomplete
// upload, which the bucket's lifecycle rule reclaims.
func (s *Store) NewMultipartWriter(ctx context.Context, key, contentType string) (*MultipartWriter, error) {
	in := &s3.CreateMultipartUploadInput{
		Bucket:      &s.cfg.Bucket,
		Key:         &key,
		ContentType: &contentType,
	}
	if s.cfg.SSE != "" {
		in.ServerSideEncryption = types.ServerSideEncryption(s.cfg.SSE)
	}
	out, err := s.client.CreateMultipartUpload(ctx, in)
	if err != nil {
		return nil, fmt.Errorf("objstore: create multipart upload: %w", err)
	}
	w := &MultipartWriter{ctx: ctx, store: s, key: key, uploadID: aws.ToString(out.UploadId)}
	w.buf.Grow(PartSize)
	return w, nil
}

// Write buffers and flushes whole parts. It never grows beyond one part plus the
// caller's write.
func (w *MultipartWriter) Write(p []byte) (int, error) {
	if w.err != nil {
		return 0, w.err
	}
	n, _ := w.buf.Write(p)
	w.written += int64(n)
	for w.buf.Len() >= PartSize {
		if err := w.flush(PartSize); err != nil {
			w.err = err
			return n, err
		}
	}
	return n, nil
}

// flush uploads exactly size bytes from the head of the buffer.
func (w *MultipartWriter) flush(size int) error {
	w.num++
	part := make([]byte, size)
	if _, err := io.ReadFull(&w.buf, part); err != nil {
		return err
	}
	num := w.num
	out, err := w.store.client.UploadPart(w.ctx, &s3.UploadPartInput{
		Bucket:     &w.store.cfg.Bucket,
		Key:        &w.key,
		UploadId:   &w.uploadID,
		PartNumber: &num,
		Body:       bytes.NewReader(part),
	})
	if err != nil {
		return fmt.Errorf("objstore: upload part %d: %w", num, err)
	}
	w.parts = append(w.parts, types.CompletedPart{ETag: out.ETag, PartNumber: &num})
	return nil
}

// Written is the number of bytes handed to Write so far. The exporter records
// it as file_bytes.
func (w *MultipartWriter) Written() int64 { return w.written }

// Close flushes the tail and completes the upload. A zero-byte object is
// written with a plain PutObject, because S3 rejects a multipart upload with no
// parts and an empty export (header-only, zero products) is a valid result.
func (w *MultipartWriter) Close() error {
	var err error
	w.once.Do(func() { err = w.finish() })
	return err
}

func (w *MultipartWriter) finish() error {
	w.closed = true
	if w.err != nil {
		w.abort()
		return w.err
	}
	if len(w.parts) == 0 {
		// Never split; one plain PUT is cheaper and handles the empty case.
		w.abort()
		return w.store.Put(w.ctx, w.key, "text/csv; charset=utf-8", w.buf.Bytes())
	}
	if w.buf.Len() > 0 {
		if err := w.flush(w.buf.Len()); err != nil {
			w.abort()
			return err
		}
	}
	_, err := w.store.client.CompleteMultipartUpload(w.ctx, &s3.CompleteMultipartUploadInput{
		Bucket:          &w.store.cfg.Bucket,
		Key:             &w.key,
		UploadId:        &w.uploadID,
		MultipartUpload: &types.CompletedMultipartUpload{Parts: w.parts},
	})
	if err != nil {
		w.abort()
		return fmt.Errorf("objstore: complete multipart upload: %w", err)
	}
	return nil
}

// Abort cancels the upload. Safe to call after Close.
func (w *MultipartWriter) Abort() {
	if w.closed {
		return
	}
	w.closed = true
	w.abort()
}

func (w *MultipartWriter) abort() {
	_, _ = w.store.client.AbortMultipartUpload(context.WithoutCancel(w.ctx),
		&s3.AbortMultipartUploadInput{
			Bucket: &w.store.cfg.Bucket, Key: &w.key, UploadId: &w.uploadID,
		})
}

// Put writes bytes with an explicit content type. Worker-side only.
func (s *Store) Put(ctx context.Context, key, contentType string, body []byte) error {
	in := &s3.PutObjectInput{
		Bucket:      &s.cfg.Bucket,
		Key:         &key,
		Body:        bytes.NewReader(body),
		ContentType: &contentType,
	}
	if s.cfg.SSE != "" {
		in.ServerSideEncryption = types.ServerSideEncryption(s.cfg.SSE)
	}
	_, err := s.client.PutObject(ctx, in)
	return err
}

// ---------------------------------------------------------------------------
// Signed GET
// ---------------------------------------------------------------------------

// SignedGetURL mints a time-boxed download URL.
//
// downloadAs, when non-empty, sets response-content-disposition to an
// attachment with that filename and pins response-content-type to
// text/csv; charset=utf-8, so a browser downloads rather than renders. The
// caller is responsible for having reduced the filename to a safe alphabet
// first — this function will not repair a hostile one.
//
// The signature covers the key, so a leaked URL cannot be edited into another
// org's object.
func (s *Store) SignedGetURL(ctx context.Context, key string, ttl time.Duration, downloadAs string) (string, error) {
	if ttl <= 0 {
		ttl = 15 * time.Minute
	}
	in := &s3.GetObjectInput{Bucket: &s.cfg.Bucket, Key: &key}
	if downloadAs != "" {
		in.ResponseContentDisposition = aws.String(
			`attachment; filename="` + downloadAs + `"`)
		in.ResponseContentType = aws.String("text/csv; charset=utf-8")
	}
	out, err := s.presign.PresignGetObject(ctx, in, s3.WithPresignExpires(ttl))
	if err != nil {
		return "", fmt.Errorf("objstore: presign get: %w", err)
	}
	return out.URL, nil
}

// ---------------------------------------------------------------------------
// Delete / admin
// ---------------------------------------------------------------------------

// Delete removes objects. S3 delete is idempotent, so replays are safe.
func (s *Store) Delete(ctx context.Context, keys ...string) error {
	for _, key := range keys {
		k := key
		_, err := s.client.DeleteObject(ctx, &s3.DeleteObjectInput{Bucket: &s.cfg.Bucket, Key: &k})
		if err != nil && !IsNotFound(err) {
			return fmt.Errorf("objstore: delete %s: %w", k, err)
		}
	}
	return nil
}

// List returns every key under a prefix. Test and operational helper.
func (s *Store) List(ctx context.Context, prefix string) ([]string, error) {
	var keys []string
	p := s3.NewListObjectsV2Paginator(s.client, &s3.ListObjectsV2Input{
		Bucket: &s.cfg.Bucket, Prefix: &prefix,
	})
	for p.HasMorePages() {
		page, err := p.NextPage(ctx)
		if err != nil {
			return nil, err
		}
		for _, obj := range page.Contents {
			keys = append(keys, aws.ToString(obj.Key))
		}
	}
	return keys, nil
}

// EnsureBucket creates the bucket when absent. Local development and tests only.
func (s *Store) EnsureBucket(ctx context.Context) error {
	if _, err := s.client.HeadBucket(ctx, &s3.HeadBucketInput{Bucket: &s.cfg.Bucket}); err == nil {
		return nil
	}
	_, err := s.client.CreateBucket(ctx, &s3.CreateBucketInput{Bucket: &s.cfg.Bucket})
	if err != nil {
		var exists *types.BucketAlreadyOwnedByYou
		if errors.As(err, &exists) {
			return nil
		}
	}
	return err
}

// IsNotFound reports whether err is a missing-key error from any S3-compatible
// store.
func IsNotFound(err error) bool {
	var nsk *types.NoSuchKey
	if errors.As(err, &nsk) {
		return true
	}
	var nf *types.NotFound
	if errors.As(err, &nf) {
		return true
	}
	var api smithy.APIError
	if errors.As(err, &api) {
		switch api.ErrorCode() {
		case "NoSuchKey", "NotFound", "404":
			return true
		}
	}
	return false
}

// PublicURLUnsigned is the plain object URL, used only by tests and by log
// messages. imports/ and exports/ are excluded from the CDN origin, so nothing
// in production ever serves these keys unsigned.
func (s *Store) PublicURLUnsigned(key string) string {
	return s.uploadURL + "/" + url.PathEscape(key)
}
