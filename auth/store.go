package auth

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/redis/go-redis/v9"

	"github.com/escape/e-commerce-api/db"
	"github.com/escape/e-commerce-api/feature"
	"github.com/escape/e-commerce-api/plan"
	"github.com/escape/e-commerce-api/web"
)

// TTLs for one-time tokens.
const (
	VerifyTokenTTL = 24 * time.Hour
	ResetTokenTTL  = time.Hour

	epochCacheTTL = 30 * 24 * time.Hour
	maxSlugTries  = 20
)

// Mailer is how the store hands off outbound mail. The asynq-backed
// implementation lives in mail.go; tests substitute a recorder.
type Mailer interface {
	SendVerification(ctx context.Context, to, fullName, token string) error
	SendPasswordReset(ctx context.Context, to, fullName, token string) error
}

// Store holds all auth SQL and business rules. It never touches
// http.ResponseWriter.
type Store struct {
	pool    *pgxpool.Pool
	rdb     *redis.Client
	limiter *web.Limiter
	codec   *web.TokenCodec
	mailer  Mailer

	mailPerHour int
}

// NewStore builds the store. rdb may be nil (epoch checks then always hit
// Postgres and email throttling is disabled).
func NewStore(pool *pgxpool.Pool, rdb *redis.Client, codec *web.TokenCodec, mailer Mailer, mailPerHour int) *Store {
	if mailPerHour <= 0 {
		mailPerHour = 3
	}
	return &Store{
		pool:        pool,
		rdb:         rdb,
		limiter:     web.NewLimiter(rdb),
		codec:       codec,
		mailer:      mailer,
		mailPerHour: mailPerHour,
	}
}

// ---------------------------------------------------------------------------
// Session epoch
// ---------------------------------------------------------------------------

func epochKey(userID uuid.UUID) string { return "auth:epoch:" + userID.String() }

// Epoch satisfies web.EpochFunc. Reads the cached epoch, falling back to
// Postgres on a miss or a Redis failure.
func (s *Store) Epoch(ctx context.Context, userID uuid.UUID) (int, error) {
	if s.rdb != nil {
		if v, err := s.rdb.Get(ctx, epochKey(userID)).Result(); err == nil {
			if n, convErr := strconv.Atoi(v); convErr == nil {
				return n, nil
			}
		}
	}
	var epoch int
	err := s.pool.QueryRow(ctx, `select token_epoch from users where id = $1`, userID).Scan(&epoch)
	if err != nil {
		if db.IsNoRows(err) {
			// User deleted: any epoch mismatch is fine, force a 401.
			return -1, nil
		}
		return 0, fmt.Errorf("auth: read epoch: %w", err)
	}
	s.cacheEpoch(ctx, userID, epoch)
	return epoch, nil
}

func (s *Store) cacheEpoch(ctx context.Context, userID uuid.UUID, epoch int) {
	if s.rdb == nil {
		return
	}
	if err := s.rdb.Set(ctx, epochKey(userID), epoch, epochCacheTTL).Err(); err != nil {
		slog.WarnContext(ctx, "auth: cache epoch failed", "error", err)
	}
}

// ---------------------------------------------------------------------------
// Signup
// ---------------------------------------------------------------------------

type pendingInvite struct {
	ID    uuid.UUID
	OrgID uuid.UUID
	Role  web.Role
	Email string
}

