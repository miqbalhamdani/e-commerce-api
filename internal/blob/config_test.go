package blob

import (
	"context"
	"strings"
	"testing"
)

// capsOnly is a Store that answers Capabilities and nothing else. Any other
// method panics on the nil embedded interface, which is the point: this is not
// an implementation, it is a capability claim. A usable in-memory fake would let
// the policy tests pass vacuously.
type capsOnly struct {
	Store
	caps Caps
}

func (c capsOnly) Capabilities() Caps { return c.caps }

// STO-T13 — an unknown STORAGE_DRIVER fails at startup naming the valid drivers.
func TestUnknownDriverFailsNamingTheValidOnes(t *testing.T) {
	_, err := Open(Config{Driver: "oss", Bucket: "b"})
	if err == nil {
		t.Fatal("an unwritten driver was accepted")
	}
	if !strings.Contains(err.Error(), `"oss"`) || !strings.Contains(err.Error(), "s3") {
		t.Fatalf("error %q names neither the bad value nor the valid drivers", err)
	}
}

func TestEmptyDriverMeansS3AndBucketIsRequired(t *testing.T) {
	if _, err := Open(Config{Bucket: "b"}); err != nil {
		t.Fatalf("empty driver was not treated as s3: %v", err)
	}
	if _, err := Open(Config{}); err == nil {
		t.Fatal("an empty bucket was accepted")
	}
}

// STO-T12 — startup refuses to boot when the driver lacks a required
// capability, rather than silently degrading. ExactKeyPolicy has no downgrade
// path at all: a `starts-with` prefix is not an acceptable substitute.
func TestOpenValidatedRefusesAMissingCapability(t *testing.T) {
	full := Caps{PresignedPOST: true, ExactKeyPolicy: true, ServerSideCopy: true, SSE: true}

	tests := []struct {
		name string
		caps Caps
		cfg  Config
		want string
	}{
		{"no exact key policy",
			Caps{PresignedPOST: true, ServerSideCopy: true}, Config{Bucket: "b"}, "ExactKeyPolicy"},
		{"no server side copy",
			Caps{PresignedPOST: true, ExactKeyPolicy: true}, Config{Bucket: "b"}, "ServerSideCopy"},
		{"no presigned post",
			Caps{ExactKeyPolicy: true, ServerSideCopy: true}, Config{Bucket: "b"}, "PresignedPOST"},
		{"sse asked for but unavailable",
			Caps{PresignedPOST: true, ExactKeyPolicy: true, ServerSideCopy: true},
			Config{Bucket: "b", SSE: "AES256"}, "SSE"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, err := validated(capsOnly{caps: tt.caps}, tt.cfg)
			if err == nil {
				t.Fatal("a driver missing a required capability booted")
			}
			if !strings.Contains(err.Error(), tt.want) {
				t.Fatalf("error %q does not name %s", err, tt.want)
			}
		})
	}

	// Every missing capability is named, not just the first: one failed boot
	// should tell an operator the whole story.
	_, err := validated(capsOnly{}, Config{Bucket: "b", SSE: "AES256"})
	if err == nil {
		t.Fatal("a driver with no capabilities booted")
	}
	for _, want := range []string{"PresignedPOST", "ExactKeyPolicy", "ServerSideCopy", "SSE"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("error %q does not name %s", err, want)
		}
	}

	if _, err := validated(capsOnly{caps: full}, Config{Bucket: "b", SSE: "AES256"}); err != nil {
		t.Fatalf("a fully capable driver was refused: %v", err)
	}
}

// SSE is required only when the deployment asked for it — MinIO ships without
// SSE-S3 and the test suites must still boot.
func TestPipelineRequirementsSSEFollowsConfig(t *testing.T) {
	if PipelineRequirements(Config{}).SSE {
		t.Error("SSE required although S3_SSE is empty")
	}
	if !PipelineRequirements(Config{SSE: "AES256"}).SSE {
		t.Error("SSE not required although S3_SSE is set")
	}
	r := PipelineRequirements(Config{})
	if !r.PresignedPOST || !r.ExactKeyPolicy || !r.ServerSideCopy {
		t.Errorf("requirements = %+v; the three structural ones are unconditional", r)
	}
}

// Copy with no content type must be an error, never a fall back to inheriting
// the source's type: the source's type is the attacker-declared one.
func TestCopyAndPutRequireAContentType(t *testing.T) {
	s, err := Open(Config{Bucket: "b"})
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	ctx := context.Background()
	if err := s.Copy(ctx, "a", "b", CopyOptions{}); err == nil {
		t.Error("Copy accepted an empty content type")
	}
	if err := s.Put(ctx, "a", strings.NewReader(""), PutOptions{}); err == nil {
		t.Error("Put accepted an empty content type")
	}
	if _, err := s.NewWriter(ctx, "a", PutOptions{}); err == nil {
		t.Error("NewWriter accepted an empty content type")
	}
}
