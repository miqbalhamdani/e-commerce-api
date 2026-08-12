package importer

import (
	"context"
	"encoding/json"
	"errors"
	"time"

	"github.com/google/uuid"
	"github.com/redis/go-redis/v9"
)

// Intent is the server's record that it issued exactly this key to exactly this
// caller. POST /imports CONSUMES it with GETDEL, so one uploaded file can seed
// exactly one job — a key cannot be replayed into ten concurrent imports.
//
// POST /imports/{id}/retry deliberately does NOT consume an intent: there is
// none left. Its authorization is the org-prefix check plus the import_jobs row
// proving we issued that key to that org in the first place.
type Intent struct {
	OrgID        uuid.UUID `json:"org_id"`
	UserID       uuid.UUID `json:"user_id"`
	ContentType  string    `json:"content_type"`
	DeclaredSize int64     `json:"size_bytes"`
	Filename     string    `json:"filename"`
	IssuedAt     time.Time `json:"issued_at"`
}

// Intents stores upload intents. Namespaced per the foundation rule
// <kind>:<feature>:<org_id>:<rest>.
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
var ErrNoIntent = errors.New("importer: no upload intent for this key")

func intentKey(org uuid.UUID, token string) string {
	return "job:csv:" + org.String() + ":upload:" + token
}

// Issue records a single-use intent.
func (i *Intents) Issue(ctx context.Context, token string, in Intent) error {
	if i == nil || i.rdb == nil {
		return errors.New("importer: no redis client for upload intents")
	}
	raw, err := json.Marshal(in)
	if err != nil {
		return err
	}
	ok, err := i.rdb.SetNX(ctx, intentKey(in.OrgID, token), raw, i.ttl).Result()
	if err != nil {
		return err
	}
	if !ok {
		return errors.New("importer: upload intent already exists")
	}
	return nil
}

// Peek reads the intent WITHOUT consuming it. Preview may be run many times on
// the same file while the user fiddles with the column mapping, so it must not
// burn the single use that POST /imports needs.
func (i *Intents) Peek(ctx context.Context, org uuid.UUID, token string) (Intent, error) {
	if i == nil || i.rdb == nil {
		return Intent{}, ErrNoIntent
	}
	return decodeIntent(i.rdb.Get(ctx, intentKey(org, token)).Bytes())
}

// Consume atomically reads and deletes the intent. GETDEL is what makes it
// single-use without a lock.
func (i *Intents) Consume(ctx context.Context, org uuid.UUID, token string) (Intent, error) {
	if i == nil || i.rdb == nil {
		return Intent{}, ErrNoIntent
	}
	return decodeIntent(i.rdb.GetDel(ctx, intentKey(org, token)).Bytes())
}

func decodeIntent(raw []byte, err error) (Intent, error) {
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