// Signup creates a user and either joins the organization that already invited
// this address or creates a brand-new organization. No session cookies are
// issued: the user must verify their email first (AUTH-T01).
func (s *Store) Signup(ctx context.Context, in SignupInput) (*SignupResult, error) {
	email := NormalizeEmail(in.Email)
	if email == "" {
		return nil, web.Validation("Enter a valid email address.",
			web.FieldIssue{Field: "email", Issue: "invalid_email"})
	}
	if apiErr := ValidatePassword("password", in.Password); apiErr != nil {
		return nil, apiErr
	}

	invite, err := s.findPendingInvite(ctx, email, in.InvitationToken)
	if err != nil {
		return nil, err
	}
	if invite == nil && in.OrganizationName == "" {
		return nil, web.Validation("An organization name is required.",
			web.FieldIssue{Field: "organization_name", Issue: "required"})
	}

	hash, err := HashPassword(in.Password)
	if err != nil {
		return nil, web.Internal(err)
	}

	userID := mustUUIDv7()
	verifyToken, err := web.NewOpaqueToken()
	if err != nil {
		return nil, web.Internal(err)
	}

	orgID := uuid.Nil
	if invite != nil {
		orgID = invite.OrgID
	} else {
		orgID = mustUUIDv7()
	}

	result, err := db.WithTenantTxAs(ctx, s.pool, orgID, userID,
		func(tx pgx.Tx) (*SignupResult, error) {
			// Insert the user first: a taken email must be a 409 before anything
			// else happens.
			var created UserDTO
			err := tx.QueryRow(ctx, `
				insert into users (id, email, full_name, password_hash)
				values ($1, $2, $3, $4)
				returning id, email::text, full_name, email_verified_at is not null, avatar_url`,
				userID, email, in.FullName, hash).
				Scan(&created.ID, &created.Email, &created.FullName, &created.EmailVerified, &created.AvatarURL)
			if err != nil {
				if db.IsUniqueViolation(err, "users_email") {
					return nil, web.Conflict("An account with that email already exists.",
						[]web.FieldIssue{{Field: "email", Issue: "already_exists"}})
				}
				return nil, err
			}

			var org OrgDTO
			role := web.RoleAdmin
			joined := false

			if invite != nil {
				joined = true
				role = invite.Role
				// Consume the invitation BEFORE checking the seat quota.
				//
				// A pending invitation occupies a seat (org/store.go registers
				// that count), so claiming it first removes it from the tally
				// and CheckLimit then measures "members, excluding me" against
				// the limit. The reverse order double-counts this very signup
				// and 402s every legitimate invited registration on a
				// full-but-legal organization. Both statements are in the same
				// transaction, so a 402 still rolls the acceptance back and the
				// invitation stays pending.
				var accepted *bool
				if err := tx.QueryRow(ctx, `select accept_invitation($1)`, invite.ID).Scan(&accepted); err != nil {
					if db.IsNoRows(err) {
						return nil, web.Conflict("That invitation is no longer valid.",
							[]web.FieldIssue{{Field: "invitation_token", Issue: "invalid_or_expired"}})
					}
					return nil, err
				}
				if accepted == nil || !*accepted {
					return nil, web.Conflict("That invitation is no longer valid.",
						[]web.FieldIssue{{Field: "invitation_token", Issue: "invalid_or_expired"}})
				}
				// The inviting org must have room for another member.
				if err := plan.CheckLimit(ctx, tx, plan.ResourceUsers); err != nil {
					return nil, err
				}
				if err := tx.QueryRow(ctx, `
					select id, name, slug::text, logo_url from organizations where id = $1`, orgID).
					Scan(&org.ID, &org.Name, &org.Slug, &org.LogoURL); err != nil {
					return nil, err
				}
			} else {
				org, err = insertOrganization(ctx, tx, orgID, in.OrganizationName,
					Slugify(in.OrganizationName))
				if err != nil {
					return nil, err
				}
				if _, err := tx.Exec(ctx, `
					insert into subscriptions (organization_id, plan, status)
					values ($1, 'free', 'active')`, orgID); err != nil {
					return nil, err
				}
			}

			if _, err := tx.Exec(ctx, `
				insert into memberships (organization_id, user_id, role)
				values ($1, $2, $3)`, orgID, userID, string(role)); err != nil {
				return nil, err
			}

			if _, err := tx.Exec(ctx, `
				insert into one_time_tokens (user_id, purpose, token_hash, expires_at)
				values ($1, 'email_verification', $2, now() + make_interval(secs => $3))`,
				userID, web.HashToken(verifyToken), VerifyTokenTTL.Seconds()); err != nil {
				return nil, err
			}

			return &SignupResult{
				User:                created,
				Organization:        org,
				EmailVerification:   "sent",
				JoinedViaInvitation: joined,
			}, nil
		})
	if err != nil {
		return nil, err
	}

	s.cacheEpoch(ctx, userID, 0)
	if err := s.mailer.SendVerification(ctx, email, in.FullName, verifyToken); err != nil {
		slog.ErrorContext(ctx, "auth: enqueue verification mail failed", "error", err)
	}
	return result, nil
}

// findPendingInvite resolves a live invitation for the address (or the supplied
// token) via the SECURITY DEFINER function; invitations are RLS-protected and
// there is no org context during signup.
func (s *Store) findPendingInvite(ctx context.Context, email string, token *string) (*pendingInvite, error) {
	var tokenHash any
	if token != nil && *token != "" {
		tokenHash = web.HashToken(*token)
	}
	var inv pendingInvite
	var role string
	err := s.pool.QueryRow(ctx,
		`select id, organization_id, role::text, email::text
		   from resolve_pending_invitation($1::citext, $2::text)`, email, tokenHash).
		Scan(&inv.ID, &inv.OrgID, &role, &inv.Email)
	if err != nil {
		if db.IsNoRows(err) {
			if token != nil && *token != "" {
				return nil, web.Validation("That invitation link is invalid or has expired.",
					web.FieldIssue{Field: "invitation_token", Issue: "invalid_or_expired"})
			}
			return nil, nil
		}
		return nil, fmt.Errorf("auth: resolve invitation: %w", err)
	}
	// A token-based invite must be addressed to the email being registered.
	if token != nil && *token != "" && NormalizeEmail(inv.Email) != email {
		return nil, web.Validation("That invitation was sent to a different email address.",
			web.FieldIssue{Field: "email", Issue: "invitation_mismatch"})
	}
	inv.Role = web.Role(role)
	return &inv, nil
}

