package web

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/golang-jwt/jwt/v5"
	"github.com/google/uuid"
)

// Cookie names. The __Host- prefix requires Secure, Path=/ and no Domain
// attribute, which pins the cookie to the exact host that set it.
const (
	CookieAccess  = "__Host-at"
	CookieRefresh = "__Host-rt"
	CookieCSRF    = "__Host-csrf"

	// The platform console has its OWN cookie set. Separate names are what stop
	// a tenant CSRF cookie satisfying a platform mutation and vice versa; the
	// separate JWT audience and the separate signing secret are the other two
	// independent boundaries. There is deliberately no platform refresh cookie.
	CookiePlatformAccess = "__Host-pat"
	CookiePlatformCSRF   = "__Host-pcsrf"

	HeaderCSRF = "X-CSRF-Token"

	// HeaderImpersonation carries the live impersonation session id on every
	// TENANT response made under a platform identity. It is set by
	// AuthenticateWith at the moment the identity is established, so no handler
	// can omit it (IMP-T07).
	HeaderImpersonation = "X-Impersonation-Session"

	// hostPrefix is stripped from cookie names when Secure is dropped: a browser
	// rejects a __Host- cookie outright unless it is Secure, so local dev over
	// plain http must use the bare names ("at", "rt", "csrf").
	hostPrefix = "__Host-"
)

// BareCookieName is the name a cookie takes when the __Host- prefix cannot be
// used (see hostPrefix).
func BareCookieName(name string) string { return strings.TrimPrefix(name, hostPrefix) }

// CookieValue reads a session cookie by its canonical __Host- name and falls
// back to the bare dev name. Returns "" when neither is present or set.
func CookieValue(r *http.Request, name string) string {
	if c, err := r.Cookie(name); err == nil && c.Value != "" {
		return c.Value
	}
	if bare := BareCookieName(name); bare != name {
		if c, err := r.Cookie(bare); err == nil && c.Value != "" {
			return c.Value
		}
	}
	return ""
}

const (
	AccessTTL  = 15 * time.Minute
	RefreshTTL = 30 * 24 * time.Hour

	jwtIssuer = "e-commerce-api"

	// AudBackOffice is the tenant app's audience; AudPlatform is the platform
	// console's. THE AUDIENCE CLAIM IS THE BOUNDARY between the two surfaces,
	// not the path prefix: ParseAccess rejects a token whose aud differs from
	// the codec's own, so a tenant token presented to the platform codec fails
	// signature AND audience, two independent checks.
	AudBackOffice = "back-office"
	AudPlatform   = "platform-console"
)

// Claims is the access-token payload. Note that role is deliberately absent:
// it is resolved per request from memberships so role changes take effect on
// the next request.
type Claims struct {
	OrgID string `json:"org"`
	SID   string `json:"sid"`
	Epoch int    `json:"epoch"`
	CSRF  string `json:"csrf"` // sha256 hex of the CSRF cookie value
	Email string `json:"email"`
	// Role is present on PLATFORM tokens only and is empty on tenant tokens,
	// where the role is deliberately resolved per request from memberships. A
	// platform role change is paired with a session revocation in the same
	// transaction, so a stale claim cannot outlive the change.
	Role string `json:"role,omitempty"`
	jwt.RegisteredClaims
}

// HasAudience reports whether the token was minted for aud.
func (c *Claims) HasAudience(aud string) bool {
	for _, a := range c.Audience {
		if a == aud {
			return true
		}
	}
	return false
}

// TokenCodec signs and verifies access JWTs and writes session cookies.
type TokenCodec struct {
	secret   []byte
	kid      string
	audience string
	insecure bool // dev only: drop the Secure attribute and __Host- requirements
}

// NewTokenCodec builds a back-office codec. secret must be at least 32 bytes.
func NewTokenCodec(secret []byte, kid string) (*TokenCodec, error) {
	return NewTokenCodecFor(secret, kid, AudBackOffice)
}

