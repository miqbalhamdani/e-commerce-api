package blob

import (
	"fmt"
	"strings"
	"time"
)

// defaultPresignTTL is the fallback when neither the spec nor the config names
// one. Five minutes covers a 5 MB upload on a slow connection with margin.
const defaultPresignTTL = 5 * time.Minute

// Config is the whole configuration of the port. Field order matches
// internal/config.StorageConfig so the binaries can convert between them.
type Config struct {
	// Driver selects the implementation. "" is treated as DriverS3.
	Driver string

	Bucket    string
	Region    string
	Endpoint  string // empty = real AWS S3
	AccessKey string
	SecretKey string
	// PathStyle addresses the bucket as {endpoint}/{bucket}/{key}. MinIO needs
	// it unless DNS is configured for virtual-host style.
	PathStyle bool

	// CDNBaseURL is the public origin for promoted objects. The pending prefix
	// is deliberately NOT reachable through it.
	CDNBaseURL string
	// SSE is the server-side-encryption algorithm pinned into upload policies
	// and set on every write. Empty disables it (MinIO in tests).
	SSE string
	// PresignTTL is the default upload-grant lifetime.
	PresignTTL time.Duration
}

// The driver names STORAGE_DRIVER accepts.
const (
	DriverS3 = "s3"
)

// DriverNames is every driver this build can open, in the order the startup
// error lists them.
//
// `oss` is deliberately absent: no OSS driver has been written or exercised
// against a real bucket, so selecting it must fail loudly at startup rather
// than boot something nobody has run. See docs/adr/0040-storage-behind-a-blob-port-with-capabilities.md
// and docs/design/storage-port-contract.md §8.
func DriverNames() []string { return []string{DriverS3} }

// Open builds the selected driver. It never dials.
func Open(cfg Config) (Store, error) {
	name := cfg.Driver
	if name == "" {
		name = DriverS3
	}
	switch name {
	case DriverS3:
		return newS3Store(cfg)
	default:
		return nil, fmt.Errorf(
			"blob: unknown STORAGE_DRIVER %q: valid drivers are %s",
			cfg.Driver, strings.Join(DriverNames(), ", "))
	}
}

// OpenValidated is Open plus a capability check against PipelineRequirements.
// cmd/api and cmd/worker call THIS one.
//
// A driver that cannot pin one exact key in its upload policy is refused here,
// loudly, at startup. It is never downgraded to a `starts-with` prefix: that
// would turn a single leaked grant into write access over the organization's
// whole image prefix. The same holds for a driver missing server-side copy, and
// for a driver without SSE when the deployment asked for encryption.
func OpenValidated(cfg Config) (Store, error) {
	s, err := Open(cfg)
	if err != nil {
		return nil, err
	}
	return validated(s, cfg)
}

// validated is the half of OpenValidated that has no driver construction in it,
// so a test can hold a fabricated Caps against the real requirement check.
func validated(s Store, cfg Config) (Store, error) {
	name := cfg.Driver
	if name == "" {
		name = DriverS3
	}
	if err := s.Capabilities().Satisfies(PipelineRequirements(cfg)); err != nil {
		return nil, fmt.Errorf("blob: driver %q cannot run this pipeline: %w", name, err)
	}
	return s, nil
}