// insertOrganization inserts the organization with the first free slug.
//
// organizations is RLS-scoped to the organization being created, so app_rw
// cannot SELECT another tenant's slug to test for collisions. Instead the
// INSERT itself is the probe: `on conflict (slug) do nothing` returns no row
// when the slug is taken, without raising an error that would abort the
// transaction. Candidates are base, base-2, base-3, ... then a random suffix.
func insertOrganization(ctx context.Context, tx pgx.Tx, orgID uuid.UUID, name, base string) (OrgDTO, error) {
	var org OrgDTO
	for i := 1; i <= maxSlugTries+1; i++ {
		candidate := SlugCandidate(base, i)
		if i > maxSlugTries {
			suffix, err := web.NewOpaqueToken()
			if err != nil {
				return org, web.Internal(err)
			}
			candidate = base + "-" + strings.ToLower(suffix[:6])
		}
		err := tx.QueryRow(ctx, `
			insert into organizations (id, name, slug) values ($1, $2, $3)
			on conflict (slug) do nothing
			returning id, name, slug::text, logo_url`, orgID, name, candidate).
			Scan(&org.ID, &org.Name, &org.Slug, &org.LogoURL)
		if err == nil {
			return org, nil
		}
		if !db.IsNoRows(err) {
			return org, err
		}
	}
	return org, web.Internal(errors.New("auth: could not allocate organization slug"))
}

// ---------------------------------------------------------------------------
// Login
// ---------------------------------------------------------------------------

type userRow struct {
	ID              uuid.UUID
	Email           string
	FullName        string
	PasswordHash    *string
	AvatarURL       *string
	EmailVerifiedAt *time.Time
	TokenEpoch      int
}

var errInvalidCredentials = web.Unauthenticated("Invalid email or password.")

const selectUserSQL = `
select id, email::text, full_name, password_hash, avatar_url, email_verified_at, token_epoch
  from users where %s`

func (s *Store) userByEmail(ctx context.Context, email string) (*userRow, error) {
	return s.scanUser(ctx, fmt.Sprintf(selectUserSQL, "email = $1::citext"), email)
}

func (s *Store) userByID(ctx context.Context, id uuid.UUID) (*userRow, error) {
	return s.scanUser(ctx, fmt.Sprintf(selectUserSQL, "id = $1"), id)
}

func (s *Store) scanUser(ctx context.Context, query string, arg any) (*userRow, error) {
	var u userRow
	err := s.pool.QueryRow(ctx, query, arg).Scan(&u.ID, &u.Email, &u.FullName,
		&u.PasswordHash, &u.AvatarURL, &u.EmailVerifiedAt, &u.TokenEpoch)
	if err != nil {
		return nil, err
	}
	return &u, nil
}

// Login verifies credentials and issues a brand-new session. Wrong password,
// unknown email and OAuth-only accounts are indistinguishable (AUTH-T03).
func (s *Store) Login(ctx context.Context, in LoginInput, meta RequestMeta) (*MeResponse, SessionTokens, error) {
	var zero SessionTokens
	email := NormalizeEmail(in.Email)
	if email == "" {
		BurnDummyHash(in.Password)
		return nil, zero, errInvalidCredentials
	}

	u, err := s.userByEmail(ctx, email)
	if err != nil {
		if db.IsNoRows(err) {
			BurnDummyHash(in.Password)
			slog.InfoContext(ctx, "login_failed", "reason", "unknown_email", "ip", meta.IP)
			return nil, zero, errInvalidCredentials
		}
		return nil, zero, err
	}
	if u.PasswordHash == nil {
		BurnDummyHash(in.Password)
		slog.InfoContext(ctx, "login_failed", "reason", "oauth_only", "user_id", u.ID, "ip", meta.IP)
		return nil, zero, errInvalidCredentials
	}

	ok, needsRehash, err := VerifyPassword(in.Password, *u.PasswordHash)
	if err != nil || !ok {
		slog.InfoContext(ctx, "login_failed", "reason", "bad_password", "user_id", u.ID, "ip", meta.IP)
		return nil, zero, errInvalidCredentials
	}

	if u.EmailVerifiedAt == nil {
		return nil, zero, web.ForbiddenWith("Please verify your email address before signing in.",
			map[string]string{"issue": "email_not_verified"})
	}

	if needsRehash {
		if newHash, hErr := HashPassword(in.Password); hErr == nil {
			if _, uErr := s.pool.Exec(ctx,
				`update users set password_hash = $2 where id = $1`, u.ID, newHash); uErr != nil {
				slog.WarnContext(ctx, "auth: password rehash failed", "error", uErr)
			}
		}
	}

	orgs, err := s.listOrganizations(ctx, u.ID)
	if err != nil {
		return nil, zero, err
	}

	orgID, err := chooseOrg(orgs, in.OrganizationID)
	if err != nil {
		return nil, zero, err
	}

	tokens, err := s.issueSession(ctx, u, orgID, meta)
	if err != nil {
		return nil, zero, err
	}
	me, err := s.Me(ctx, u.ID, orgID)
	if err != nil {
		return nil, zero, err
	}
	return me, tokens, nil
}

func chooseOrg(orgs []OrgSummary, requested *uuid.UUID) (uuid.UUID, error) {
	if requested != nil {
		for _, o := range orgs {
			if o.ID == *requested {
				return o.ID, nil
			}
		}
		return uuid.Nil, web.Forbidden("You are not a member of that organization.")
	}
	if len(orgs) == 0 {
		// OAuth users may exist without an organization until onboarding.
		return uuid.Nil, nil
	}
	return orgs[0].ID, nil
}

