package blob

import (
	"bytes"
	"context"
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

// s3Store is the S3 / S3-compatible driver. MinIO is the real second
// implementation of the same protocol and is what the conformance suite runs
// against in CI.
//
// The type is unexported on purpose: Open is the only way to get one, and
// nothing outside this package may type-assert to a concrete driver.
type s3Store struct {
	cfg     Config
	client  *s3.Client
	presign *s3.PresignClient
	// uploadURL is the form action a browser POSTs the multipart body to, and
	// the origin ObjectURL is built from.
	uploadURL string
	cdnHost   string
}

var _ Store = (*s3Store)(nil)

func newS3Store(cfg Config) (Store, error) {
	if cfg.Bucket == "" {
		return nil, errors.New("blob: bucket is required")
	}
	if cfg.Region == "" {
		cfg.Region = "us-east-1"
	}
	if cfg.PresignTTL <= 0 {
		cfg.PresignTTL = defaultPresignTTL
	}
	cfg.CDNBaseURL = strings.TrimRight(cfg.CDNBaseURL, "/")

	client := s3.New(s3.Options{
		Region:       cfg.Region,
		Credentials:  awscreds.NewStaticCredentialsProvider(cfg.AccessKey, cfg.SecretKey, ""),
		UsePathStyle: cfg.PathStyle,
		BaseEndpoint: endpointPtr(cfg.Endpoint),
	})

	s := &s3Store{cfg: cfg, client: client, presign: s3.NewPresignClient(client)}

	switch {
	case cfg.Endpoint != "" && cfg.PathStyle:
		s.uploadURL = strings.TrimRight(cfg.Endpoint, "/") + "/" + cfg.Bucket
	case cfg.Endpoint != "":
		s.uploadURL = strings.TrimRight(cfg.Endpoint, "/")
	default:
		s.uploadURL = fmt.Sprintf("https://%s.s3.%s.amazonaws.com", cfg.Bucket, cfg.Region)
	}

	if cfg.CDNBaseURL != "" {
		u, err := url.Parse(cfg.CDNBaseURL)
		if err != nil {
			return nil, fmt.Errorf("blob: parse cdn base url: %w", err)
		}
		s.cdnHost = u.Hostname()
	}
	return s, nil
}

func endpointPtr(s string) *string {
	if s == "" {
		return nil
	}
	return aws.String(s)
}

// Capabilities reports what this driver can do. Every value here is asserted
// against observed behaviour by the conformance suite (STO-T11): a driver that
// claims ExactKeyPolicy must actually reject a mismatched key.
//
// SSE is a capability of the DEPLOYMENT, not of the protocol: MinIO ships
// without SSE-S3, so a store configured with an empty SSE reports false and the
// pipeline requires it only when S3_SSE asked for it.
func (s *s3Store) Capabilities() Caps {
	return Caps{
		PresignedPOST:  true,
		ExactKeyPolicy: true,
		ServerSideCopy: true,
		SSE:            s.cfg.SSE != "",
	}
}

func (s *s3Store) Bucket() string  { return s.cfg.Bucket }
func (s *s3Store) CDNHost() string { return s.cdnHost }

// ---------------------------------------------------------------------------
// Upload grant
// ---------------------------------------------------------------------------

func (s *s3Store) PresignUpload(_ context.Context, spec UploadSpec) (*Grant, error) {
	return signPostPolicy(signerConfig{
		Bucket:     s.cfg.Bucket,
		Region:     s.cfg.Region,
		AccessKey:  s.cfg.AccessKey,
		SecretKey:  s.cfg.SecretKey,
		SSE:        s.cfg.SSE,
		UploadURL:  s.uploadURL,
		PresignTTL: s.cfg.PresignTTL,
	}, spec)
}

// ---------------------------------------------------------------------------
// Reads
// ---------------------------------------------------------------------------

func (s *s3Store) Head(ctx context.Context, key string) (ObjectInfo, error) {
	out, err := s.client.HeadObject(ctx, &s3.HeadObjectInput{Bucket: &s.cfg.Bucket, Key: &key})
	if err != nil {
		if isS3NotFound(err) {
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
//
// A range entirely past the end is a 416, not a missing object, and answers
// (nil, nil): the caller decides what an empty head means.
func (s *s3Store) GetRange(ctx context.Context, key string, from, to int64) ([]byte, error) {
	if to < from {
		return nil, errors.New("blob: get range: to < from")
	}
	rng := fmt.Sprintf("bytes=%d-%d", from, to)
	out, err := s.client.GetObject(ctx, &s3.GetObjectInput{
		Bucket: &s.cfg.Bucket, Key: &key, Range: &rng,
	})
	if err != nil {
		if isS3NotFound(err) {
			return nil, ErrNotFound
		}
		var api smithy.APIError
		if errors.As(err, &api) && api.ErrorCode() == "InvalidRange" {
			return nil, nil
		}
		return nil, err
	}
	defer out.Body.Close()
	return io.ReadAll(io.LimitReader(out.Body, to-from+1))
}

// Get opens the object for sequential reading. THIS is the import read path:
// the caller wraps it in a bufio.Reader and a csv.Reader and never materialises
// the file. The caller must Close the returned reader.
func (s *s3Store) Get(ctx context.Context, key string) (io.ReadCloser, error) {
	out, err := s.client.GetObject(ctx, &s3.GetObjectInput{Bucket: &s.cfg.Bucket, Key: &key})
	if err != nil {
		if isS3NotFound(err) {
			return nil, ErrNotFound
		}
		return nil, err
	}
	return out.Body, nil
}

// ---------------------------------------------------------------------------
// Writes
// ---------------------------------------------------------------------------

func (s *s3Store) Put(ctx context.Context, key string, r io.Reader, opt PutOptions) error {
	if opt.ContentType == "" {
		return errors.New("blob: put: content type is required")
	}
	in := &s3.PutObjectInput{
		Bucket:      &s.cfg.Bucket,
		Key:         &key,
		Body:        r,
		ContentType: &opt.ContentType,
	}
	if s.cfg.SSE != "" {
		in.ServerSideEncryption = types.ServerSideEncryption(s.cfg.SSE)
	}
	_, err := s.client.PutObject(ctx, in)
	return err
}

// Copy is the promote step: pending -> img with a SERVER-SET Content-Type.
//
// MetadataDirective=REPLACE is unconditional and the whole point: the stored
// type becomes the sniffed type, never the one the client declared. A polyglot
// that lied at presign time cannot make the CDN serve it as text/html. An empty
// ContentType is an error rather than a fall back to COPY, because falling back
// would silently inherit the attacker-supplied type.
func (s *s3Store) Copy(ctx context.Context, src, dst string, opt CopyOptions) error {
	if opt.ContentType == "" {
		return errors.New("blob: copy: content type is required")
	}
	in := &s3.CopyObjectInput{
		Bucket:            &s.cfg.Bucket,
		Key:               &dst,
		CopySource:        aws.String(s.cfg.Bucket + "/" + src),
		ContentType:       &opt.ContentType,
		MetadataDirective: types.MetadataDirectiveReplace,
	}
	if s.cfg.SSE != "" {
		in.ServerSideEncryption = types.ServerSideEncryption(s.cfg.SSE)
	}
	if _, err := s.client.CopyObject(ctx, in); err != nil {
		return err
	}
	return nil
}

// ---------------------------------------------------------------------------
// Streaming write
// ---------------------------------------------------------------------------

// multipartWriter streams bytes into an object without ever holding more than
// one part in memory.
type multipartWriter struct {
	ctx         context.Context
	store       *s3Store
	key         string
	contentType string
	uploadID    string

	buf   bytes.Buffer
	parts []types.CompletedPart
	num   int32

	written int64
	once    sync.Once
	err     error
	closed  bool
}

var _ Writer = (*multipartWriter)(nil)

// NewWriter starts a multipart upload. Close completes it; Abort cancels it. A
// writer that is neither closed nor aborted leaves an incomplete upload, which
// the bucket's lifecycle rule reclaims.
func (s *s3Store) NewWriter(ctx context.Context, key string, opt PutOptions) (Writer, error) {
	if opt.ContentType == "" {
		return nil, errors.New("blob: new writer: content type is required")
	}
	in := &s3.CreateMultipartUploadInput{
		Bucket:      &s.cfg.Bucket,
		Key:         &key,
		ContentType: &opt.ContentType,
	}
	if s.cfg.SSE != "" {
		in.ServerSideEncryption = types.ServerSideEncryption(s.cfg.SSE)
	}
	out, err := s.client.CreateMultipartUpload(ctx, in)
	if err != nil {
		return nil, fmt.Errorf("blob: create multipart upload: %w", err)
	}
	w := &multipartWriter{
		ctx: ctx, store: s, key: key,
		contentType: opt.ContentType, uploadID: aws.ToString(out.UploadId),
	}
	w.buf.Grow(PartSize)
	return w, nil
}

// Write buffers and flushes whole parts. It never grows beyond one part plus
// the caller's write.
func (w *multipartWriter) Write(p []byte) (int, error) {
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
func (w *multipartWriter) flush(size int) error {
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
		return fmt.Errorf("blob: upload part %d: %w", num, err)
	}
	w.parts = append(w.parts, types.CompletedPart{ETag: out.ETag, PartNumber: &num})
	return nil
}

// Written is the number of bytes handed to Write so far. The exporter records
// it as file_bytes.
func (w *multipartWriter) Written() int64 { return w.written }

// Close flushes the tail and completes the upload. A zero-byte object is
// written with a plain PutObject, because S3 rejects a multipart upload with no
// parts and an empty export (header-only, zero products) is a valid result.
func (w *multipartWriter) Close() error {
	var err error
	w.once.Do(func() { err = w.finish() })
	return err
}

func (w *multipartWriter) finish() error {
	w.closed = true
	if w.err != nil {
		w.abort()
		return w.err
	}
	if len(w.parts) == 0 {
		// Never split; one plain PUT is cheaper and handles the empty case. The
		// content type is the writer's own, not a hardcoded one.
		w.abort()
		return w.store.Put(w.ctx, w.key, bytes.NewReader(w.buf.Bytes()),
			PutOptions{ContentType: w.contentType})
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
		return fmt.Errorf("blob: complete multipart upload: %w", err)
	}
	return nil
}

// Abort cancels the upload. Safe to call after Close.
func (w *multipartWriter) Abort() {
	if w.closed {
		return
	}
	w.closed = true
	w.abort()
}

func (w *multipartWriter) abort() {
	_, _ = w.store.client.AbortMultipartUpload(context.WithoutCancel(w.ctx),
		&s3.AbortMultipartUploadInput{
			Bucket: &w.store.cfg.Bucket, Key: &w.key, UploadId: &w.uploadID,
		})
}

// ---------------------------------------------------------------------------
// Signed GET
// ---------------------------------------------------------------------------

// SignedGetURL mints a time-boxed download URL.
//
// The signature covers the key, so a leaked URL cannot be edited into another
// organization's object. opt.Filename, when non-empty, sets
// response-content-disposition to an attachment; it is validated here rather
// than trusted from the caller.
func (s *s3Store) SignedGetURL(ctx context.Context, key string, ttl time.Duration, opt DownloadOptions) (string, error) {
	if ttl <= 0 {
		ttl = 15 * time.Minute
	}
	if err := ValidateFilename(opt.Filename); err != nil {
		return "", err
	}
	in := &s3.GetObjectInput{Bucket: &s.cfg.Bucket, Key: &key}
	if opt.Filename != "" {
		in.ResponseContentDisposition = aws.String(
			`attachment; filename="` + opt.Filename + `"`)
	}
	if opt.ContentType != "" {
		in.ResponseContentType = aws.String(opt.ContentType)
	}
	out, err := s.presign.PresignGetObject(ctx, in, s3.WithPresignExpires(ttl))
	if err != nil {
		return "", fmt.Errorf("blob: presign get: %w", err)
	}
	return out.URL, nil
}

// ---------------------------------------------------------------------------
// Delete / list / admin
// ---------------------------------------------------------------------------

// Delete removes objects. S3 delete is idempotent and a missing key is
// swallowed, so an outbox replay is safe.
func (s *s3Store) Delete(ctx context.Context, keys ...string) error {
	for _, key := range keys {
		k := key
		_, err := s.client.DeleteObject(ctx, &s3.DeleteObjectInput{Bucket: &s.cfg.Bucket, Key: &k})
		if err != nil && !isS3NotFound(err) {
			return fmt.Errorf("blob: delete %s: %w", k, err)
		}
	}
	return nil
}

// DeletePrefix removes every object under a prefix. The purge task uses it to
// drop an image's original and both variants without knowing which extension
// the worker chose. An empty prefix is a successful no-op.
func (s *s3Store) DeletePrefix(ctx context.Context, prefix string) error {
	p := s3.NewListObjectsV2Paginator(s.client, &s3.ListObjectsV2Input{
		Bucket: &s.cfg.Bucket, Prefix: &prefix,
	})
	for p.HasMorePages() {
		page, err := p.NextPage(ctx)
		if err != nil {
			return err
		}
		// One DeleteObject per key rather than a batched DeleteObjects. The
		// batch API requires a body checksum that S3-compatible stores
		// implement inconsistently, and an image directory holds three objects
		// — the batching saves nothing here and costs the portability that is
		// the entire point of this package.
		for _, obj := range page.Contents {
			if err := s.Delete(ctx, aws.ToString(obj.Key)); err != nil {
				return err
			}
		}
	}
	return nil
}

// List returns every key under a prefix. Test and operational helper.
func (s *s3Store) List(ctx context.Context, prefix string) ([]string, error) {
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

// EnsureBucket creates the bucket when absent. Local development and tests only
// — production buckets are provisioned with their block-public-access,
// lifecycle and CORS settings by infrastructure code, not by the API.
func (s *s3Store) EnsureBucket(ctx context.Context) error {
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

// ---------------------------------------------------------------------------
// URLs
// ---------------------------------------------------------------------------

// PublicURL is the CDN URL of a promoted key.
//
// These URLs are unauthenticated but unguessable (128-bit token). Product
// images are semi-public by nature — they end up on a landing page — so the
// design goal is "not enumerable", not "access-controlled".
func (s *s3Store) PublicURL(key string) string {
	if s.cfg.CDNBaseURL != "" {
		return s.cfg.CDNBaseURL + "/" + key
	}
	return s.uploadURL + "/" + key
}

// ObjectURL is the plain, unsigned object URL, used only by tests and by log
// messages. imports/ and exports/ are excluded from the CDN origin, so a
// CDN-based URL for a CSV key would point at nothing — which is why this is a
// separate method from PublicURL and not a special case inside it.
//
// It percent-escapes the key and PublicURL does not. That divergence is
// pre-existing and deliberately preserved by the objstore/media merge; see
// docs/design/storage-port-contract.md §6.
func (s *s3Store) ObjectURL(key string) string {
	return s.uploadURL + "/" + url.PathEscape(key)
}

// isS3NotFound reports whether err is a missing-key error from any
// S3-compatible store. Vendors disagree on which shape they return, so all
// three are matched.
func isS3NotFound(err error) bool {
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
