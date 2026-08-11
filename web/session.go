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

	HeaderCSRF = "X-CSRF-Token"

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

	jwtIssuer   = "e-commerce-api"
	jwtAudience = "back-office"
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
	jwt.RegisteredClaims
}

// TokenCodec signs and verifies access JWTs and writes session cookies.
type TokenCodec struct {
	secret   []byte
	kid      string
	insecure bool // dev only: drop the Secure attribute and __Host- requirements
}

// NewTokenCodec builds a codec. secret must be at least 32 bytes.
func NewTokenCodec(secret []byte, kid string) (*TokenCodec, error) {
	if len(secret) < 32 {
		return nil, errors.New("web: JWT secret must be at least 32 bytes")
	}
	if kid == "" {
		kid = "v1"
	}
	return &TokenCodec{secret: secret, kid: kid}, nil
}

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
			Audience:  jwt.ClaimStrings{jwtAudience},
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
		jwt.WithAudience(jwtAudience),
	)
	if err != nil {
		return nil, err
	}
	return &claims, nil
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