// listOrganizations powers the org switcher. Inherently cross-tenant, so it
// goes through the list_user_organizations SECURITY DEFINER function.
func (s *Store) listOrganizations(ctx context.Context, userID uuid.UUID) ([]OrgSummary, error) {
	rows, err := s.pool.Query(ctx,
		`select organization_id, name, role::text from list_user_organizations($1)`, userID)
	if err != nil {
		return nil, fmt.Errorf("auth: list organizations: %w", err)
	}
	defer rows.Close()

	out := []OrgSummary{}
	for rows.Next() {
		var o OrgSummary
		var role string
		if err := rows.Scan(&o.ID, &o.Name, &role); err != nil {
			return nil, err
		}
		o.Role = web.Role(role)
		out = append(out, o)
	}
	return out, rows.Err()
}

// ---------------------------------------------------------------------------
// Session issuance and rotation
// ---------------------------------------------------------------------------

// issueSession mints a brand-new refresh family, refresh token, CSRF token and
// access token. Every credential event goes through here, which is what makes
// session fixation impossible (AUTH-T05).
func (s *Store) issueSession(ctx context.Context, u *userRow, orgID uuid.UUID, meta RequestMeta) (SessionTokens, error) {
	familyID := mustUUIDv7()
	return s.mintSession(ctx, u, orgID, familyID, meta)
}

func (s *Store) mintSession(ctx context.Context, u *userRow, orgID, familyID uuid.UUID, meta RequestMeta) (SessionTokens, error) {
	var zero SessionTokens

	refresh, err := web.NewOpaqueToken()
	if err != nil {
		return zero, web.Internal(err)
	}
	csrf, err := web.NewOpaqueToken()
	if err != nil {
		return zero, web.Internal(err)
	}

	_, err = db.WithTx(ctx, s.pool, func(tx pgx.Tx) (struct{}, error) {
		_, err := tx.Exec(ctx, `
			insert into refresh_tokens
			  (user_id, organization_id, token_hash, family_id, user_agent, ip, expires_at)
			values ($1, $2, $3, $4, $5, nullif($6,'')::inet, now() + make_interval(secs => $7))`,
			u.ID, nullUUID(orgID), web.HashToken(refresh), familyID,
			truncate(meta.UserAgent, 400), meta.IP, web.RefreshTTL.Seconds())
		return struct{}{}, err
	})
	if err != nil {
		return zero, err
	}

	if orgID != uuid.Nil {
		if _, err := s.pool.Exec(ctx,
			`update memberships set last_used_at = now() where user_id = $1 and organization_id = $2`,
			u.ID, orgID); err != nil {
			slog.WarnContext(ctx, "auth: touch membership failed", "error", err)
		}
	}

	access, err := s.codec.SignAccess(u.ID, orgID, familyID, u.TokenEpoch, u.Email, csrf)
	if err != nil {
		return zero, web.Internal(err)
	}
	s.cacheEpoch(ctx, u.ID, u.TokenEpoch)

	return SessionTokens{Access: access, Refresh: refresh, CSRF: csrf}, nil
}

type refreshRow struct {
	ID        uuid.UUID
	UserID    uuid.UUID
	OrgID     *uuid.UUID
	FamilyID  uuid.UUID
	ExpiresAt time.Time
	RevokedAt *time.Time
}

