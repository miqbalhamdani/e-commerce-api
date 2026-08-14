package platform

import (
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"time"

	"github.com/pquerna/otp"
	"github.com/pquerna/otp/totp"
	"github.com/redis/go-redis/v9"

	"github.com/escape/e-commerce-api/web"
)

// ---------------------------------------------------------------------------
// TOTP secret at rest — AES-256-GCM under PLATFORM_TOTP_KEY
//
// The plaintext secret exists only inside a verify call and inside the single
// response that hands the operator the otpauth:// URI. It is never logged, never
// returned twice, and never an audit field.
// ---------------------------------------------------------------------------

// sealSecret encrypts a base32 TOTP secret. The 12-byte nonce is prefixed.
func sealSecret(key []byte, secret string) ([]byte, error) {
	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, fmt.Errorf("platform: totp key: %w", err)
	}
	gcm, err := cipher.NewGCM(block)
	if err != nil {
		return nil, fmt.Errorf("platform: totp gcm: %w", err)
	}
	nonce := make([]byte, gcm.NonceSize())
	if _, err := rand.Read(nonce); err != nil {
		return nil, fmt.Errorf("platform: totp nonce: %w", err)
	}
	return gcm.Seal(nonce, nonce, []byte(secret), nil), nil
}

// openSecret decrypts what sealSecret produced.
func openSecret(key, sealed []byte) (string, error) {
	block, err := aes.NewCipher(key)
	if err != nil {
		return "", fmt.Errorf("platform: totp key: %w", err)
	}
	gcm, err := cipher.NewGCM(block)
	if err != nil {
		return "", fmt.Errorf("platform: totp gcm: %w", err)
	}
	if len(sealed) < gcm.NonceSize() {
		return "", errors.New("platform: totp secret is truncated")
	}
	out, err := gcm.Open(nil, sealed[:gcm.NonceSize()], sealed[gcm.NonceSize():], nil)
	if err != nil {
		return "", fmt.Errorf("platform: totp open: %w", err)
	}
	return string(out), nil
}

// ---------------------------------------------------------------------------
// TOTP verification
// ---------------------------------------------------------------------------

const totpPeriod = 30

var totpOpts = totp.ValidateOpts{
	Period:    totpPeriod,
	Skew:      0, // the skew is walked explicitly below so the STEP is known
	Digits:    otp.DigitsSix,
	Algorithm: otp.AlgorithmSHA1,
}

// verifyTOTP checks code against secret and returns the 30-second step it
// matched. The step is what makes replay detectable: the caller records it and
// refuses anything less than or equal to it next time.
//
// ±1 step of clock skew is accepted and no more. The steps are walked
// explicitly rather than passing Skew to the library because the library reports
// only "valid", and a replay defence needs to know WHICH code was used.
func verifyTOTP(secret, code string, now time.Time) (int64, bool) {
	current := now.Unix() / totpPeriod
	for _, delta := range []int64{0, -1, 1} {
		step := current + delta
		at := time.Unix(step*totpPeriod, 0)
		ok, err := totp.ValidateCustom(code, secret, at, totpOpts)
		if err == nil && ok {
			return step, true
		}
	}
	return 0, false
}

// newTOTPSecret generates a secret and its otpauth:// URI. The URI is returned
// exactly once, at creation or reissue.
func newTOTPSecret(issuer, account string) (secret, uri string, err error) {
	key, err := totp.Generate(totp.GenerateOpts{
		Issuer:      issuer,
		AccountName: account,
		Period:      totpPeriod,
		Digits:      otp.DigitsSix,
		Algorithm:   otp.AlgorithmSHA1,
	})
	if err != nil {
		return "", "", fmt.Errorf("platform: generate totp: %w", err)
	}
	return key.Secret(), key.URL(), nil
}

// ---------------------------------------------------------------------------
// The login challenge
//
// Step 1 (password) NEVER issues a session and never returns an admin object.
// Its 200 body is byte-identical for a good password, a bad one, an unknown
// email and a disabled admin: password_ok lives only in this Redis record, so
// step 1 cannot be used as a password oracle (PLAT-T02).
// ---------------------------------------------------------------------------

const (
	challengeTTL      = 5 * time.Minute
	maxTOTPAttempts   = 5
	challengeKeyspace = "plat:totp:"
)

type challenge struct {
	AdminID    string `json:"admin_id"` // "" when the email was unknown
	PasswordOK bool   `json:"password_ok"`
}

func challengeKey(raw string) string { return challengeKeyspace + web.HashToken(raw) }

// newChallenge mints 32 random bytes and stores the record under its hash.
func newChallenge(ctx context.Context, rdb *redis.Client, c challenge) (string, error) {
	raw, err := web.NewOpaqueToken()
	if err != nil {
		return "", err
	}
	if rdb == nil {
		return raw, nil
	}
	body, err := json.Marshal(c)
	if err != nil {
		return "", err
	}
	key := challengeKey(raw)
	pipe := rdb.Pipeline()
	pipe.HSet(ctx, key, "c", string(body), "attempts", 0)
	pipe.Expire(ctx, key, challengeTTL)
	if _, err := pipe.Exec(ctx); err != nil {
		return "", fmt.Errorf("platform: store challenge: %w", err)
	}
	return raw, nil
}

var errChallengeGone = errors.New("platform: challenge expired or consumed")

// takeAttempt burns one of the five attempts on a challenge and returns the
// record. The fifth failure deletes the challenge, so brute force costs a fresh
// password round trip each time and fails CLOSED when Redis is unreachable.
func takeAttempt(ctx context.Context, rdb *redis.Client, raw string) (challenge, error) {
	if rdb == nil {
		return challenge{}, errChallengeGone
	}
	key := challengeKey(raw)
	body, err := rdb.HGet(ctx, key, "c").Result()
	if err != nil {
		return challenge{}, errChallengeGone
	}
	n, err := rdb.HIncrBy(ctx, key, "attempts", 1).Result()
	if err != nil {
		return challenge{}, errChallengeGone
	}
	if n >= maxTOTPAttempts {
		_ = rdb.Del(ctx, key).Err()
	}
	if n > maxTOTPAttempts {
		return challenge{}, errChallengeGone
	}
	var c challenge
	if err := json.Unmarshal([]byte(body), &c); err != nil {
		return challenge{}, errChallengeGone
	}
	return c, nil
}

func dropChallenge(ctx context.Context, rdb *redis.Client, raw string) {
	if rdb != nil {
		_ = rdb.Del(ctx, challengeKey(raw)).Err()
	}
}

// ---------------------------------------------------------------------------
// Misc
// ---------------------------------------------------------------------------

// newToken is 32 random bytes as base64url — enrolment tokens and CSRF tokens.
func newToken() (string, error) { return web.NewOpaqueToken() }

// randomSentinelHash produces a password_hash that NO password verifies against.
// A newly created admin row is unusable until /admin/auth/enroll replaces it;
// there is no "default password" anywhere in the migration, the compose file or
// the fixtures.
func randomSentinelHash() (string, error) {
	buf := make([]byte, 32)
	if _, err := rand.Read(buf); err != nil {
		return "", err
	}
	// A syntactically valid PHC string whose key is random, so VerifyPassword
	// runs the full argon2 cost and then fails — no early-exit timing signal.
	return "$argon2id$v=19$m=65536,t=3,p=2$" +
		base64.RawStdEncoding.EncodeToString(buf[:16]) + "$" +
		base64.RawStdEncoding.EncodeToString(buf[:32]), nil
}

// formatStep renders a step for logging. Never log a code or a secret.
func formatStep(step int64) string { return strconv.FormatInt(step, 10) }
