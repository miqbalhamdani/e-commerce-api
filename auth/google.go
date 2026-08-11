package auth

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/redis/go-redis/v9"

	"github.com/escape/e-commerce-api/db"
	"github.com/escape/e-commerce-api/web"
)

const (
	googleAuthURL     = "https://accounts.google.com/o/oauth2/v2/auth"
	googleTokenURL    = "https://oauth2.googleapis.com/token"
	googleUserInfoURL = "https://openidconnect.googleapis.com/v1/userinfo"

	oauthStateTTL = 10 * time.Minute
)

// GoogleConfig carries the OAuth client credentials.
type GoogleConfig struct {
	ClientID     string
	ClientSecret string
	RedirectURL  string
}

// Enabled reports whether Google sign-in is configured.
func (c GoogleConfig) Enabled() bool {
	return c.ClientID != "" && c.ClientSecret != "" && c.RedirectURL != ""
}

// GoogleProfile is the subset of the userinfo response we consume.
type GoogleProfile struct {
	Sub           string `json:"sub"`
	Email         string `json:"email"`
	EmailVerified bool   `json:"email_verified"`
	Name          string `json:"name"`
	Picture       string `json:"picture"`
}

// oauthState is what we stash in Redis between the two legs of the flow.
type oauthState struct {
	Verifier        string `json:"verifier"`
	ReturnTo        string `json:"return_to"`
	InvitationToken string `json:"invitation_token,omitempty"`
}

// GoogleClient drives the authorization-code flow with PKCE.
type GoogleClient struct {
	cfg  GoogleConfig
	rdb  *redis.Client
	http *http.Client
}

// NewGoogleClient builds the client. A nil rdb disables Google sign-in, since
// state cannot be stored.
func NewGoogleClient(cfg GoogleConfig, rdb *redis.Client) *GoogleClient {
	return &GoogleClient{cfg: cfg, rdb: rdb, http: &http.Client{Timeout: 10 * time.Second}}
}

// Enabled reports whether the flow can run.
func (g *GoogleClient) Enabled() bool { return g.cfg.Enabled() && g.rdb != nil }

// AuthURL generates state + a PKCE verifier, stores them under a 10-minute TTL
// and returns the URL to redirect the browser to.
func (g *GoogleClient) AuthURL(ctx context.Context, returnTo, invitationToken string) (string, error) {
	if !g.Enabled() {
		return "", web.Validation("Google sign-in is not configured.")
	}
	state, err := randomURLSafe(32)
	if err != nil {
		return "", web.Internal(err)
	}
	verifier, err := randomURLSafe(64)
	if err != nil {
		return "", web.Internal(err)
	}
	challenge := pkceChallenge(verifier)

	payload, err := json.Marshal(oauthState{
		Verifier:        verifier,
		ReturnTo:        SafeReturnTo(returnTo),
		InvitationToken: invitationToken,
	})
	if err != nil {
		return "", web.Internal(err)
	}
	if err := g.rdb.Set(ctx, "oauth:state:"+state, payload, oauthStateTTL).Err(); err != nil {
		return "", web.Internal(fmt.Errorf("auth: store oauth state: %w", err))
	}

	q := url.Values{
		"client_id":             {g.cfg.ClientID},
		"redirect_uri":          {g.cfg.RedirectURL},
		"response_type":         {"code"},
		"scope":                 {"openid email profile"},
		"state":                 {state},
		"code_challenge":        {challenge},
		"code_challenge_method": {"S256"},
		"access_type":           {"online"},
		"prompt":                {"select_account"},
	}
	return googleAuthURL + "?" + q.Encode(), nil
}

// ConsumeState fetches and deletes the state entry. Single use: a replayed
// callback finds nothing.
func (g *GoogleClient) ConsumeState(ctx context.Context, state string) (oauthState, error) {
	var st oauthState
	if state == "" {
		return st, web.Validation("Invalid sign-in state.")
	}
	key := "oauth:state:" + state
	raw, err := g.rdb.GetDel(ctx, key).Bytes()
	if err != nil {
		if errors.Is(err, redis.Nil) {
			return st, web.Validation("That sign-in link has expired. Please try again.")
		}
		return st, web.Internal(err)
	}
	if err := json.Unmarshal(raw, &st); err != nil {
		return st, web.Internal(err)
	}
	return st, nil
}