// Refresh rotates a refresh token. Presenting an already-rotated token revokes
// the whole family and bumps the user's token_epoch, which also kills every
// still-valid 15-minute access token in that family (AUTH-T06).
func (s *Store) Refresh(ctx context.Context, rawToken string, meta RequestMeta) (SessionTokens, error) {
	var zero SessionTokens
	if rawToken == "" {
		return zero, web.Unauthenticated("Your session has expired.")
	}
	hash := web.HashToken(rawToken)

	type outcome struct {
		user     *userRow
		orgID    uuid.UUID
		familyID uuid.UUID
		userID   uuid.UUID
		epoch    int
		reused   bool
	}

	res, err := db.WithTx(ctx, s.pool, func(tx pgx.Tx) (outcome, error) {
		var out outcome
		var row refreshRow
		err := tx.QueryRow(ctx, `
			select id, user_id, organization_id, family_id, expires_at, revoked_at
			  from refresh_tokens where token_hash = $1 for update`, hash).
			Scan(&row.ID, &row.UserID, &row.OrgID, &row.FamilyID, &row.ExpiresAt, &row.RevokedAt)
		if err != nil {
			if db.IsNoRows(err) {
				return out, web.Unauthenticated("Your session has expired.")
			}
			return out, err
		}

		if row.RevokedAt != nil {
			// REUSE DETECTED. Kill the family and every live access token.
			//
			// These writes must COMMIT, so the reuse outcome is returned as data
			// rather than as an error — returning an error here would roll the
			// revocation back and leave the stolen family alive.
			if _, err := tx.Exec(ctx, `
				update refresh_tokens set revoked_at = now()
				 where family_id = $1 and revoked_at is null`, row.FamilyID); err != nil {
				return out, err
			}
			var epoch int
			if err := tx.QueryRow(ctx, `
				update users set token_epoch = token_epoch + 1 where id = $1
				returning token_epoch`, row.UserID).Scan(&epoch); err != nil {
				return out, err
			}
			out.reused = true
			out.userID = row.UserID
			out.epoch = epoch
			return out, nil
		}
		if time.Now().After(row.ExpiresAt) {
			return out, web.Unauthenticated("Your session has expired.")
		}

		var u userRow
		if err := tx.QueryRow(ctx, `
			select id, email::text, full_name, password_hash, avatar_url,
			       email_verified_at, token_epoch
			  from users where id = $1`, row.UserID).
			Scan(&u.ID, &u.Email, &u.FullName, &u.PasswordHash, &u.AvatarURL,
				&u.EmailVerifiedAt, &u.TokenEpoch); err != nil {
			return out, err
		}

		out.user = &u
		out.familyID = row.FamilyID
		if row.OrgID != nil {
			out.orgID = *row.OrgID
		}

		// Mark the presented token rotated; the replacement is linked below.
		if _, err := tx.Exec(ctx, `
			update refresh_tokens set revoked_at = now() where id = $1`, row.ID); err != nil {
			return out, err
		}
		return out, nil
	})
	if err != nil {
		return zero, err
	}
	if res.reused {
		s.cacheEpoch(ctx, res.userID, res.epoch)
		slog.WarnContext(ctx, "refresh_reuse_detected",
			"user_id", res.userID, "ip", meta.IP)
		return zero, web.Unauthenticated("Your session has expired.")
	}

	tokens, err := s.mintSession(ctx, res.user, res.orgID, res.familyID, meta)
	if err != nil {
		return zero, err
	}
	if _, err := s.pool.Exec(ctx, `
		update refresh_tokens r set replaced_by = n.id
		  from refresh_tokens n
		 where r.token_hash = $1 and n.token_hash = $2`,
		hash, web.HashToken(tokens.Refresh)); err != nil {
		slog.WarnContext(ctx, "auth: link rotated token failed", "error", err)
	}
	return tokens, nil
}

// Logout revokes the presented refresh token and its whole family. Idempotent.
func (s *Store) Logout(ctx context.Context, rawToken string) error {
	if rawToken == "" {
		return nil
	}
	_, err := s.pool.Exec(ctx, `
		update refresh_tokens set revoked_at = now()
		 where revoked_at is null
		   and family_id = (select family_id from refresh_tokens where token_hash = $1)`,
		web.HashToken(rawToken))
	return err
}

// RevokeAllSessions revokes every refresh token for a user and bumps the epoch.
// Used by password reset and by member removal in the org feature.
func (s *Store) RevokeAllSessions(ctx context.Context, userID uuid.UUID) error {
	_, err := db.WithTx(ctx, s.pool, func(tx pgx.Tx) (struct{}, error) {
		if _, err := tx.Exec(ctx,
			`update refresh_tokens set revoked_at = now() where user_id = $1 and revoked_at is null`,
			userID); err != nil {
			return struct{}{}, err
		}
		var epoch int
		err := tx.QueryRow(ctx,
			`update users set token_epoch = token_epoch + 1 where id = $1 returning token_epoch`,
			userID).Scan(&epoch)
		if err == nil {
			s.cacheEpoch(ctx, userID, epoch)
		}
		return struct{}{}, err
	})
	return err
}

// ---------------------------------------------------------------------------
// Email verification
// ---------------------------------------------------------------------------

var errBadOneTimeToken = web.Validation("That link is invalid or has expired.",
	web.FieldIssue{Field: "token", Issue: "invalid_or_expired"})

// VerifyEmail consumes a verification token and logs the user in (docs/04 §2).
// The token is single-use: consumption is an UPDATE guarded by
// `used_at is null`, so it cannot be replayed even under concurrency.
func (s *Store) VerifyEmail(ctx context.Context, rawToken string, meta RequestMeta) (*MeResponse, SessionTokens, error) {
	var zeroTokens SessionTokens
	if rawToken == "" {
		return nil, zeroTokens, errBadOneTimeToken
	}

	userID, err := db.WithTx(ctx, s.pool, func(tx pgx.Tx) (uuid.UUID, error) {
		var uid uuid.UUID
		err := tx.QueryRow(ctx, `
			update one_time_tokens
			   set used_at = now()
			 where token_hash = $1
			   and purpose = 'email_verification'
			   and used_at is null
			   and expires_at > now()
			returning user_id`, web.HashToken(rawToken)).Scan(&uid)
		if err != nil {
			if db.IsNoRows(err) {
				return uuid.Nil, errBadOneTimeToken
			}
			return uuid.Nil, err
		}
		if _, err := tx.Exec(ctx, `
			update users set email_verified_at = coalesce(email_verified_at, now())
			 where id = $1`, uid); err != nil {
			return uuid.Nil, err
		}
		return uid, nil
	})
	if err != nil {
		return nil, zeroTokens, err
	}

	u, err := s.userByID(ctx, userID)
	if err != nil {
		return nil, zeroTokens, err
	}
	orgs, err := s.listOrganizations(ctx, userID)
	if err != nil {
		return nil, zeroTokens, err
	}
	orgID := uuid.Nil
	if len(orgs) > 0 {
		orgID = orgs[0].ID
	}
	tokens, err := s.issueSession(ctx, u, orgID, meta)
	if err != nil {
		return nil, zeroTokens, err
	}
	me, err := s.Me(ctx, userID, orgID)
	if err != nil {
		return nil, zeroTokens, err
	}
	return me, tokens, nil
}