// NewTokenCodecFor builds a codec pinned to one audience. Both SignAccess and
// ParseAccess use it, so a codec can neither mint nor accept a token belonging
// to the other surface.
func NewTokenCodecFor(secret []byte, kid, audience string) (*TokenCodec, error) {
	if len(secret) < 32 {
		return nil, errors.New("web: JWT secret must be at least 32 bytes")
	}
	if kid == "" {
		kid = "v1"
	}
	if audience == "" {
		return nil, errors.New("web: token audience is required")
	}
	return &TokenCodec{secret: secret, kid: kid, audience: audience}, nil
}

// Audience is the audience this codec mints and accepts.
func (c *TokenCodec) Audience() string { return c.audience }

// SignAccess mints a 15-minute access token.
func (c *TokenCodec) SignAccess(userID, orgID, sid uuid.UUID, epoch int, email, csrfToken string) (string, error) {
	now := time.Now()
	claims := Claims{
		OrgID: orgIDString(orgID),
		SID:   sid.String(),
		Epoch: epoch,
		CSRF:  HashCSRF(csrfToken),
		Email: email,
		RegisteredClaims: jwt.RegisteredClaims{
			Subject:   userID.String(),
			Issuer:    jwtIssuer,
			Audience:  jwt.ClaimStrings{c.audience},
			IssuedAt:  jwt.NewNumericDate(now),
			NotBefore: jwt.NewNumericDate(now.Add(-30 * time.Second)),
			ExpiresAt: jwt.NewNumericDate(now.Add(AccessTTL)),
			ID:        uuid.NewString(),
		},
	}
	tok := jwt.NewWithClaims(jwt.SigningMethodHS256, claims)
	tok.Header["kid"] = c.kid
	return tok.SignedString(c.secret)
}

// ParseAccess verifies signature, algorithm, issuer, audience and expiry.
func (c *TokenCodec) ParseAccess(raw string) (*Claims, error) {
	var claims Claims
	_, err := jwt.ParseWithClaims(raw, &claims, func(t *jwt.Token) (any, error) {
		if _, ok := t.Method.(*jwt.SigningMethodHMAC); !ok {
			return nil, fmt.Errorf("web: unexpected signing method %v", t.Header["alg"])
		}
		return c.secret, nil
	},
		jwt.WithValidMethods([]string{"HS256"}),
		jwt.WithIssuer(jwtIssuer),
		jwt.WithAudience(c.audience),
	)
	if err != nil {
		return nil, err
	}
	// jwt.WithAudience already rejects a mismatch; re-checking here is cheap and
	// keeps the boundary true even if the option is ever refactored away. Without
	// it, path placement would be the only thing separating the two surfaces.
	if !claims.HasAudience(c.audience) {
		return nil, errors.New("web: token audience mismatch")
	}
	return &claims, nil
}

// SignPlatform mints a platform-console access token. Unlike the tenant token it
// carries the role, because a platform role change revokes the target's sessions
// in the same transaction — so a stale claim cannot outlive the change.
func (c *TokenCodec) SignPlatform(adminID, sid uuid.UUID, role, email, csrfToken string, ttl time.Duration) (string, error) {
	now := time.Now()
	claims := Claims{
		SID:   sid.String(),
		CSRF:  HashCSRF(csrfToken),
		Email: email,
		Role:  role,
		RegisteredClaims: jwt.RegisteredClaims{
			Subject:   adminID.String(),
			Issuer:    jwtIssuer,
			Audience:  jwt.ClaimStrings{c.audience},
			IssuedAt:  jwt.NewNumericDate(now),
			NotBefore: jwt.NewNumericDate(now.Add(-30 * time.Second)),
			ExpiresAt: jwt.NewNumericDate(now.Add(ttl)),
			ID:        uuid.NewString(),
		},
	}
	tok := jwt.NewWithClaims(jwt.SigningMethodHS256, claims)
	tok.Header["kid"] = c.kid
	return tok.SignedString(c.secret)
}

func orgIDString(id uuid.UUID) string {
	if id == uuid.Nil {
		return ""
	}
	return id.String()
}

// ---------------------------------------------------------------------------
// Opaque tokens
// ---------------------------------------------------------------------------

