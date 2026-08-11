package media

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
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	awscreds "github.com/aws/aws-sdk-go-v2/credentials"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/aws-sdk-go-v2/service/s3/types"
	"github.com/aws/smithy-go"
)

// StorageConfig configures the object-storage wrapper. Local development and
// the integration suite point it at MinIO with the same bucket name, prefixes
// and CORS; presigned POST is protocol-compatible.
type StorageConfig struct {
	Bucket    string
	Region    string
	Endpoint  string // empty = real AWS S3
	AccessKey string
	SecretKey string
	// PathStyle addresses the bucket as {endpoint}/{bucket}/{key}. Required by
	// MinIO unless DNS is configured for virtual-host style.
	PathStyle bool
	// CDNBaseURL is the public origin for promoted objects, e.g.
	// https://cdn.example.com. The pending prefix is deliberately NOT reachable
	// through it.
	CDNBaseURL string
	// SSE is the server-side-encryption algorithm pinned into the presign
	// policy and set on promoted objects. Empty disables it (MinIO in tests).
	SSE string
	// PresignTTL bounds a leaked policy's usefulness. Five minutes covers a
	// 5 MB upload on a slow connection with margin.
	PresignTTL time.Duration
}

// Storage is a concrete wrapper over the S3 API — not an interface. Tests run
// against MinIO, which is the real second implementation and needs no
// abstraction.
type Storage struct {
	cfg    StorageConfig
	client *s3.Client
	// uploadURL is the form action a browser POSTs the multipart body to.
	uploadURL string
	cdnHost   string
}