// ResendVerification always reports success. It only queues mail when the
// account exists and is still unverified, and it is capped per address.
func (s *Store) ResendVerification(ctx context.Context, rawEmail string) error {
	email := NormalizeEmail(rawEmail)
	if email == "" {
		return nil
	}
	if err := s.limiter.AllowEmail(ctx, email, s.mailPerHour); err != nil {
		return err
	}
	u, err := s.userByEmail(ctx, email)
	if err != nil {
		if db.IsNoRows(err) {
			return nil
		}
		return err
	}
	if u.EmailVerifiedAt != nil {
		return nil
	}
	token, err := s.mintOneTimeToken(ctx, u.ID, "email_verification", VerifyTokenTTL)
	if err != nil {
		return err
	}
	return s.mailer.SendVerification(ctx, u.Email, u.FullName, token)
}

// ---------------------------------------------------------------------------
// Password reset
// ---------------------------------------------------------------------------

// ForgotPassword always reports success regardless of whether the account
// exists (AUTH-T03).
func (s *Store) ForgotPassword(ctx context.Context, rawEmail string) error {
	email := NormalizeEmail(rawEmail)
	if email == "" {
		return nil
	}
	if err := s.limiter.AllowEmail(ctx, email, s.mailPerHour); err != nil {
		return err
	}
	u, err := s.userByEmail(ctx, email)
	if err != nil {
		if db.IsNoRows(err) {
			return nil
		}
		return err
	}
	token, err := s.mintOneTimeToken(ctx, u.ID, "password_reset", ResetTokenTTL)
	if err != nil {
		return err
	}
	return s.mailer.SendPasswordReset(ctx, u.Email, u.FullName, token)
}

// ResetPassword consumes the reset token, writes the new hash, verifies the
// address (mailbox possession is proven) and revokes every session (AUTH-T05).
// No cookies are issued: the user is bounced back to login.
func (s *Store) ResetPassword(ctx context.Context, in ResetPasswordInput) error {
	if apiErr := ValidatePassword("password", in.Password); apiErr != nil {
		return apiErr
	}
	hash, err := HashPassword(in.Password)
	if err != nil {
		return web.Internal(err)
	}

	userID, err := db.WithTx(ctx, s.pool, func(tx pgx.Tx) (uuid.UUID, error) {
		var uid uuid.UUID
		err := tx.QueryRow(ctx, `
			update one_time_tokens
			   set used_at = now()
			 where token_hash = $1
			   and purpose = 'password_reset'
			   and used_at is null
			   and expires_at > now()
			returning user_id`, web.HashToken(in.Token)).Scan(&uid)
		if err != nil {
			if db.IsNoRows(err) {
				return uuid.Nil, errBadOneTimeToken
			}
			return uuid.Nil, err
		}

		var epoch int
		if err := tx.QueryRow(ctx, `
			update users
			   set password_hash = $2,
			       email_verified_at = coalesce(email_verified_at, now()),
			       token_epoch = token_epoch + 1
			 where id = $1
			returning token_epoch`, uid, hash).Scan(&epoch); err != nil {
			return uuid.Nil, err
		}
		if _, err := tx.Exec(ctx, `
			update refresh_tokens set revoked_at = now()
			 where user_id = $1 and revoked_at is null`, uid); err != nil {
			return uuid.Nil, err
		}
		// Burn any other outstanding reset tokens for this user.
		if _, err := tx.Exec(ctx, `
			update one_time_tokens set used_at = now()
			 where user_id = $1 and purpose = 'password_reset' and used_at is null`, uid); err != nil {
			return uuid.Nil, err
		}
		s.cacheEpoch(ctx, uid, epoch)
		return uid, nil
	})
	if err != nil {
		return err
	}
	slog.InfoContext(ctx, "password_reset_completed", "user_id", userID)
	return nil
}

func (s *Store) mintOneTimeToken(ctx context.Context, userID uuid.UUID, purpose string, ttl time.Duration) (string, error) {
	token, err := web.NewOpaqueToken()
	if err != nil {
		return "", web.Internal(err)
	}
	if _, err := s.pool.Exec(ctx, `
		insert into one_time_tokens (user_id, purpose, token_hash, expires_at)
		values ($1, $2::otp_purpose, $3, now() + make_interval(secs => $4))`,
		userID, purpose, web.HashToken(token), ttl.Seconds()); err != nil {
		return "", err
	}
	return token, nil
}

// ---------------------------------------------------------------------------
// Me
// ---------------------------------------------------------------------------

