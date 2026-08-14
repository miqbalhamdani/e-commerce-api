package web

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"log/slog"
	"net/http"
	"strconv"
	"time"

	"github.com/redis/go-redis/v9"
)

// Limiter is a fixed-window counter backed by Redis: INCR + EXPIRE in one
// pipelined round trip. Redis is never the source of truth, so each limiter
// declares what happens when Redis is unreachable.
type Limiter struct {
	rdb *redis.Client
}

// NewLimiter builds a limiter over an existing client. A nil client disables
// limiting entirely (useful in unit tests).
func NewLimiter(rdb *redis.Client) *Limiter { return &Limiter{rdb: rdb} }

// Allow increments the fixed-window counter for key and reports whether the
// request is under limit, plus the seconds remaining in the window.
func (l *Limiter) Allow(ctx context.Context, key string, limit int, window time.Duration) (allowed bool, retryAfter int, err error) {
	if l == nil || l.rdb == nil {
		return true, 0, nil
	}
	windowSecs := int64(window.Seconds())
	if windowSecs <= 0 {
		windowSecs = 60
	}
	now := time.Now().Unix()
	bucket := now / windowSecs
	retryAfter = int((bucket+1)*windowSecs - now)

	fullKey := key + ":" + strconv.FormatInt(bucket, 10)

	pipe := l.rdb.Pipeline()
	incr := pipe.Incr(ctx, fullKey)
	pipe.Expire(ctx, fullKey, window)
	if _, err := pipe.Exec(ctx); err != nil {
		return false, retryAfter, err
	}
	return incr.Val() <= int64(limit), retryAfter, nil
}

// HashEmail is the only way an email may appear in a Redis key.
func HashEmail(email string) string {
	sum := sha256.Sum256([]byte(email))
	return hex.EncodeToString(sum[:])
}

// RateLimitUser applies the general per-user limit (100/min by default). It
// FAILS OPEN when Redis is unreachable: availability wins for the general path.
// Must be mounted after Authenticate.
func RateLimitUser(l *Limiter, limit int) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			ident, ok := Ident(r.Context())
			if !ok {
				next.ServeHTTP(w, r)
				return
			}
			// An impersonated request has no tenant user id, so every admin in
			// the world would otherwise share the uuid.Nil bucket. Key on the
			// impersonation instead — it is still one bucket per acting human.
			key := "rl:u:" + ident.UserID.String()
			if imp, impersonating := ImpersonationFrom(r.Context()); impersonating {
				key = "rl:pa:" + imp.AdminID.String()
			}
			allowed, retryAfter, err := l.Allow(r.Context(), key, limit, time.Minute)
			if err != nil {
				slog.WarnContext(r.Context(), "ratelimit: redis unavailable, failing open",
					"error", err, "scope", "user")
				next.ServeHTTP(w, r)
				return
			}
			if !allowed {
				ErrorFrom(w, r, RateLimited(retryAfter))
				return
			}
			next.ServeHTTP(w, r)
		})
	}
}

// RateLimitIP applies the auth-route limit (10/min by default) keyed on the
// client IP. It FAILS CLOSED when Redis is unreachable: brute-force protection
// wins on the credential path.
func RateLimitIP(l *Limiter, limit int) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			ip := ClientIP(r.Context())
			if ip == "" {
				ip = r.RemoteAddr
			}
			allowed, retryAfter, err := l.Allow(r.Context(), "rl:ip:"+ip, limit, time.Minute)
			if err != nil {
				slog.ErrorContext(r.Context(), "ratelimit: redis unavailable, failing closed",
					"error", err, "scope", "ip")
				ErrorFrom(w, r, RateLimited(60))
				return
			}
			if !allowed {
				ErrorFrom(w, r, RateLimited(retryAfter))
				return
			}
			next.ServeHTTP(w, r)
		})
	}
}

// AllowEmail enforces the 3-per-hour cap on verification and reset mails for a
// single address. Fails closed. Returns a ready-made 429 *APIError when tripped.
func (l *Limiter) AllowEmail(ctx context.Context, email string, limit int) error {
	allowed, retryAfter, err := l.Allow(ctx, "rl:email:"+HashEmail(email), limit, time.Hour)
	if err != nil {
		return RateLimited(3600)
	}
	if !allowed {
		return RateLimited(retryAfter)
	}
	return nil
}
