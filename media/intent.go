package media

import (
	"context"
	"encoding/json"
	"errors"
	"time"

	"github.com/google/uuid"
	"github.com/redis/go-redis/v9"
)

// IntentTTL is deliberately longer than the presign policy's own five-minute
// expiration: the policy governs when the bytes may be written, the intent
// governs when the write may be registered. A slow upload that finishes at
// minute four still needs a moment to call register.
const IntentTTL = 15 * time.Minute

// Intent is the server's record that it issued exactly this key to exactly this
// caller. POST /media/images CONSUMES it, so a key can be registered once and
// only once — which is also what stops one upload being fanned out onto ten
// different products.
//
// Redis is availability-critical here but not integrity-critical: the key's
// structural org-prefix check in the handler holds without it, so a flushed
// Redis degrades to "uploads fail", never to "any key is registerable".
type Intent struct {
	OrgID        uuid.UUID `json:"org_id"`
	UserID       uuid.UUID `json:"user_id"`
	ContentType  string    `json:"content_type"`
	DeclaredSize int64     `json:"declared_size"`
	IssuedAt     time.Time `json:"issued_at"`
}

// Intents stores upload intents.
type Intents struct {
	rdb *redis.Client
	ttl time.Duration
}

// NewIntents builds the store. A nil client is tolerated so the API can boot
// without object storage configured; Issue then fails loudly rather than
// silently issuing unbindable grants.
func NewIntents(rdb *redis.Client) *Intents {
	return &Intents{rdb: rdb, ttl: IntentTTL}
}

// ErrNoIntent means the key was never issued, has expired, or has already been
// consumed. All three are indistinguishable on purpose.
var ErrNoIntent = errors.New("media: no upload intent for this key")

// key follows the foundation's namespacing rule <kind>:<feature>:<org>:<rest>.
func intentKey(org uuid.UUID, storageKey string) string {
	return "job:media:" + org.String() + ":upload:" + storageKey
}

// Issue records a single-use intent. SetNX means a replayed presign for the
// same key cannot overwrite an existing intent, though keys are random enough
// that a collision is theoretical.
func (i *Intents) Issue(ctx context.Context, storageKey string, in Intent) error {
	if i == nil || i.rdb == nil {
		return errors.New("media: no redis client for upload intents")
	}
	raw, err := json.Marshal(in)
	if err != nil {
		return err
	}
	ok, err := i.rdb.SetNX(ctx, intentKey(in.OrgID, storageKey), raw, i.ttl).Result()
	if err != nil {
		return err
	}
	if !ok {
		return errors.New("media: upload intent already exists")
	}
	return nil
}

// Consume atomically reads and deletes the intent. GETDEL is what makes it
// single-use without a lock.
func (i *Intents) Consume(ctx context.Context, org uuid.UUID, storageKey string) (Intent, error) {
	if i == nil || i.rdb == nil {
		return Intent{}, ErrNoIntent
	}
	raw, err := i.rdb.GetDel(ctx, intentKey(org, storageKey)).Bytes()
	if errors.Is(err, redis.Nil) {
		return Intent{}, ErrNoIntent
	}
	if err != nil {
		return Intent{}, err
	}
	var out Intent
	if err := json.Unmarshal(raw, &out); err != nil {
		return Intent{}, ErrNoIntent
	}
	return out, nil
}
