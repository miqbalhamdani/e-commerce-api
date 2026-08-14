package blob_test

import (
	"context"
	"fmt"
	"sync/atomic"
	"testing"
	"time"

	"github.com/escape/e-commerce-api/internal/blob"
	"github.com/escape/e-commerce-api/internal/blob/blobtest"
	"github.com/escape/e-commerce-api/internal/testutil"
)

// STO-T21 — the conformance suite is green against the s3 driver BEFORE any
// second driver exists, so the contract is pinned by a passing test rather than
// by intent. It runs against MinIO in CI, unconditionally.
func TestS3DriverConformance(t *testing.T) {
	blobtest.Run(t, func(t *testing.T) blobtest.Fixture {
		return blobtest.Fixture{Store: minioStore(t), Prefix: scratchPrefix()}
	})
}

var prefixSeq int64

func scratchPrefix() string {
	return fmt.Sprintf("conform-%04d/", atomic.AddInt64(&prefixSeq, 1))
}

// minioStore builds the s3 driver against the shared MinIO container, with the
// same configuration the integration harness uses: path style, no SSE (MinIO
// ships without SSE-S3), CDN base pointed at the bucket origin.
func minioStore(t *testing.T) blob.Store {
	t.Helper()
	m := testutil.NewMinIO(t)
	s, err := blob.OpenValidated(blob.Config{
		Bucket: m.Bucket, Region: m.Region,
		Endpoint: m.Endpoint, PathStyle: true,
		AccessKey: m.AccessKey, SecretKey: m.SecretKey,
		CDNBaseURL: m.Endpoint + "/" + m.Bucket,
		SSE:        "",
		PresignTTL: 5 * time.Minute,
	})
	if err != nil {
		t.Fatalf("blob.OpenValidated: %v", err)
	}
	if err := s.EnsureBucket(context.Background()); err != nil {
		t.Fatalf("EnsureBucket: %v", err)
	}
	return s
}

// STO-T30 / STO-T31 — the OSS live smoke. There is no oss driver: the spike
// recorded in docs/design/storage-port-contract.md §8 (see also ADR 0040) has
// not been run against a real bucket, and shipping a driver nobody has
// exercised is worse than
// shipping none — STORAGE_DRIVER=oss would be selected by someone who believed
// it worked.
//
// This test exists so the gate is VISIBLE rather than absent. It skips loudly
// when credentials are missing, and when they are present it fails, naming what
// has to be built. A skip that everyone has learned to ignore is a silent pass,
// which is precisely what this tier is meant to prevent.
func TestOSSLiveSmoke(t *testing.T) {
	blobtest.SkipUnlessEnv(t, "oss",
		"OSS_BUCKET", "OSS_ENDPOINT", "OSS_REGION",
		"OSS_ACCESS_KEY_ID", "OSS_SECRET_ACCESS_KEY")

	t.Fatal("OSS credentials are present but no oss driver exists. " +
		"Run the six-step spike in docs/design/storage-port-contract.md §8 " +
		"against this bucket first — in particular step 3, where an " +
		"oversize upload that SUCCEEDS is a hard fail — then write oss.go " +
		"against blobtest.Run and re-enable this test.")
}