// Exchange swaps the code for tokens and fetches the profile.
func (g *GoogleClient) Exchange(ctx context.Context, code, verifier string) (*GoogleProfile, error) {
	form := url.Values{
		"client_id":     {g.cfg.ClientID},
		"client_secret": {g.cfg.ClientSecret},
		"code":          {code},
		"code_verifier": {verifier},
		"grant_type":    {"authorization_code"},
		"redirect_uri":  {g.cfg.RedirectURL},
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, googleTokenURL,
		strings.NewReader(form.Encode()))
	if err != nil {
		return nil, web.Internal(err)
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")

	resp, err := g.http.Do(req)
	if err != nil {
		return nil, web.Internal(fmt.Errorf("auth: google token exchange: %w", err))
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if resp.StatusCode != http.StatusOK {
		return nil, web.Unauthenticated("Google sign-in failed.")
	}

	var tok struct {
		AccessToken string `json:"access_token"`
	}
	if err := json.Unmarshal(body, &tok); err != nil || tok.AccessToken == "" {
		return nil, web.Unauthenticated("Google sign-in failed.")
	}

	infoReq, err := http.NewRequestWithContext(ctx, http.MethodGet, googleUserInfoURL, nil)
	if err != nil {
		return nil, web.Internal(err)
	}
	infoReq.Header.Set("Authorization", "Bearer "+tok.AccessToken)
	infoResp, err := g.http.Do(infoReq)
	if err != nil {
		return nil, web.Internal(fmt.Errorf("auth: google userinfo: %w", err))
	}
	defer infoResp.Body.Close()
	infoBody, _ := io.ReadAll(io.LimitReader(infoResp.Body, 1<<20))
	if infoResp.StatusCode != http.StatusOK {
		return nil, web.Unauthenticated("Google sign-in failed.")
	}

	var profile GoogleProfile
	if err := json.Unmarshal(infoBody, &profile); err != nil {
		return nil, web.Internal(err)
	}
	if profile.Sub == "" || profile.Email == "" {
		return nil, web.Unauthenticated("Google sign-in failed.")
	}
	return &profile, nil
}

// ---------------------------------------------------------------------------
// Account resolution
// ---------------------------------------------------------------------------

// ErrVerifyEmailFirst is returned when a Google identity matches a local
// account whose email has never been verified. Auto-linking there would let an
// attacker pre-register a victim's address and inherit the account later.
var ErrVerifyEmailFirst = errors.New("auth: local account is unverified")

// ResolveGoogleUser implements the four cases of the callback (AUTH-T04):
//
//  1. google_id matches            -> log in
//  2. email matches and verified   -> link google_id, log in
//  3. email matches but unverified -> refuse, ErrVerifyEmailFirst
//  4. no user                      -> create verified user, no organization yet
func (s *Store) ResolveGoogleUser(ctx context.Context, p *GoogleProfile) (*userRow, error) {
	if !p.EmailVerified {
		return nil, web.Unauthenticated("Your Google account has no verified email address.")
	}
	email := NormalizeEmail(p.Email)
	if email == "" {
		return nil, web.Unauthenticated("Google sign-in failed.")
	}

	byGoogle, err := s.scanUser(ctx, fmt.Sprintf(selectUserSQL, "google_id = $1"), p.Sub)
	if err == nil {
		return byGoogle, nil
	}
	if !db.IsNoRows(err) {
		return nil, err
	}

	existing, err := s.userByEmail(ctx, email)
	if err != nil && !db.IsNoRows(err) {
		return nil, err
	}
	if existing != nil {
		if existing.EmailVerifiedAt == nil {
			return nil, ErrVerifyEmailFirst
		}
		if _, err := s.pool.Exec(ctx,
			`update users set google_id = coalesce(google_id, $2) where id = $1`,
			existing.ID, p.Sub); err != nil {
			return nil, err
		}
		return existing, nil
	}

	userID := mustUUIDv7()
	var avatar any
	if p.Picture != "" {
		avatar = p.Picture
	}
	name := p.Name
	if name == "" {
		name = strings.SplitN(email, "@", 2)[0]
	}
	return db.WithTx(ctx, s.pool, func(tx pgx.Tx) (*userRow, error) {
		var u userRow
		err := tx.QueryRow(ctx, `
			insert into users (id, email, full_name, google_id, avatar_url, email_verified_at)
			values ($1, $2, $3, $4, $5, now())
			returning id, email::text, full_name, password_hash, avatar_url,
			          email_verified_at, token_epoch`,
			userID, email, name, p.Sub, avatar).
			Scan(&u.ID, &u.Email, &u.FullName, &u.PasswordHash, &u.AvatarURL,
				&u.EmailVerifiedAt, &u.TokenEpoch)
		if err != nil {
			return nil, err
		}
		return &u, nil
	})
}

// LoginGoogleUser completes the callback: it joins a pending invitation when
// one exists, picks the org and mints a session.
func (s *Store) LoginGoogleUser(ctx context.Context, u *userRow, invitationToken string, meta RequestMeta) (SessionTokens, uuid.UUID, error) {
	var zero SessionTokens

	// Join a pending invitation if there is one, matched by token when the
	// flow started from an invite link and by address otherwise. A stale or
	// over-quota invitation must never block sign-in, so client errors here
	// are swallowed; only infrastructure errors propagate.
	if _, err := s.AcceptInvite(ctx, u.ID, invitationToken); err != nil {
		var apiErr *web.APIError
		if !errors.As(err, &apiErr) {
			return zero, uuid.Nil, err
		}
	}

	orgs, err := s.listOrganizations(ctx, u.ID)
	if err != nil {
		return zero, uuid.Nil, err
	}
	orgID := uuid.Nil
	if len(orgs) > 0 {
		orgID = orgs[0].ID
	}
	tokens, err := s.issueSession(ctx, u, orgID, meta)
	if err != nil {
		return zero, uuid.Nil, err
	}
	return tokens, orgID, nil
}

// ---------------------------------------------------------------------------

func randomURLSafe(n int) (string, error) {
	buf := make([]byte, n)
	if _, err := rand.Read(buf); err != nil {
		return "", err
	}
	return base64.RawURLEncoding.EncodeToString(buf), nil
}

func pkceChallenge(verifier string) string {
	sum := sha256.Sum256([]byte(verifier))
	return base64.RawURLEncoding.EncodeToString(sum[:])
}
