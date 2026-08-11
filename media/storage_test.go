package media

import (
	"encoding/base64"
	"encoding/json"
	"testing"
	"time"

	"github.com/google/uuid"
)

func testStorage(t *testing.T, sse string) *Storage {
	t.Helper()
	s, err := NewStorage(StorageConfig{
		Bucket: "product-images", Region: "eu-west-1",
		AccessKey: "AKIAEXAMPLE", SecretKey: "secretsecretsecretsecret",
		CDNBaseURL: "https://cdn.example.com", SSE: sse,
		PresignTTL: 5 * time.Minute,
	})
	if err != nil {
		t.Fatalf("NewStorage: %v", err)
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
func TestPresignPostPolicyPinsEverything(t *testing.T) {
	s := testStorage(t, "AES256")
	org := uuid.New()
	key := PendingKey(org, "Xq7fabc")
	now := time.Date(2026, 8, 11, 10, 0, 0, 0, time.UTC)

	post, err := s.PresignPost(key, "image/jpeg", now)
	if err != nil {
		t.Fatalf("PresignPost: %v", err)
	}

	for _, f := range []string{"key", "Content-Type", "acl", "policy",
		"x-amz-algorithm", "x-amz-credential", "x-amz-date", "x-amz-signature",
		"x-amz-server-side-encryption"} {
		if post.Fields[f] == "" {
			t.Errorf("field %q is missing from the presigned post", f)
		}
	}
	if post.Fields["key"] != key {
		t.Errorf("key field = %q, want %q", post.Fields["key"], key)
	}
	if post.Fields["acl"] != "private" {
		t.Errorf("acl = %q, want private", post.Fields["acl"])
	}
	if want := now.Add(5 * time.Minute); !post.ExpiresAt.Equal(want) {
		t.Errorf("expires at %s, want %s", post.ExpiresAt, want)
	}

	doc := decodePolicy(t, post.Fields["policy"])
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
		if lengthRange[1].(float64) != 1 || int64(lengthRange[2].(float64)) != MaxImageBytes {
			t.Fatalf("range = [%v %v], want [1 %d]; storage must reject >5MB at the edge",
				lengthRange[1], lengthRange[2], MaxImageBytes)
		}
	})
}

func TestPresignPostSignatureIsDeterministicAndKeyBound(t *testing.T) {
	s := testStorage(t, "")
	now := time.Date(2026, 8, 11, 10, 0, 0, 0, time.UTC)
	org := uuid.New()

	a, err := s.PresignPost(PendingKey(org, "aaaa"), "image/png", now)
	if err != nil {
		t.Fatalf("presign: %v", err)
	}
	again, err := s.PresignPost(PendingKey(org, "aaaa"), "image/png", now)
	if err != nil {
		t.Fatalf("presign: %v", err)
	}
	b, err := s.PresignPost(PendingKey(org, "bbbb"), "image/png", now)
	if err != nil {
		t.Fatalf("presign: %v", err)
	}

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

func TestPublicURLAndCDNHost(t *testing.T) {
	s := testStorage(t, "")
	org := uuid.MustParse("0f9c1a2b-3c4d-5e6f-7081-92a3b4c5d6e7")
	key := ImageKey(org, "Xq7f", "jpg")

	if got, want := s.PublicURL(key), "https://cdn.example.com/"+key; got != want {
		t.Fatalf("PublicURL = %q, want %q", got, want)
	}
	if got := s.CDNHost(); got != "cdn.example.com" {
		t.Fatalf("CDNHost = %q, want cdn.example.com", got)
	}
}

func TestNewStorageRequiresABucket(t *testing.T) {
	if _, err := NewStorage(StorageConfig{}); err == nil {
		t.Fatal("NewStorage accepted an empty bucket")
	}
}

func TestUploadURLShape(t *testing.T) {
	tests := []struct {
		name string
		cfg  StorageConfig
		want string
	}{
		{"aws virtual-hosted",
			StorageConfig{Bucket: "b", Region: "eu-west-1"},
			"https://b.s3.eu-west-1.amazonaws.com"},
		{"minio path-style",
			StorageConfig{Bucket: "b", Region: "us-east-1", Endpoint: "http://localhost:9000", PathStyle: true},
			"http://localhost:9000/b"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			s, err := NewStorage(tt.cfg)
			if err != nil {
				t.Fatalf("NewStorage: %v", err)
			}
			post, err := s.PresignPost("orgs/x/pending/y", "image/png", time.Now())
			if err != nil {
				t.Fatalf("presign: %v", err)
			}
			if post.URL != tt.want {
				t.Fatalf("upload url = %q, want %q", post.URL, tt.want)
			}
		})
	}
}