// NewOpaqueToken returns 32 random bytes as base64url (no padding). Used for
// refresh tokens, CSRF tokens, invitation tokens and one-time email tokens.
func NewOpaqueToken() (string, error) {
	buf := make([]byte, 32)
	if _, err := rand.Read(buf); err != nil {
		return "", fmt.Errorf("web: read random: %w", err)
	}
	return base64.RawURLEncoding.EncodeToString(buf), nil
}

// HashToken returns the sha256 hex of a high-entropy token. Never store or log
// the plaintext.
func HashToken(token string) string {
	sum := sha256.Sum256([]byte(token))
	return hex.EncodeToString(sum[:])
}

// HashCSRF is HashToken under a name that documents intent at the call site.
func HashCSRF(token string) string { return HashToken(token) }

// ---------------------------------------------------------------------------
// Cookies
// ---------------------------------------------------------------------------

// CookieWriter writes and clears the three session cookies.
type CookieWriter struct {
	// Insecure drops Secure and the __Host- prefix requirement. Local dev only.
	Insecure bool
}

// name is the wire name for a cookie: without Secure the __Host- prefix makes
// the browser drop the cookie outright, so insecure mode uses the bare name.
func (cw CookieWriter) name(n string) string {
	if cw.Insecure {
		return BareCookieName(n)
	}
	return n
}

func (cw CookieWriter) base(name, value string, ttl time.Duration, httpOnly bool) *http.Cookie {
	return &http.Cookie{
		Name:     name,
		Value:    value,
		Path:     "/",
		HttpOnly: httpOnly,
		Secure:   !cw.Insecure,
		SameSite: http.SameSiteLaxMode,
		MaxAge:   int(ttl.Seconds()),
	}
}

// SetSession writes all three cookies.
func (cw CookieWriter) SetSession(w http.ResponseWriter, access, refresh, csrf string) {
	http.SetCookie(w, cw.base(cw.name(CookieAccess), access, AccessTTL, true))
	http.SetCookie(w, cw.base(cw.name(CookieRefresh), refresh, RefreshTTL, true))
	http.SetCookie(w, cw.base(cw.name(CookieCSRF), csrf, RefreshTTL, false))
}

// SetPlatformSession writes the two platform cookies. It lives beside
// SetSession rather than in a forked type so the __Host- / Insecure logic is
// never duplicated: a second copy is how one of the two surfaces ends up
// shipping a cookie without Secure.
//
// There is no platform refresh cookie. Session lifetime is a hard absolute /
// idle pair; when it ends the admin signs in again with password + TOTP.
func (cw CookieWriter) SetPlatformSession(w http.ResponseWriter, access, csrf string, ttl time.Duration) {
	http.SetCookie(w, cw.base(cw.name(CookiePlatformAccess), access, ttl, true))
	http.SetCookie(w, cw.base(cw.name(CookiePlatformCSRF), csrf, ttl, false))
}

// ClearPlatformSession expires the two platform cookies under both names.
func (cw CookieWriter) ClearPlatformSession(w http.ResponseWriter) {
	for _, name := range []string{CookiePlatformAccess, CookiePlatformCSRF} {
		httpOnly := name != CookiePlatformCSRF
		variants := []string{cw.name(name)}
		if bare := BareCookieName(name); bare != variants[0] {
			variants = append(variants, bare)
		}
		for _, variant := range variants {
			c := cw.base(variant, "", 0, httpOnly)
			c.MaxAge = -1
			c.Expires = time.Unix(0, 0)
			http.SetCookie(w, c)
		}
	}
}

// ClearSession expires all three cookies, under both the __Host- and the bare
// name so a jar written before a Secure/insecure flip is still emptied.
func (cw CookieWriter) ClearSession(w http.ResponseWriter) {
	for _, name := range []string{CookieAccess, CookieRefresh, CookieCSRF} {
		httpOnly := name != CookieCSRF
		variants := []string{cw.name(name)}
		if bare := BareCookieName(name); bare != variants[0] {
			variants = append(variants, bare)
		}
		for _, variant := range variants {
			c := cw.base(variant, "", 0, httpOnly)
			c.MaxAge = -1
			c.Expires = time.Unix(0, 0)
			http.SetCookie(w, c)
		}
	}
}