// NewStorage builds the client. It never dials.
func NewStorage(cfg StorageConfig) (*Storage, error) {
	if cfg.Bucket == "" {
		return nil, errors.New("media: storage bucket is required")
	}
	if cfg.Region == "" {
		cfg.Region = "us-east-1"
	}
	if cfg.PresignTTL <= 0 {
		cfg.PresignTTL = 5 * time.Minute
	}
	cfg.CDNBaseURL = strings.TrimRight(cfg.CDNBaseURL, "/")

	opts := []func(*s3.Options){}
	client := s3.New(s3.Options{
		Region:       cfg.Region,
		Credentials:  awscreds.NewStaticCredentialsProvider(cfg.AccessKey, cfg.SecretKey, ""),
		UsePathStyle: cfg.PathStyle,
		BaseEndpoint: endpointPtr(cfg.Endpoint),
	}, opts...)

	s := &Storage{cfg: cfg, client: client}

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
			return nil, fmt.Errorf("media: parse cdn base url: %w", err)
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

// CDNHost is what the categories feature needs for its image_url allowlist. It
// is empty when no CDN is configured, which the categories validator reads as
// "any absolute https host".
func (s *Storage) CDNHost() string { return s.cdnHost }

// PublicURL is the CDN URL of a promoted key.
//
// These URLs are unauthenticated but unguessable (128-bit token). Product
// images are semi-public by nature — they end up on a landing page — so the
// design goal is "not enumerable", not "access-controlled". Nobody should later
// assume otherwise.
func (s *Storage) PublicURL(key string) string {
	if s.cfg.CDNBaseURL != "" {
		return s.cfg.CDNBaseURL + "/" + key
	}
	return s.uploadURL + "/" + key
}

// ---------------------------------------------------------------------------
// Presigned POST
//
// The policy IS the security boundary, so it pins all of:
//
//	key                          exact, server-generated, eq (never starts-with)
//	content-length-range         [1, 5 MiB] — storage rejects oversize AT THE EDGE
//	Content-Type                 eq the declared accepted type
//	acl                          private
//	x-amz-server-side-encryption when configured
//	expiration                   5 minutes
//
// `starts-with` on key is the classic mistake: it lets a client write anywhere
// under the prefix, including over another product's image. One policy, one
// exact key.
//
// aws-sdk-go-v2 presigns PUT and GET but has no POST-policy signer, so this is
// SigV4 by hand. It is ~40 lines and avoids handing the browser a PUT grant.
// ---------------------------------------------------------------------------

// PresignedPost is a form action plus the fields to post with it.
type PresignedPost struct {
	URL       string
	Fields    map[string]string
	ExpiresAt time.Time
}

// PresignPost issues a single-key upload grant.
func (s *Storage) PresignPost(key, contentType string, now time.Time) (*PresignedPost, error) {
	now = now.UTC()
	expires := now.Add(s.cfg.PresignTTL)

	amzDate := now.Format("20060102T150405Z")
	scope := strings.Join([]string{now.Format("20060102"), s.cfg.Region, "s3", "aws4_request"}, "/")
	credential := s.cfg.AccessKey + "/" + scope

	fields := map[string]string{
		"key":              key,
		"Content-Type":     contentType,
		"acl":              "private",
		"x-amz-algorithm":  "AWS4-HMAC-SHA256",
		"x-amz-credential": credential,
		"x-amz-date":       amzDate,
	}
	if s.cfg.SSE != "" {
		fields["x-amz-server-side-encryption"] = s.cfg.SSE
	}

	conditions := []any{
		map[string]string{"bucket": s.cfg.Bucket},
		map[string]string{"key": key},
		map[string]string{"acl": "private"},
		map[string]string{"Content-Type": contentType},
		map[string]string{"x-amz-algorithm": "AWS4-HMAC-SHA256"},
		map[string]string{"x-amz-credential": credential},
		map[string]string{"x-amz-date": amzDate},
		[]any{"content-length-range", 1, MaxImageBytes},
	}
	if s.cfg.SSE != "" {
		conditions = append(conditions,
			map[string]string{"x-amz-server-side-encryption": s.cfg.SSE})
	}

	raw, err := json.Marshal(map[string]any{
		"expiration": expires.Format("2006-01-02T15:04:05Z"),
		"conditions": conditions,
	})
	if err != nil {
		return nil, fmt.Errorf("media: marshal policy: %w", err)
	}
	policy := base64.StdEncoding.EncodeToString(raw)

	signing := hmacSHA256(hmacSHA256(hmacSHA256(hmacSHA256(
		[]byte("AWS4"+s.cfg.SecretKey), now.Format("20060102")),
		s.cfg.Region), "s3"), "aws4_request")

	fields["policy"] = policy
	fields["x-amz-signature"] = hex.EncodeToString(hmacSHA256(signing, policy))

	return &PresignedPost{URL: s.uploadURL, Fields: fields, ExpiresAt: expires}, nil
}

func hmacSHA256(key []byte, data string) []byte {
	m := hmac.New(sha256.New, key)
	m.Write([]byte(data))
	return m.Sum(nil)
}

// ---------------------------------------------------------------------------
// Object operations
// ---------------------------------------------------------------------------

// ErrNotFound is returned when an object does not exist.
var ErrNotFound = errors.New("media: object not found")

// Head returns an object's size and stored content type.
func (s *Storage) Head(ctx context.Context, key string) (size int64, contentType string, err error) {
	out, err := s.client.HeadObject(ctx, &s3.HeadObjectInput{
		Bucket: &s.cfg.Bucket, Key: &key,
	})
	if err != nil {
		if isNotFound(err) {
			return 0, "", ErrNotFound
		}
		return 0, "", err
	}
	if out.ContentLength != nil {
		size = *out.ContentLength
	}
	if out.ContentType != nil {
		contentType = *out.ContentType
	}
	return size, contentType, nil
}

// GetRange reads the first n bytes. Sniffing a 5 MB object must not pull 5 MB
// into API memory.
func (s *Storage) GetRange(ctx context.Context, key string, n int64) ([]byte, error) {
	rng := fmt.Sprintf("bytes=0-%d", n-1)
	out, err := s.client.GetObject(ctx, &s3.GetObjectInput{
		Bucket: &s.cfg.Bucket, Key: &key, Range: &rng,
	})
	if err != nil {
		if isNotFound(err) {
			return nil, ErrNotFound
		}
		return nil, err
	}
	defer out.Body.Close()
	return io.ReadAll(io.LimitReader(out.Body, n))
}

// Get reads a whole object, bounded by MaxImageBytes.
func (s *Storage) Get(ctx context.Context, key string) ([]byte, error) {
	out, err := s.client.GetObject(ctx, &s3.GetObjectInput{Bucket: &s.cfg.Bucket, Key: &key})
	if err != nil {
		if isNotFound(err) {
			return nil, ErrNotFound
		}
		return nil, err
	}
	defer out.Body.Close()
	return io.ReadAll(io.LimitReader(out.Body, MaxImageBytes+1))
}

// Promote copies pending -> img with a SERVER-SET Content-Type.
//
// MetadataDirective=REPLACE is the point: the stored type becomes the sniffed
// type, never the one the client declared. A polyglot that lied at presign time
// cannot make the CDN serve it as text/html.
func (s *Storage) Promote(ctx context.Context, src, dst, contentType string) error {
	in := &s3.CopyObjectInput{
		Bucket:            &s.cfg.Bucket,
		Key:               &dst,
		CopySource:        aws.String(s.cfg.Bucket + "/" + src),
		ContentType:       &contentType,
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

// Put writes bytes with an explicit content type. Worker-side only.
func (s *Storage) Put(ctx context.Context, key, contentType string, body []byte) error {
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

// Delete removes one object. S3 delete is idempotent, so replays are safe.
func (s *Storage) Delete(ctx context.Context, key string) error {
	_, err := s.client.DeleteObject(ctx, &s3.DeleteObjectInput{Bucket: &s.cfg.Bucket, Key: &key})
	if err != nil && isNotFound(err) {
		return nil
	}
	return err
}

// DeletePrefix removes every object under a prefix. The purge task uses it to
// drop an image's original and both variants without knowing which extension
// the worker chose.
func (s *Storage) DeletePrefix(ctx context.Context, prefix string) error {
	p := s3.NewListObjectsV2Paginator(s.client, &s3.ListObjectsV2Input{
		Bucket: &s.cfg.Bucket, Prefix: &prefix,
	})
	for p.HasMorePages() {
		page, err := p.NextPage(ctx)
		if err != nil {
			return err
		}
		// One DeleteObject per key rather than a batched DeleteObjects. The batch
		// API requires a body checksum that S3-compatible stores implement
		// inconsistently, and an image directory holds three objects — the
		// batching saves nothing here and costs portability.
		for _, obj := range page.Contents {
			if err := s.Delete(ctx, aws.ToString(obj.Key)); err != nil {
				return fmt.Errorf("media: delete %s: %w", aws.ToString(obj.Key), err)
			}
		}
	}
	return nil
}

// List returns every key under a prefix. Test and operational helper.
func (s *Storage) List(ctx context.Context, prefix string) ([]string, error) {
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
func (s *Storage) EnsureBucket(ctx context.Context) error {
	_, err := s.client.HeadBucket(ctx, &s3.HeadBucketInput{Bucket: &s.cfg.Bucket})
	if err == nil {
		return nil
	}
	_, err = s.client.CreateBucket(ctx, &s3.CreateBucketInput{Bucket: &s.cfg.Bucket})
	if err != nil {
		var exists *types.BucketAlreadyOwnedByYou
		if errors.As(err, &exists) {
			return nil
		}
	}
	return err
}

func isNotFound(err error) bool {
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