// Me builds the session probe payload. orgID may be uuid.Nil for an OAuth user
// who has not completed onboarding: organization is then null and role is "".
func (s *Store) Me(ctx context.Context, userID, orgID uuid.UUID) (*MeResponse, error) {
	u, err := s.userByID(ctx, userID)
	if err != nil {
		if db.IsNoRows(err) {
			return nil, web.Unauthenticated("Your session has expired.")
		}
		return nil, err
	}
	orgs, err := s.listOrganizations(ctx, userID)
	if err != nil {
		return nil, err
	}

	out := &MeResponse{
		User: UserDTO{
			ID: u.ID, Email: u.Email, FullName: u.FullName,
			EmailVerified: u.EmailVerifiedAt != nil, AvatarURL: u.AvatarURL,
		},
		Organizations: orgs,
		Subscription: SubscriptionDTO{
			Plan: string(plan.CodeFree), Status: "active", Purchasable: Purchasable,
		},
		// An OAuth user who has not completed onboarding (orgID == uuid.Nil)
		// still gets the full map, at the shipped defaults. Never null, never
		// {} — the client types the field as required and its nav filter fails
		// closed, so a missing map would hide the whole menu.
		Features: feature.Defaults(),
	}
	if orgID == uuid.Nil {
		return out, nil
	}

	type orgData struct {
		org          OrgDTO
		sub          SubscriptionDTO
		pastDueSince *time.Time
		role         string
		flags        []byte
	}
	data, err := db.WithTenantTxAs(ctx, s.pool, orgID, userID, func(tx pgx.Tx) (orgData, error) {
		var d orgData
		err := tx.QueryRow(ctx, `
			select o.id, o.name, o.slug::text, o.logo_url,
			       coalesce(s.plan::text, 'free'), coalesce(s.status::text, 'active'),
			       s.current_period_end, s.past_due_since,
			       resolve_membership($2::uuid, $1::uuid)::text,
			       `+feature.ResolveColumn+`
			  from organizations o
			  left join subscriptions s on s.organization_id = o.id
			 where o.id = $1::uuid`, orgID, userID).
			Scan(&d.org.ID, &d.org.Name, &d.org.Slug, &d.org.LogoURL,
				&d.sub.Plan, &d.sub.Status, &d.sub.CurrentPeriodEnd, &d.pastDueSince,
				&d.role, &d.flags)
		return d, err
	})
	if err != nil {
		if db.IsNoRows(err) {
			return out, nil
		}
		return nil, err
	}
	out.Organization = &data.org
	out.Subscription = data.sub
	out.Subscription.Purchasable = Purchasable
	if data.sub.Status == "past_due" && data.pastDueSince != nil {
		grace := PastDueGrace
		if grace <= 0 {
			grace = 7 * 24 * time.Hour
		}
		endsAt := data.pastDueSince.Add(grace)
		out.Subscription.GraceEndsAt = &endsAt
	}
	out.Role = web.Role(data.role)
	overrides, err := feature.DecodeOverrides(data.flags)
	if err != nil {
		return nil, err
	}
	out.Features = feature.Overlay(overrides)
	return out, nil
}

// ---------------------------------------------------------------------------
// Onboarding: create the first organization for an OAuth user
// ---------------------------------------------------------------------------

// CreateOrganization creates an organization for a user who has none yet and
// makes them its admin. Rejected when the user already has a membership.
func (s *Store) CreateOrganization(ctx context.Context, userID uuid.UUID, name string) (*OrgDTO, error) {
	orgs, err := s.listOrganizations(ctx, userID)
	if err != nil {
		return nil, err
	}
	if len(orgs) > 0 {
		return nil, web.Conflict("You already belong to an organization.",
			map[string]string{"issue": "already_member"})
	}

	orgID := mustUUIDv7()
	return db.WithTenantTxAs(ctx, s.pool, orgID, userID, func(tx pgx.Tx) (*OrgDTO, error) {
		org, err := insertOrganization(ctx, tx, orgID, name, Slugify(name))
		if err != nil {
			return nil, err
		}
		if _, err := tx.Exec(ctx, `
			insert into subscriptions (organization_id) values ($1)`, orgID); err != nil {
			return nil, err
		}
		if _, err := tx.Exec(ctx, `
			insert into memberships (organization_id, user_id, role)
			values ($1, $2, 'admin')`, orgID, userID); err != nil {
			return nil, err
		}
		return &org, nil
	})
}

// AcceptInvite joins an already-authenticated user to the inviting organization.
func (s *Store) AcceptInvite(ctx context.Context, userID uuid.UUID, rawToken string) (*OrgDTO, error) {
	u, err := s.userByID(ctx, userID)
	if err != nil {
		return nil, err
	}
	invite, err := s.findPendingInvite(ctx, u.Email, &rawToken)
	if err != nil {
		return nil, err
	}
	if invite == nil {
		return nil, web.Validation("That invitation link is invalid or has expired.",
			web.FieldIssue{Field: "token", Issue: "invalid_or_expired"})
	}

	return db.WithTenantTxAs(ctx, s.pool, invite.OrgID, userID, func(tx pgx.Tx) (*OrgDTO, error) {
		// Claim the invitation BEFORE the quota check: a pending invitation
		// occupies a seat, so consuming it first is what stops a legitimate
		// acceptance 402ing on a full-but-legal organization. See Signup.
		var accepted *bool
		if err := tx.QueryRow(ctx, `select accept_invitation($1)`, invite.ID).Scan(&accepted); err != nil {
			return nil, err
		}
		if accepted == nil || !*accepted {
			return nil, web.Conflict("That invitation is no longer valid.",
				map[string]string{"issue": "invalid_or_expired"})
		}
		if err := plan.CheckLimit(ctx, tx, plan.ResourceUsers); err != nil {
			return nil, err
		}
		if _, err := tx.Exec(ctx, `
			insert into memberships (organization_id, user_id, role) values ($1, $2, $3)
			on conflict (organization_id, user_id) do nothing`,
			invite.OrgID, userID, string(invite.Role)); err != nil {
			return nil, err
		}
		var org OrgDTO
		if err := tx.QueryRow(ctx, `
			select id, name, slug::text, logo_url from organizations where id = $1`, invite.OrgID).
			Scan(&org.ID, &org.Name, &org.Slug, &org.LogoURL); err != nil {
			return nil, err
		}
		return &org, nil
	})
}

// ---------------------------------------------------------------------------
// Maintenance
// ---------------------------------------------------------------------------

// PurgeExpired deletes expired refresh and one-time tokens. Run nightly from
// the worker.
func (s *Store) PurgeExpired(ctx context.Context) (int64, error) {
	var total int64
	for _, q := range []string{
		`delete from refresh_tokens where expires_at < now() - interval '7 days'`,
		`delete from one_time_tokens where expires_at < now() - interval '7 days'`,
	} {
		tag, err := s.pool.Exec(ctx, q)
		if err != nil {
			return total, err
		}
		total += tag.RowsAffected()
	}
	return total, nil
}

// ---------------------------------------------------------------------------
// helpers
// ---------------------------------------------------------------------------

func mustUUIDv7() uuid.UUID {
	id, err := uuid.NewV7()
	if err != nil {
		return uuid.New()
	}
	return id
}

func nullUUID(id uuid.UUID) any {
	if id == uuid.Nil {
		return nil
	}
	return id
}

func truncate(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n]
}

// MeImpersonated builds the session payload for a request travelling the
// IMPERSONATION path: a platform admin acting inside one organization through
// the ordinary tenant routes.
//
// There is no users row and no memberships row for a platform admin — putting
// one there would make the two identity stores meet — so the ordinary Me would
// 401 on its user lookup and the tenant shell could not render at all.
//
// What it returns is deliberately narrow: the ONE organization the impersonation
// row names, the admin's email as the user identity, and web.RoleAdmin from the
// impersonation grant. The MeResponse SHAPE is unchanged; the truthful signal
// that this is a support session is the X-Impersonation-Session header that
// web.AuthenticateWith sets on every response, plus the tenant's own
// activity_logs attribution.
func (s *Store) MeImpersonated(ctx context.Context, orgID uuid.UUID, adminEmail string) (*MeResponse, error) {
	out := &MeResponse{
		User: UserDTO{
			Email: adminEmail, FullName: adminEmail, EmailVerified: true,
		},
		Organizations: []OrgSummary{},
		Subscription: SubscriptionDTO{
			Plan: string(plan.CodeFree), Status: "active", Purchasable: Purchasable,
		},
		Features: feature.Defaults(),
		Role:     web.RoleAdmin,
	}

	type orgData struct {
		org          OrgDTO
		sub          SubscriptionDTO
		pastDueSince *time.Time
		flags        []byte
	}
	data, err := db.WithTenantTxAs(ctx, s.pool, orgID, uuid.Nil, func(tx pgx.Tx) (orgData, error) {
		var d orgData
		err := tx.QueryRow(ctx, `
			select o.id, o.name, o.slug::text, o.logo_url,
			       coalesce(s.plan::text, 'free'), coalesce(s.status::text, 'active'),
			       s.current_period_end, s.past_due_since,
			       `+feature.ResolveColumn+`
			  from organizations o
			  left join subscriptions s on s.organization_id = o.id
			 where o.id = $1::uuid`, orgID).
			Scan(&d.org.ID, &d.org.Name, &d.org.Slug, &d.org.LogoURL,
				&d.sub.Plan, &d.sub.Status, &d.sub.CurrentPeriodEnd, &d.pastDueSince, &d.flags)
		return d, err
	})
	if err != nil {
		if db.IsNoRows(err) {
			return out, nil
		}
		return nil, err
	}
	out.Organization = &data.org
	out.Subscription = data.sub
	out.Subscription.Purchasable = Purchasable
	if data.sub.Status == "past_due" && data.pastDueSince != nil {
		grace := PastDueGrace
		if grace <= 0 {
			grace = 7 * 24 * time.Hour
		}
		endsAt := data.pastDueSince.Add(grace)
		out.Subscription.GraceEndsAt = &endsAt
	}
	overrides, err := feature.DecodeOverrides(data.flags)
	if err != nil {
		return nil, err
	}
	out.Features = feature.Overlay(overrides)
	return out, nil
}
