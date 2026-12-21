package internal

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"

	waystationv2 "waystation.dev/protocol/gen/go/waystation/v2"
)

var (
	ErrNotFound        = errors.New("not found")
	ErrUnauthorized    = errors.New("unauthorized")
	ErrForbidden       = errors.New("forbidden")
	ErrConflict        = errors.New("conflict")
	ErrRateLimited     = errors.New("rate limited")
	ErrAlreadyVerified = errors.New("already verified")
	ErrInvalidState    = errors.New("invalid state")
	// ErrInvalidCursor is returned when a list endpoint's opaque pagination
	// cursor cannot be decoded or is missing its sort boundary.
	ErrInvalidCursor = errors.New("invalid cursor")
	// ErrRegistrationCodeInvalid is returned when an invite code is unknown,
	// expired or already consumed.
	ErrRegistrationCodeInvalid = errors.New("registration code is invalid")
	// ErrRegistrationClosed is returned once the configured account cap is hit.
	ErrRegistrationClosed = errors.New("registration is closed")
)

type Store struct {
	pool *pgxpool.Pool
	// eventRetainTurns is the number of newest complete turns kept in
	// PostgreSQL per session. 0 disables turn eviction.
	eventRetainTurns int
	// seqBase is the first seq of a session log. The server sets it to
	// sessionSeqBase; tests keep 0 so legacy assertions stay 1-based.
	seqBase int64
	// sessionLocks orders session-log writes and their broadcasts per session.
	// It is a keyed, reference-counted registry (not a fixed stripe table) so
	// unrelated sessions never contend and idle entries are reclaimed.
	sessionLocks sessionWriteLockRegistry
	// coverageForHook is a test-only fault injector for coverage reloads. It is
	// nil in production.
	coverageForHook func(sessionID string) error
}

func NewStore(pool *pgxpool.Pool) *Store {
	return &Store{pool: pool, eventRetainTurns: 2}
}
func (s *Store) Pool() *pgxpool.Pool { return s.pool }

// SetEventRetainTurns configures the per-session window size. It must be called
// before the server starts serving traffic.
func (s *Store) SetEventRetainTurns(turns int) {
	if turns < 0 {
		turns = 0
	}
	s.eventRetainTurns = turns
}

// SetSeqBase configures the first seq of a new session log. Production uses
// sessionSeqBase so history pages can be numbered below the live window.
func (s *Store) SetSeqBase(base int64) {
	if base < 0 {
		base = 0
	}
	s.seqBase = base
}

func newID() string { return uuid.Must(uuid.NewV7()).String() }

func (s *Store) CreateUser(ctx context.Context, email, passwordHash, displayName string) (User, error) {
	u := User{ID: newID(), Email: strings.ToLower(strings.TrimSpace(email)), PasswordHash: passwordHash, DisplayName: displayName, CreatedAt: time.Now().UTC()}
	_, err := s.pool.Exec(ctx, `INSERT INTO users(id,email,password_hash,display_name) VALUES($1,$2,$3,$4)`, u.ID, u.Email, u.PasswordHash, u.DisplayName)
	if err != nil {
		if strings.Contains(err.Error(), "users_email_lower_idx") || strings.Contains(err.Error(), "duplicate key") {
			return User{}, ErrConflict
		}
		return User{}, err
	}
	return u, nil
}

// CountUsers reports how many active accounts exist.
func (s *Store) CountUsers(ctx context.Context) (int, error) {
	var count int
	err := s.pool.QueryRow(ctx, `SELECT count(*) FROM users WHERE status='active'`).Scan(&count)
	return count, err
}

// CreateUserWithCode creates an email/password account and, when codeHash is
// not empty, consumes the matching single-use registration code in the same
// transaction. maxUsers > 0 also enforces the account cap under an advisory
// lock so concurrent registrations cannot overshoot it.
func (s *Store) CreateUserWithCode(ctx context.Context, email, passwordHash, displayName, codeHash string, maxUsers int) (User, error) {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return User{}, err
	}
	defer tx.Rollback(ctx)

	if maxUsers > 0 || codeHash != "" {
		if _, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtext('waystation:registration'))`); err != nil {
			return User{}, err
		}
	}
	if maxUsers > 0 {
		var count int
		if err := tx.QueryRow(ctx, `SELECT count(*) FROM users WHERE status='active'`).Scan(&count); err != nil {
			return User{}, err
		}
		if count >= maxUsers {
			return User{}, ErrRegistrationClosed
		}
	}
	if codeHash != "" {
		tag, err := tx.Exec(ctx, `UPDATE registration_codes SET used_at=now()
			WHERE code_hash=$1 AND used_at IS NULL AND (expires_at IS NULL OR expires_at>now())`, codeHash)
		if err != nil {
			return User{}, err
		}
		if tag.RowsAffected() == 0 {
			return User{}, ErrRegistrationCodeInvalid
		}
	}

	u := User{ID: newID(), Email: strings.ToLower(strings.TrimSpace(email)), PasswordHash: passwordHash, DisplayName: displayName, CreatedAt: time.Now().UTC()}
	if _, err := tx.Exec(ctx, `INSERT INTO users(id,email,password_hash,display_name) VALUES($1,$2,$3,$4)`, u.ID, u.Email, u.PasswordHash, u.DisplayName); err != nil {
		if strings.Contains(err.Error(), "users_email_lower_idx") || strings.Contains(err.Error(), "duplicate key") {
			return User{}, ErrConflict
		}
		return User{}, err
	}
	if codeHash != "" {
		if _, err := tx.Exec(ctx, `UPDATE registration_codes SET used_by=$2 WHERE code_hash=$1`, codeHash, u.ID); err != nil {
			return User{}, err
		}
	}
	if err := tx.Commit(ctx); err != nil {
		return User{}, err
	}
	return u, nil
}

// CreateRegistrationCode stores the hash of an invite code and returns its id.
func (s *Store) CreateRegistrationCode(ctx context.Context, codeHash, note string, expiresAt *time.Time) (string, error) {
	id := newID()
	_, err := s.pool.Exec(ctx, `INSERT INTO registration_codes(id,code_hash,note,expires_at) VALUES($1,$2,$3,$4)`, id, codeHash, note, expiresAt)
	return id, err
}

// RegistrationCode is the operator-facing view of a minted invite code.
type RegistrationCode struct {
	ID        string
	Note      string
	CreatedAt time.Time
	ExpiresAt *time.Time
	UsedAt    *time.Time
}

func (s *Store) ListRegistrationCodes(ctx context.Context, limit int) ([]RegistrationCode, error) {
	if limit <= 0 || limit > 500 {
		limit = 100
	}
	rows, err := s.pool.Query(ctx, `SELECT id,note,created_at,expires_at,used_at FROM registration_codes ORDER BY created_at DESC LIMIT $1`, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make([]RegistrationCode, 0, limit)
	for rows.Next() {
		var c RegistrationCode
		if err := rows.Scan(&c.ID, &c.Note, &c.CreatedAt, &c.ExpiresAt, &c.UsedAt); err != nil {
			return nil, err
		}
		out = append(out, c)
	}
	return out, rows.Err()
}

func scanUser(row pgx.Row) (User, error) {
	var u User
	var verified *time.Time
	if err := row.Scan(&u.ID, &u.Email, &u.PasswordHash, &u.DisplayName, &verified, &u.CreatedAt); err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return User{}, ErrNotFound
		}
		return User{}, err
	}
	u.EmailVerifiedAt = verified
	return u, nil
}

func (s *Store) GetUserByEmail(ctx context.Context, email string) (User, error) {
	return scanUser(s.pool.QueryRow(ctx, `SELECT id,email,COALESCE(password_hash,''),display_name,email_verified_at,created_at FROM users WHERE lower(email)=lower($1) AND status='active'`, strings.TrimSpace(email)))
}

func (s *Store) GetUserByID(ctx context.Context, id string) (User, error) {
	return scanUser(s.pool.QueryRow(ctx, `SELECT id,email,COALESCE(password_hash,''),display_name,email_verified_at,created_at FROM users WHERE id=$1 AND status='active'`, id))
}

// UserLocale returns the persisted UI language, or "" when the account has
// not chosen one yet.
func (s *Store) UserLocale(ctx context.Context, userID string) (string, error) {
	var locale string
	err := s.pool.QueryRow(ctx, `SELECT COALESCE(locale,'') FROM users WHERE id=$1 AND status='active'`, userID).Scan(&locale)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", ErrNotFound
	}
	return locale, err
}

func (s *Store) SetUserLocale(ctx context.Context, userID, locale string) error {
	tag, err := s.pool.Exec(ctx, `UPDATE users SET locale=$2 WHERE id=$1 AND status='active'`, userID, locale)
	if err != nil {
		return err
	}
	if tag.RowsAffected() == 0 {
		return ErrNotFound
	}
	return nil
}

func (s *Store) GetOAuthUser(ctx context.Context, provider, subject string) (User, error) {
	var userID string
	err := s.pool.QueryRow(ctx, `SELECT user_id FROM oauth_identities WHERE provider=$1 AND subject=$2`, provider, subject).Scan(&userID)
	if errors.Is(err, pgx.ErrNoRows) {
		return User{}, ErrNotFound
	}
	if err != nil {
		return User{}, err
	}
	return s.GetUserByID(ctx, userID)
}

// ResolveOAuthLogin maps an OIDC identity to a local user without silently
// linking an existing account. When the verified email already belongs to a
// user, the caller must obtain explicit confirmation from that account.
func (s *Store) ResolveOAuthLogin(ctx context.Context, provider, subject, email, displayName string) (OAuthLogin, error) {
	email = strings.ToLower(strings.TrimSpace(email))
	if user, err := s.GetOAuthUser(ctx, provider, subject); err == nil {
		if user.EmailVerifiedAt == nil {
			verifiedAt, err := s.markEmailVerified(ctx, user.ID)
			if err != nil {
				return OAuthLogin{}, err
			}
			user.EmailVerifiedAt = &verifiedAt
		}
		return OAuthLogin{User: user}, nil
	} else if !errors.Is(err, ErrNotFound) {
		return OAuthLogin{}, err
	}
	if user, err := s.GetUserByEmail(ctx, email); err == nil {
		return OAuthLogin{User: user, LinkRequired: true}, nil
	} else if !errors.Is(err, ErrNotFound) {
		return OAuthLogin{}, err
	}

	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return OAuthLogin{}, err
	}
	defer tx.Rollback(ctx)

	var existingUserID string
	err = tx.QueryRow(ctx, `SELECT user_id FROM oauth_identities WHERE provider=$1 AND subject=$2`, provider, subject).Scan(&existingUserID)
	if err == nil {
		user, err := scanUser(tx.QueryRow(ctx, `SELECT id,email,COALESCE(password_hash,''),display_name,email_verified_at,created_at FROM users WHERE id=$1 AND status='active'`, existingUserID))
		if err != nil {
			return OAuthLogin{}, err
		}
		if user.EmailVerifiedAt == nil {
			verifiedAt, err := markEmailVerifiedTx(ctx, tx, user.ID)
			if err != nil {
				return OAuthLogin{}, err
			}
			user.EmailVerifiedAt = &verifiedAt
		}
		if err := tx.Commit(ctx); err != nil {
			return OAuthLogin{}, err
		}
		return OAuthLogin{User: user}, nil
	}
	if !errors.Is(err, pgx.ErrNoRows) {
		return OAuthLogin{}, err
	}

	user, err := scanUser(tx.QueryRow(ctx, `SELECT id,email,COALESCE(password_hash,''),display_name,email_verified_at,created_at FROM users WHERE lower(email)=lower($1) AND status='active'`, email))
	if err == nil {
		if err := tx.Commit(ctx); err != nil {
			return OAuthLogin{}, err
		}
		return OAuthLogin{User: user, LinkRequired: true}, nil
	}
	if !errors.Is(err, ErrNotFound) {
		return OAuthLogin{}, err
	}

	if strings.TrimSpace(displayName) == "" {
		displayName = strings.Split(email, "@")[0]
	}
	now := time.Now().UTC()
	user = User{ID: newID(), Email: email, DisplayName: displayName, EmailVerifiedAt: &now, CreatedAt: now}
	if _, err := tx.Exec(ctx, `INSERT INTO users(id,email,display_name,email_verified_at) VALUES($1,$2,$3,now())`, user.ID, user.Email, user.DisplayName); err != nil {
		if isUniqueViolation(err) {
			return OAuthLogin{}, ErrConflict
		}
		return OAuthLogin{}, err
	}
	if _, err := tx.Exec(ctx, `INSERT INTO oauth_identities(id,user_id,provider,subject,email) VALUES($1,$2,$3,$4,$5)`, newID(), user.ID, provider, subject, email); err != nil {
		if isUniqueViolation(err) {
			return OAuthLogin{}, ErrConflict
		}
		return OAuthLogin{}, err
	}
	if err := tx.Commit(ctx); err != nil {
		return OAuthLogin{}, err
	}
	return OAuthLogin{User: user}, nil
}

func (s *Store) CreateOAuthLinkChallenge(ctx context.Context, userID, provider, subject, email string, ttl time.Duration) (string, error) {
	token, err := RandomToken(32)
	if err != nil {
		return "", err
	}
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return "", err
	}
	defer tx.Rollback(ctx)
	if _, err := tx.Exec(ctx, `UPDATE oauth_link_challenges SET consumed_at=now()
		WHERE user_id=$1 AND provider=$2 AND subject=$3 AND consumed_at IS NULL`, userID, provider, subject); err != nil {
		return "", err
	}
	if _, err := tx.Exec(ctx, `INSERT INTO oauth_link_challenges(id,user_id,provider,subject,email,token_hash,expires_at)
		VALUES($1,$2,$3,$4,$5,$6,now()+$7::interval)`,
		newID(), userID, provider, subject, strings.ToLower(strings.TrimSpace(email)), HashToken(token), fmt.Sprintf("%d seconds", int(ttl.Seconds()))); err != nil {
		return "", err
	}
	if err := tx.Commit(ctx); err != nil {
		return "", err
	}
	return token, nil
}

// OAuthLinkChallenge is a pending "link this provider identity to the
// signed-in account" confirmation.
type OAuthLinkChallenge struct {
	UserID   string
	Provider string
	Email    string
}

// PeekOAuthLinkChallenge reads a pending challenge without consuming it, so the
// confirmation page can show which provider account is about to be linked.
func (s *Store) PeekOAuthLinkChallenge(ctx context.Context, rawToken string) (OAuthLinkChallenge, error) {
	if strings.TrimSpace(rawToken) == "" {
		return OAuthLinkChallenge{}, ErrNotFound
	}
	var challenge OAuthLinkChallenge
	var expired bool
	var consumedAt *time.Time
	err := s.pool.QueryRow(ctx, `SELECT user_id, provider, email, expires_at<=now(), consumed_at
		FROM oauth_link_challenges WHERE token_hash=$1`, HashToken(rawToken)).
		Scan(&challenge.UserID, &challenge.Provider, &challenge.Email, &expired, &consumedAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return OAuthLinkChallenge{}, ErrNotFound
	}
	if err != nil {
		return OAuthLinkChallenge{}, err
	}
	if expired || consumedAt != nil {
		return OAuthLinkChallenge{}, ErrNotFound
	}
	return challenge, nil
}

// ConfirmOAuthLink consumes a challenge after the current user proves control
// of the existing account. The challenge is bound to the provider subject and
// can never be used to link a different identity.
func (s *Store) ConfirmOAuthLink(ctx context.Context, rawToken, userID string) (User, error) {
	if strings.TrimSpace(rawToken) == "" {
		return User{}, ErrUnauthorized
	}
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return User{}, err
	}
	defer tx.Rollback(ctx)

	var challengeID, ownerID, provider, subject, challengeEmail string
	var expired bool
	var consumedAt *time.Time
	err = tx.QueryRow(ctx, `SELECT id,user_id,provider,subject,email,expires_at<=now(),consumed_at
		FROM oauth_link_challenges WHERE token_hash=$1 FOR UPDATE`, HashToken(rawToken)).
		Scan(&challengeID, &ownerID, &provider, &subject, &challengeEmail, &expired, &consumedAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return User{}, ErrUnauthorized
	}
	if err != nil {
		return User{}, err
	}
	if consumedAt != nil || expired {
		return User{}, ErrUnauthorized
	}
	if ownerID != userID {
		return User{}, ErrForbidden
	}

	user, err := scanUser(tx.QueryRow(ctx, `SELECT id,email,COALESCE(password_hash,''),display_name,email_verified_at,created_at FROM users WHERE id=$1 AND status='active'`, userID))
	if errors.Is(err, ErrNotFound) {
		return User{}, ErrUnauthorized
	}
	if err != nil {
		return User{}, err
	}
	if !strings.EqualFold(user.Email, challengeEmail) {
		return User{}, ErrConflict
	}

	var linkedUserID string
	err = tx.QueryRow(ctx, `SELECT user_id FROM oauth_identities WHERE provider=$1 AND subject=$2`, provider, subject).Scan(&linkedUserID)
	switch {
	case err == nil:
		if linkedUserID != userID {
			return User{}, ErrConflict
		}
	case errors.Is(err, pgx.ErrNoRows):
		if _, err := tx.Exec(ctx, `INSERT INTO oauth_identities(id,user_id,provider,subject,email) VALUES($1,$2,$3,$4,$5)`, newID(), userID, provider, subject, challengeEmail); err != nil {
			if isUniqueViolation(err) {
				return User{}, ErrConflict
			}
			return User{}, err
		}
	default:
		return User{}, err
	}
	verifiedAt, err := markEmailVerifiedTx(ctx, tx, userID)
	if err != nil {
		return User{}, err
	}
	user.EmailVerifiedAt = &verifiedAt
	if _, err := tx.Exec(ctx, `UPDATE oauth_link_challenges SET consumed_at=now() WHERE id=$1 AND consumed_at IS NULL`, challengeID); err != nil {
		return User{}, err
	}
	if err := tx.Commit(ctx); err != nil {
		return User{}, err
	}
	return user, nil
}

func isUniqueViolation(err error) bool {
	var pgErr *pgconn.PgError
	return errors.As(err, &pgErr) && pgErr.Code == "23505"
}

func (s *Store) markEmailVerified(ctx context.Context, userID string) (time.Time, error) {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return time.Time{}, err
	}
	defer tx.Rollback(ctx)
	verifiedAt, err := markEmailVerifiedTx(ctx, tx, userID)
	if err != nil {
		return time.Time{}, err
	}
	if err := tx.Commit(ctx); err != nil {
		return time.Time{}, err
	}
	return verifiedAt, nil
}

// MarkEmailVerified marks an account verified without an email link. Used by
// self-hosted deployments that run without SMTP (email verification disabled).
func (s *Store) MarkEmailVerified(ctx context.Context, userID string) (time.Time, error) {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return time.Time{}, err
	}
	defer tx.Rollback(ctx)
	verifiedAt, err := markEmailVerifiedTx(ctx, tx, userID)
	if err != nil {
		return time.Time{}, err
	}
	if err := tx.Commit(ctx); err != nil {
		return time.Time{}, err
	}
	return verifiedAt, nil
}

func markEmailVerifiedTx(ctx context.Context, tx pgx.Tx, userID string) (time.Time, error) {
	var verifiedAt time.Time
	err := tx.QueryRow(ctx, `UPDATE users SET email_verified_at=COALESCE(email_verified_at,now()),updated_at=now()
		WHERE id=$1 AND status='active' RETURNING email_verified_at`, userID).Scan(&verifiedAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return time.Time{}, ErrNotFound
	}
	return verifiedAt, err
}

// CreateEmailVerification invalidates older outstanding links and returns a
// one-time token. Only its SHA-256 hash is stored. The user row lock also
// serializes resend attempts so the cooldown cannot be bypassed concurrently.
func (s *Store) CreateEmailVerification(ctx context.Context, userID string, ttl, cooldown time.Duration) (string, error) {
	if ttl <= 0 || cooldown < 0 {
		return "", errors.New("email verification TTL and cooldown are invalid")
	}
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return "", err
	}
	defer tx.Rollback(ctx)

	var verifiedAt *time.Time
	err = tx.QueryRow(ctx, `SELECT email_verified_at FROM users WHERE id=$1 AND status='active' FOR UPDATE`, userID).Scan(&verifiedAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", ErrUnauthorized
	}
	if err != nil {
		return "", err
	}
	if verifiedAt != nil {
		return "", ErrAlreadyVerified
	}

	var coolingDown bool
	err = tx.QueryRow(ctx, `SELECT created_at + $2::interval > now()
		FROM email_verifications WHERE user_id=$1 ORDER BY created_at DESC LIMIT 1`,
		userID, fmt.Sprintf("%d seconds", int(cooldown.Seconds()))).Scan(&coolingDown)
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return "", err
	}
	if coolingDown {
		return "", ErrRateLimited
	}
	if _, err := tx.Exec(ctx, `UPDATE email_verifications SET consumed_at=now()
		WHERE user_id=$1 AND consumed_at IS NULL`, userID); err != nil {
		return "", err
	}

	token, err := RandomToken(32)
	if err != nil {
		return "", err
	}
	if _, err := tx.Exec(ctx, `INSERT INTO email_verifications(id,user_id,token_hash,expires_at)
		VALUES($1,$2,$3,now()+$4::interval)`,
		newID(), userID, HashToken(token), fmt.Sprintf("%d seconds", int(ttl.Seconds()))); err != nil {
		return "", err
	}
	if err := tx.Commit(ctx); err != nil {
		return "", err
	}
	return token, nil
}

// VerifyEmail consumes a one-time link and marks the account verified in one
// transaction. All other outstanding verification links for the user are
// consumed at the same time.
// VerifyEmail consumes an email verification token.
func (s *Store) VerifyEmail(ctx context.Context, rawToken string) error {
	_, err := s.VerifyEmailUser(ctx, rawToken)
	return err
}

// VerifyEmailUser consumes an email verification token and returns the
// verified user's id so callers can audit the event.
func (s *Store) VerifyEmailUser(ctx context.Context, rawToken string) (string, error) {
	if strings.TrimSpace(rawToken) == "" {
		return "", ErrUnauthorized
	}
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return "", err
	}
	defer tx.Rollback(ctx)

	// Keep the same user -> verification lock order as resend. Taking the
	// verification row first here could deadlock with a concurrent resend.
	var userID string
	err = tx.QueryRow(ctx, `SELECT user_id FROM email_verifications WHERE token_hash=$1`, HashToken(rawToken)).Scan(&userID)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", ErrUnauthorized
	}
	if err != nil {
		return "", err
	}
	var lockedUserID string
	err = tx.QueryRow(ctx, `SELECT id FROM users WHERE id=$1 AND status='active' FOR UPDATE`, userID).Scan(&lockedUserID)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", ErrUnauthorized
	}
	if err != nil {
		return "", err
	}

	var expired bool
	var consumedAt *time.Time
	err = tx.QueryRow(ctx, `SELECT expires_at<=now(),consumed_at
		FROM email_verifications WHERE token_hash=$1 FOR UPDATE`, HashToken(rawToken)).
		Scan(&expired, &consumedAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", ErrUnauthorized
	}
	if err != nil {
		return "", err
	}
	if consumedAt != nil || expired {
		return "", ErrUnauthorized
	}

	if _, err := markEmailVerifiedTx(ctx, tx, lockedUserID); err != nil {
		if errors.Is(err, ErrNotFound) {
			return "", ErrUnauthorized
		}
		return "", err
	}
	if _, err := tx.Exec(ctx, `UPDATE email_verifications SET consumed_at=now()
		WHERE user_id=$1 AND consumed_at IS NULL`, userID); err != nil {
		return "", err
	}
	if err := tx.Commit(ctx); err != nil {
		return "", err
	}
	return lockedUserID, nil
}

func (s *Store) DiscardEmailVerification(ctx context.Context, rawToken string) error {
	if strings.TrimSpace(rawToken) == "" {
		return nil
	}
	_, err := s.pool.Exec(ctx, `DELETE FROM email_verifications WHERE token_hash=$1 AND consumed_at IS NULL`, HashToken(rawToken))
	return err
}

func (s *Store) CreateRefreshToken(ctx context.Context, userID, deviceID string, ttl time.Duration) (string, error) {
	token, err := RandomToken(32)
	if err != nil {
		return "", err
	}
	_, err = s.pool.Exec(ctx, `INSERT INTO auth_refresh_tokens(id,user_id,device_id,token_hash,family_id,expires_at)
		VALUES($1,$2,$3,$4,$5,now()+$6::interval)`,
		newID(), userID, deviceID, HashToken(token), newID(), fmt.Sprintf("%d seconds", int(ttl.Seconds())))
	if err != nil {
		return "", err
	}
	return token, nil
}

// RotateRefreshToken atomically consumes a refresh token and issues its
// successor. A revoked token reused within the grace window is accepted as a
// concurrent multi-tab refresh when the family still has an active token;
// reuse outside the grace window (or with no active family member) is treated
// as replay and revokes the whole family.
func (s *Store) RotateRefreshToken(ctx context.Context, rawToken string, ttl, grace time.Duration) (RefreshRotation, error) {
	if strings.TrimSpace(rawToken) == "" {
		return RefreshRotation{}, ErrUnauthorized
	}
	tokenHash := HashToken(rawToken)
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return RefreshRotation{}, err
	}
	defer tx.Rollback(ctx)

	// Resolve the family before taking its advisory lock. All mutations for a
	// family take the same advisory lock, which serializes rotation, replay
	// revocation, and logout even when a new token row is being inserted.
	var familyID string
	err = tx.QueryRow(ctx, `SELECT family_id FROM auth_refresh_tokens WHERE token_hash=$1`, tokenHash).Scan(&familyID)
	if errors.Is(err, pgx.ErrNoRows) {
		return RefreshRotation{}, ErrUnauthorized
	}
	if err != nil {
		return RefreshRotation{}, err
	}
	if err := lockRefreshFamily(ctx, tx, familyID); err != nil {
		return RefreshRotation{}, err
	}

	var oldID, userID, deviceID, status string
	var expired, inGrace, hasActiveSibling bool
	var revokedAt, deviceRevokedAt *time.Time
	err = tx.QueryRow(ctx, `SELECT t.id,t.user_id,t.device_id,u.status,
			t.expires_at<=now(),
			t.revoked_at,
			(t.revoked_at IS NOT NULL AND t.revoked_at >= now() - $2::interval) AS in_grace,
			EXISTS(SELECT 1 FROM auth_refresh_tokens sibling
				WHERE sibling.family_id=t.family_id AND sibling.revoked_at IS NULL AND sibling.expires_at>now()) AS has_active_sibling,
			d.revoked_at
		FROM auth_refresh_tokens t
		JOIN users u ON u.id=t.user_id
		JOIN devices d ON d.id=t.device_id AND d.user_id=t.user_id
		WHERE t.token_hash=$1
		FOR UPDATE OF t`, tokenHash, durationInterval(grace)).
		Scan(&oldID, &userID, &deviceID, &status, &expired, &revokedAt, &inGrace, &hasActiveSibling, &deviceRevokedAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return RefreshRotation{}, ErrUnauthorized
	}
	if err != nil {
		return RefreshRotation{}, err
	}
	if status != "active" || deviceRevokedAt != nil {
		if err := revokeRefreshFamilyTx(ctx, tx, familyID); err != nil {
			return RefreshRotation{}, err
		}
		if err := tx.Commit(ctx); err != nil {
			return RefreshRotation{}, err
		}
		return RefreshRotation{}, ErrUnauthorized
	}

	if revokedAt != nil {
		// Zero disables grace, even when two transactions use the same database
		// timestamp or this transaction began before the family lock was released.
		if grace <= 0 || !inGrace || !hasActiveSibling {
			// Replay (or a family already revoked by logout/replay). The old
			// token is expired or outside its one-time grace window.
			if err := revokeRefreshFamilyTx(ctx, tx, familyID); err != nil {
				return RefreshRotation{}, err
			}
			if err := tx.Commit(ctx); err != nil {
				return RefreshRotation{}, err
			}
			return RefreshRotation{}, ErrUnauthorized
		}
		return s.insertRotatedRefreshToken(ctx, tx, oldID, userID, deviceID, familyID, ttl)
	}
	if expired {
		if err := revokeRefreshFamilyTx(ctx, tx, familyID); err != nil {
			return RefreshRotation{}, err
		}
		if err := tx.Commit(ctx); err != nil {
			return RefreshRotation{}, err
		}
		return RefreshRotation{}, ErrUnauthorized
	}

	newToken, err := RandomToken(32)
	if err != nil {
		return RefreshRotation{}, err
	}
	newTokenID := newID()
	updated, err := tx.Exec(ctx, `UPDATE auth_refresh_tokens SET revoked_at=now() WHERE id=$1 AND revoked_at IS NULL`, oldID)
	if err != nil {
		return RefreshRotation{}, err
	}
	if updated.RowsAffected() != 1 {
		return RefreshRotation{}, ErrUnauthorized
	}
	if _, err := tx.Exec(ctx, `INSERT INTO auth_refresh_tokens(id,user_id,device_id,token_hash,family_id,expires_at,rotated_from)
		VALUES($1,$2,$3,$4,$5,now()+$6::interval,$7)`,
		newTokenID, userID, deviceID, HashToken(newToken), familyID, durationInterval(ttl), oldID); err != nil {
		return RefreshRotation{}, err
	}
	if err := tx.Commit(ctx); err != nil {
		return RefreshRotation{}, err
	}
	return RefreshRotation{Token: newToken, UserID: userID, DeviceID: deviceID, FamilyID: familyID}, nil
}

// insertRotatedRefreshToken issues another active token in the same family
// for an in-grace concurrent refresh. The old token stays revoked.
func (s *Store) insertRotatedRefreshToken(ctx context.Context, tx pgx.Tx, oldID, userID, deviceID, familyID string, ttl time.Duration) (RefreshRotation, error) {
	newToken, err := RandomToken(32)
	if err != nil {
		return RefreshRotation{}, err
	}
	newTokenID := newID()
	if _, err := tx.Exec(ctx, `INSERT INTO auth_refresh_tokens(id,user_id,device_id,token_hash,family_id,expires_at,rotated_from)
		VALUES($1,$2,$3,$4,$5,now()+$6::interval,$7)`,
		newTokenID, userID, deviceID, HashToken(newToken), familyID, durationInterval(ttl), oldID); err != nil {
		return RefreshRotation{}, err
	}
	if err := tx.Commit(ctx); err != nil {
		return RefreshRotation{}, err
	}
	return RefreshRotation{Token: newToken, UserID: userID, DeviceID: deviceID, FamilyID: familyID}, nil
}

// RevokeRefreshFamily idempotently revokes every active token in the family
// identified by rawToken. The family advisory lock prevents a concurrent
// rotation from inserting a token after logout/replay revocation.
func (s *Store) RevokeRefreshFamily(ctx context.Context, rawToken string) error {
	if strings.TrimSpace(rawToken) == "" {
		return nil
	}
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx)
	var familyID string
	err = tx.QueryRow(ctx, `SELECT family_id FROM auth_refresh_tokens WHERE token_hash=$1`, HashToken(rawToken)).Scan(&familyID)
	if errors.Is(err, pgx.ErrNoRows) {
		return tx.Commit(ctx)
	}
	if err != nil {
		return err
	}
	if err := lockRefreshFamily(ctx, tx, familyID); err != nil {
		return err
	}
	_, err = tx.Exec(ctx, `UPDATE auth_refresh_tokens SET revoked_at=now() WHERE family_id=$1 AND revoked_at IS NULL`, familyID)
	if err != nil {
		return err
	}
	return tx.Commit(ctx)
}

// RefreshTokenOwner resolves the account that owns a refresh token, including
// already revoked or expired rows. It exists only for best-effort audit
// attribution (for example a logout whose access token has already expired).
func (s *Store) RefreshTokenOwner(ctx context.Context, rawToken string) (string, error) {
	if strings.TrimSpace(rawToken) == "" {
		return "", ErrNotFound
	}
	var userID string
	err := s.pool.QueryRow(ctx, `SELECT user_id FROM auth_refresh_tokens WHERE token_hash=$1`, HashToken(rawToken)).Scan(&userID)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", ErrNotFound
	}
	return userID, err
}

func lockRefreshFamily(ctx context.Context, tx pgx.Tx, familyID string) error {
	_, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtextextended($1, 0))`, familyID)
	return err
}

func revokeRefreshFamilyTx(ctx context.Context, tx pgx.Tx, familyID string) error {
	_, err := tx.Exec(ctx, `UPDATE auth_refresh_tokens SET revoked_at=now() WHERE family_id=$1 AND revoked_at IS NULL`, familyID)
	return err
}

// CleanupExpiredRefreshTokens deletes rows that expired longer than retention
// ago. Recently revoked rows are always kept for at least the grace window,
// even if they are expired, so an in-grace rotation can still be observed.
func (s *Store) CleanupExpiredRefreshTokens(ctx context.Context, retention, grace time.Duration) (int64, error) {
	if retention < 0 {
		retention = 0
	}
	tag, err := s.pool.Exec(ctx, `DELETE FROM auth_refresh_tokens
		WHERE expires_at < now() - $1::interval
		  AND (revoked_at IS NULL OR revoked_at < now() - $2::interval)`,
		durationInterval(retention), durationInterval(grace))
	if err != nil {
		return 0, err
	}
	return tag.RowsAffected(), nil
}

func durationInterval(value time.Duration) string {
	if value <= 0 {
		return "0 milliseconds"
	}
	millis := value.Milliseconds()
	if millis <= 0 {
		millis = 1
	}
	return fmt.Sprintf("%d milliseconds", millis)
}

func (s *Store) UpsertViewerDevice(ctx context.Context, userID, deviceID, name, platform string) (Device, error) {
	if deviceID == "" {
		deviceID = newID()
	}
	if name == "" {
		name = "Web"
	}
	if platform == "" {
		platform = "web"
	}
	_, err := s.pool.Exec(ctx, `INSERT INTO devices(id,user_id,name,platform,role) VALUES($1,$2,$3,$4,'viewer')
		ON CONFLICT(id) DO UPDATE SET name=EXCLUDED.name, platform=EXCLUDED.platform, updated_at=now()
		WHERE devices.user_id=EXCLUDED.user_id`, deviceID, userID, name, platform)
	if err != nil {
		return Device{}, err
	}
	return s.GetDevice(ctx, userID, deviceID)
}

func (s *Store) GetDevice(ctx context.Context, userID, deviceID string) (Device, error) {
	var d Device
	var last, revoked *time.Time
	err := s.pool.QueryRow(ctx, `SELECT id,user_id,name,hostname,platform,role,host_kind,last_seen_at,revoked_at FROM devices WHERE id=$1 AND user_id=$2`, deviceID, userID).
		Scan(&d.ID, &d.UserID, &d.Name, &d.Hostname, &d.Platform, &d.Role, &d.HostKind, &last, &revoked)
	if errors.Is(err, pgx.ErrNoRows) {
		return Device{}, ErrNotFound
	}
	d.LastSeenAt, d.RevokedAt = last, revoked
	return d, err
}

func (s *Store) CreatePairingCode(ctx context.Context, userID string, ttl time.Duration) (string, error) {
	code, err := RandomPairingCode()
	if err != nil {
		return "", err
	}
	_, err = s.pool.Exec(ctx, `INSERT INTO pairing_codes(code_hash,user_id,expires_at) VALUES($1,$2,now()+$3::interval)`, HashToken(code), userID, fmt.Sprintf("%d seconds", int(ttl.Seconds())))
	return code, err
}

func (s *Store) PairConnector(ctx context.Context, code, deviceID, name, hostname, platform, version, hostKind string) (Device, Connector, string, error) {
	if deviceID == "" {
		deviceID = newID()
	}
	if platform == "" {
		platform = "unknown"
	}
	if hostKind == "" {
		hostKind = "desktop"
	}
	if name == "" {
		name = hostname
	}
	if name == "" {
		name = "Waystation Host"
	}
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return Device{}, Connector{}, "", err
	}
	defer tx.Rollback(ctx)
	var userID string
	err = tx.QueryRow(ctx, `SELECT user_id FROM pairing_codes WHERE code_hash=$1 AND consumed_at IS NULL AND expires_at>now() FOR UPDATE`, HashToken(code)).Scan(&userID)
	if errors.Is(err, pgx.ErrNoRows) {
		return Device{}, Connector{}, "", fmt.Errorf("%w: pairing code", ErrUnauthorized)
	}
	if err != nil {
		return Device{}, Connector{}, "", err
	}
	var device Device
	err = tx.QueryRow(ctx, `INSERT INTO devices(id,user_id,name,hostname,platform,role,host_kind,last_seen_at)
		VALUES($1,$2,$3,$4,$5,'both',$6,now())
		ON CONFLICT(id) DO UPDATE SET name=EXCLUDED.name,hostname=EXCLUDED.hostname,platform=EXCLUDED.platform,role='both',host_kind=EXCLUDED.host_kind,last_seen_at=now(),updated_at=now()
		WHERE devices.user_id=EXCLUDED.user_id
		RETURNING id,user_id,name,hostname,platform,role,host_kind`, deviceID, userID, name, hostname, platform, hostKind).
		Scan(&device.ID, &device.UserID, &device.Name, &device.Hostname, &device.Platform, &device.Role, &device.HostKind)
	if errors.Is(err, pgx.ErrNoRows) {
		return Device{}, Connector{}, "", ErrConflict
	}
	if err != nil {
		return Device{}, Connector{}, "", err
	}
	token, err := RandomToken(32)
	if err != nil {
		return Device{}, Connector{}, "", err
	}
	connectorID := newID()
	err = tx.QueryRow(ctx, `INSERT INTO connectors(id,device_id,token_hash,version,platform,host_kind,last_connected_at)
		VALUES($1,$2,$3,$4,$5,$6,now())
		ON CONFLICT(device_id) DO UPDATE SET token_hash=EXCLUDED.token_hash,version=EXCLUDED.version,platform=EXCLUDED.platform,host_kind=EXCLUDED.host_kind,last_connected_at=now(),revoked_at=NULL,updated_at=now()
		RETURNING id`,
		connectorID, deviceID, HashToken(token), version, platform, hostKind).Scan(&connectorID)
	if err != nil {
		return Device{}, Connector{}, "", err
	}
	if _, err := tx.Exec(ctx, `UPDATE pairing_codes SET consumed_at=now() WHERE code_hash=$1`, HashToken(code)); err != nil {
		return Device{}, Connector{}, "", err
	}
	if err := tx.Commit(ctx); err != nil {
		return Device{}, Connector{}, "", err
	}
	device.LastSeenAt = ptrTime(time.Now().UTC())
	return device, Connector{ID: connectorID, DeviceID: deviceID, UserID: userID, Version: version, Platform: platform, HostKind: hostKind}, token, nil
}

func (s *Store) ConnectorByToken(ctx context.Context, token string) (Connector, Device, error) {
	var c Connector
	var d Device
	err := s.pool.QueryRow(ctx, `SELECT c.id,c.device_id,d.user_id,c.version,c.platform,c.host_kind,c.revoked_at,d.name,d.hostname,d.platform,d.role,d.host_kind
		FROM connectors c JOIN devices d ON d.id=c.device_id
		WHERE c.token_hash=$1 AND c.revoked_at IS NULL AND d.revoked_at IS NULL`, HashToken(token)).
		Scan(&c.ID, &c.DeviceID, &c.UserID, &c.Version, &c.Platform, &c.HostKind, &c.RevokedAt, &d.Name, &d.Hostname, &d.Platform, &d.Role, &d.HostKind)
	if errors.Is(err, pgx.ErrNoRows) {
		return Connector{}, Device{}, ErrUnauthorized
	}
	d.ID, d.UserID = c.DeviceID, c.UserID
	return c, d, err
}

func (s *Store) TouchConnector(ctx context.Context, deviceID string) {
	_, _ = s.pool.Exec(ctx, `UPDATE devices SET last_seen_at=now(), updated_at=now() WHERE id=$1`, deviceID)
	_, _ = s.pool.Exec(ctx, `UPDATE connectors SET last_connected_at=now(), updated_at=now() WHERE device_id=$1`, deviceID)
}

func (s *Store) UpsertHarnesses(ctx context.Context, userID, hostID string, harnesses []*waystationv2.HarnessDescriptor) (map[string]string, error) {
	result := make(map[string]string, len(harnesses))
	for _, h := range harnesses {
		caps, _ := json.Marshal(h.GetCapabilities())
		catalog := []byte(h.GetCatalogJson())
		if len(catalog) == 0 || !json.Valid(catalog) {
			catalog = []byte(`{}`)
		}
		configRevision := h.GetConfigRevision()
		if configRevision == "" {
			configRevision = h.GetVersion()
		}
		id := h.GetHarnessId()
		if id == "" {
			id = newID()
		}
		var storedID string
		err := s.pool.QueryRow(ctx, `INSERT INTO harnesses(id,user_id,host_id,kind,display_name,version,enabled,sync_policy,root_hint,capabilities,catalog,config_revision,entry,last_seen_at)
			VALUES($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,$13,now())
			ON CONFLICT(host_id,kind,root_hint) DO UPDATE SET display_name=EXCLUDED.display_name,version=EXCLUDED.version,enabled=EXCLUDED.enabled,sync_policy=EXCLUDED.sync_policy,capabilities=EXCLUDED.capabilities,catalog=EXCLUDED.catalog,config_revision=EXCLUDED.config_revision,entry=EXCLUDED.entry,last_seen_at=now(),updated_at=now()
			RETURNING id`, id, userID, hostID, h.GetKind(), h.GetDisplayName(), h.GetVersion(), h.GetEnabled(), h.GetSyncPolicy(), h.GetRootHint(), caps, catalog, configRevision, h.GetEntry()).
			Scan(&storedID)
		if err != nil {
			return nil, err
		}
		result[h.GetKind()+":"+h.GetRootHint()] = storedID
		result[h.GetHarnessId()] = storedID
	}
	return result, nil
}

func (s *Store) UpsertSessions(ctx context.Context, userID, hostID string, harnessByKey map[string]string, sessions []*waystationv2.SessionSummary) error {
	for _, item := range sessions {
		harnessID := harnessByKey[item.GetHarnessId()]
		if harnessID == "" {
			// Connector may send the harness key as kind:root; fall back to lookup by harness_id.
			if err := s.pool.QueryRow(ctx, `SELECT id FROM harnesses WHERE host_id=$1 AND id=$2`, hostID, item.GetHarnessId()).Scan(&harnessID); err != nil {
				continue
			}
		}
		if item.GetSessionId() == "" {
			continue
		}
		updated := time.UnixMilli(item.GetUpdatedAtUnixMs()).UTC()
		// Keep the keyset tiebreaker stable on identical full scans, including
		// scans that omit selection fields and leave the stored selection intact.
		_, err := s.pool.Exec(ctx, `INSERT INTO agent_sessions(id,user_id,host_id,harness_id,native_session_id,origin,title,cwd,native_updated_at,latest_native_msg_id,source_state,model,reasoning_effort,permission_mode,seq_base)
			VALUES($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,$13,$14,$15)
			ON CONFLICT(host_id,harness_id,native_session_id) DO UPDATE SET title=EXCLUDED.title,cwd=EXCLUDED.cwd,native_updated_at=EXCLUDED.native_updated_at,latest_native_msg_id=EXCLUDED.latest_native_msg_id,source_state=EXCLUDED.source_state,
				model=COALESCE(NULLIF(EXCLUDED.model,''),agent_sessions.model),
				reasoning_effort=COALESCE(NULLIF(EXCLUDED.reasoning_effort,''),agent_sessions.reasoning_effort),
				permission_mode=COALESCE(NULLIF(EXCLUDED.permission_mode,''),agent_sessions.permission_mode),
				updated_at=now()
			WHERE (agent_sessions.title,agent_sessions.cwd,agent_sessions.native_updated_at,agent_sessions.latest_native_msg_id,agent_sessions.source_state,
				agent_sessions.model,agent_sessions.reasoning_effort,agent_sessions.permission_mode)
			IS DISTINCT FROM (EXCLUDED.title,EXCLUDED.cwd,EXCLUDED.native_updated_at,EXCLUDED.latest_native_msg_id,EXCLUDED.source_state,
				COALESCE(NULLIF(EXCLUDED.model,''),agent_sessions.model),
				COALESCE(NULLIF(EXCLUDED.reasoning_effort,''),agent_sessions.reasoning_effort),
				COALESCE(NULLIF(EXCLUDED.permission_mode,''),agent_sessions.permission_mode))`,
			item.GetSessionId(), userID, hostID, harnessID, item.GetNativeSessionId(), item.GetOrigin(), item.GetTitle(), item.GetCwd(), updated, item.GetLatestNativeMsgId(), item.GetSourceState(),
			item.GetModel(), item.GetReasoningEffort(), item.GetPermissionMode(), s.seqBase)
		if err != nil {
			return err
		}
		if nativeSessionID := strings.TrimSpace(item.GetNativeSessionId()); nativeSessionID != "" {
			var harnessKind string
			if err := s.pool.QueryRow(ctx, `SELECT kind FROM harnesses WHERE id=$1 AND host_id=$2`, harnessID, hostID).Scan(&harnessKind); err == nil &&
				(harnessKind == "claude" || harnessKind == "codex" || harnessKind == "dsh") {
				if err := s.migrateLegacyHarnessSessions(ctx, userID, hostID, harnessKind, item.GetSessionId(), nativeSessionID); err != nil {
					return err
				}
			}
		}
	}
	return nil
}

// ArchiveRemovedSessions marks sessions the connector reported as gone from the
// native store. Rows are kept (history/read state may still be useful) but the
// catalog stops showing them as active.
// MarkHostSessionsMissingNotIn labels sessions that a full Host snapshot no
// longer contains. The row is kept (history/read state may still be useful) but
// stops claiming to be an available native session. A later snapshot that
// contains the session restores source_state through UpsertSessions.
func (s *Store) MarkHostSessionsMissingNotIn(ctx context.Context, userID, hostID string, keep []string) error {
	if len(keep) == 0 {
		return nil
	}
	_, err := s.pool.Exec(ctx, `UPDATE agent_sessions SET source_state='missing', updated_at=now()
		WHERE host_id=$1 AND user_id=$2 AND source_state='available' AND id <> ALL($3::text[])`,
		hostID, userID, keep)
	return err
}

func (s *Store) ArchiveRemovedSessions(ctx context.Context, hostID, userID string, sessionIDs []string) error {
	if len(sessionIDs) == 0 {
		return nil
	}
	_, err := s.pool.Exec(ctx, `UPDATE agent_sessions
		SET archived_at=now(), updated_at=now()
		WHERE host_id=$1 AND user_id=$2 AND id = ANY($3)`, hostID, userID, sessionIDs)
	return err
}

// RenameHost updates the display name of one device owned by userID.
func (s *Store) RenameHost(ctx context.Context, userID, hostID, name string) error {
	tag, err := s.pool.Exec(ctx, `UPDATE devices SET name=$3, updated_at=now()
		WHERE id=$1 AND user_id=$2 AND role IN ('host','both')`, hostID, userID, name)
	if err != nil {
		return err
	}
	if tag.RowsAffected() == 0 {
		return ErrNotFound
	}
	return nil
}

// DeleteHost removes a host and every row derived from it. Harnesses, sessions,
// events, queue items, commands and metrics cascade from devices. Attachments
// use ON DELETE SET NULL and are reclaimed by the attachment retention job.
func (s *Store) DeleteHost(ctx context.Context, userID, hostID string) error {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx)
	var id string
	err = tx.QueryRow(ctx, `SELECT id FROM devices
		WHERE id=$1 AND user_id=$2 AND role IN ('host','both') FOR UPDATE`, hostID, userID).Scan(&id)
	if errors.Is(err, pgx.ErrNoRows) {
		return ErrNotFound
	}
	if err != nil {
		return err
	}
	if _, err := tx.Exec(ctx, `DELETE FROM devices WHERE id=$1`, hostID); err != nil {
		return err
	}
	return tx.Commit(ctx)
}

func (s *Store) ListHosts(ctx context.Context, userID string) ([]HostView, error) {
	rows, err := s.pool.Query(ctx, `SELECT id,name,hostname,platform,role,host_kind,last_seen_at FROM devices WHERE user_id=$1 AND revoked_at IS NULL AND role IN ('host','both') ORDER BY name`, userID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	hosts := []HostView{}
	byID := map[string]int{}
	for rows.Next() {
		var h HostView
		var last *time.Time
		if err := rows.Scan(&h.ID, &h.Name, &h.Hostname, &h.Platform, &h.Role, &h.HostKind, &last); err != nil {
			return nil, err
		}
		if last != nil {
			h.LastSeen = last.UTC().Format(time.RFC3339)
		}
		byID[h.ID] = len(hosts)
		hosts = append(hosts, h)
	}
	harnessRows, err := s.pool.Query(ctx, `SELECT id,host_id,kind,entry,display_name,version,enabled,sync_policy,capabilities,catalog,config_revision FROM harnesses WHERE user_id=$1 AND enabled=true ORDER BY display_name`, userID)
	if err != nil {
		return nil, err
	}
	defer harnessRows.Close()
	for harnessRows.Next() {
		var h HarnessView
		var hostID string
		var caps, catalog []byte
		if err := harnessRows.Scan(&h.ID, &hostID, &h.Kind, &h.Entry, &h.DisplayName, &h.Version, &h.Enabled, &h.SyncPolicy, &caps, &catalog, &h.ConfigRevision); err != nil {
			return nil, err
		}
		_ = json.Unmarshal(caps, &h.Capabilities)
		if len(catalog) == 0 || !json.Valid(catalog) {
			catalog = []byte(`{}`)
		}
		h.Catalog = json.RawMessage(catalog)
		if idx, ok := byID[hostID]; ok {
			hosts[idx].Harnesses = append(hosts[idx].Harnesses, h)
		}
	}
	return hosts, nil
}

// ListSessions returns one page of the user's active sessions plus the opaque
// cursor for the next page (empty when this is the last page).
//
// query is a case-insensitive substring match over session metadata only
// (title, cwd, native session id, harness kind/display name and host
// name/hostname); transcript content is deliberately never searched. hostID
// narrows to one host. Archived sessions, disabled harnesses, and native DSH
// drafts without AW history or pending work are excluded. Ordering is
// native_updated_at DESC NULLS LAST, updated_at DESC, id DESC; the id
// tiebreaker makes the keyset cursor deterministic for equal timestamps.
func (s *Store) ListSessions(ctx context.Context, userID, hostID, query string, limit int, cursor string) ([]SessionView, string, error) {
	limit = clampListLimit(limit, defaultSessionListLimit, maxSessionListLimit)
	var cursorValue *sessionCursor
	if strings.TrimSpace(cursor) != "" {
		decoded, err := decodeSessionCursor(cursor)
		if err != nil {
			return nil, "", err
		}
		cursorValue = &decoded
	}
	var where strings.Builder
	args := []any{userID}
	where.WriteString("s.user_id=$1")
	if hostID != "" {
		args = append(args, hostID)
		fmt.Fprintf(&where, " AND s.host_id=$%d", len(args))
	}
	where.WriteString(" AND s.archived_at IS NULL AND h.enabled=true")
	// A Connector can authoritatively identify a blank native DSH log, but
	// that says nothing about AW's retained history after a local reset or
	// a submission already in AW's queue. State-only events aren't history.
	const draftQueueGuard = ` OR EXISTS (SELECT 1 FROM session_queue q WHERE q.session_id=s.id
			AND q.state IN ('queued','dispatching','dispatched','failed'))`
	where.WriteString(` AND (h.kind <> 'dsh' OR s.source_state <> 'dsh_blank'
		OR EXISTS (SELECT 1 FROM session_events e WHERE e.session_id=s.id
			AND e.type IN ('turn/start','turn/end','user/message','assistant/message','assistant/attempt','tool/call','tool/result'))` + draftQueueGuard + `)`)
	if search := strings.TrimSpace(query); search != "" {
		args = append(args, "%"+escapeLikePattern(search)+"%")
		placeholder := fmt.Sprintf("$%d", len(args))
		fmt.Fprintf(&where, ` AND (s.title ILIKE %s ESCAPE E'\\' OR s.cwd ILIKE %s ESCAPE E'\\' OR s.native_session_id ILIKE %s ESCAPE E'\\' OR h.kind ILIKE %s ESCAPE E'\\' OR h.display_name ILIKE %s ESCAPE E'\\' OR d.name ILIKE %s ESCAPE E'\\' OR d.hostname ILIKE %s ESCAPE E'\\')`,
			placeholder, placeholder, placeholder, placeholder, placeholder, placeholder, placeholder)
	}
	if cursorValue != nil {
		args = append(args, time.UnixMicro(cursorValue.UpdatedAtMicros).UTC(), cursorValue.ID)
		updatedArg := fmt.Sprintf("$%d", len(args)-1)
		idArg := fmt.Sprintf("$%d", len(args))
		if cursorValue.NativeUpdatedAtMicros != nil {
			args = append(args, time.UnixMicro(*cursorValue.NativeUpdatedAtMicros).UTC())
			nativeArg := fmt.Sprintf("$%d", len(args))
			// Rows with no native timestamp sort after every non-NULL row, so
			// they remain eligible after any non-NULL boundary.
			fmt.Fprintf(&where, ` AND (s.native_updated_at IS NULL OR s.native_updated_at < %s OR (s.native_updated_at = %s AND (s.updated_at < %s OR (s.updated_at = %s AND s.id < %s))))`,
				nativeArg, nativeArg, updatedArg, updatedArg, idArg)
		} else {
			fmt.Fprintf(&where, ` AND s.native_updated_at IS NULL AND (s.updated_at < %s OR (s.updated_at = %s AND s.id < %s))`,
				updatedArg, updatedArg, idArg)
		}
	}
	args = append(args, limit+1)
	querySQL := `SELECT s.id,s.host_id,s.harness_id,h.kind,s.native_session_id,s.title,s.cwd,COALESCE(s.latest_native_msg_id,''),s.latest_seq,s.last_read_seq,s.native_updated_at,s.archived_at,s.source_state,COALESCE(s.model,''),COALESCE(s.reasoning_effort,''),COALESCE(s.permission_mode,''),
			EXISTS(SELECT 1 FROM session_events e WHERE e.session_id=s.id AND e.seq>s.last_read_seq AND e.type NOT IN ('queue_state','session_meta','runtime_state')),
			s.updated_at
		FROM agent_sessions s JOIN harnesses h ON h.id=s.harness_id JOIN devices d ON d.id=s.host_id
		WHERE ` + where.String() + `
		ORDER BY s.native_updated_at DESC NULLS LAST, s.updated_at DESC, s.id DESC LIMIT $` + strconv.Itoa(len(args))
	rows, err := s.pool.Query(ctx, querySQL, args...)
	var pgErr *pgconn.PgError
	if errors.As(err, &pgErr) && pgErr.Code == "42P01" { // undefined_table
		// A queue-schema rollback must leave the catalog readable. Retry
		// without the only optional relation; required relations still fail.
		rows, err = s.pool.Query(ctx, strings.Replace(querySQL, draftQueueGuard, "", 1), args...)
	}
	if err != nil {
		return nil, "", err
	}
	defer rows.Close()
	out := []SessionView{}
	var boundaryNative *time.Time
	var boundaryUpdated time.Time
	var boundaryID string
	for rows.Next() {
		var v SessionView
		var nativeUpdated *time.Time
		var archived *time.Time
		var updatedAt time.Time
		if err := rows.Scan(&v.ID, &v.HostID, &v.HarnessID, &v.HarnessKind, &v.NativeSessionID, &v.Title, &v.Cwd, &v.LatestNativeMsgID, &v.LatestSeq, &v.LastReadSeq, &nativeUpdated, &archived, &v.SourceState, &v.Model, &v.ReasoningEffort, &v.PermissionMode, &v.Unread, &updatedAt); err != nil {
			return nil, "", err
		}
		if nativeUpdated != nil {
			v.UpdatedAt = nativeUpdated.UTC().Format(time.RFC3339)
		}
		v.Archived = archived != nil
		if len(out) < limit {
			boundaryNative, boundaryUpdated, boundaryID = nativeUpdated, updatedAt, v.ID
		}
		out = append(out, v)
	}
	if err := rows.Err(); err != nil {
		return nil, "", err
	}
	nextCursor := ""
	if len(out) > limit {
		out = out[:limit]
		nextCursor = encodeSessionCursor(boundaryNative, boundaryUpdated, boundaryID)
	}
	return out, nextCursor, nil
}

// sessionUnread is the single unread rule shared by the list projection and
// tests: a seq cursor only reports unread when it is strictly newer.
func sessionUnread(latestSeq, lastReadSeq int64) bool {
	return latestSeq > lastReadSeq
}

func (s *Store) GetSession(ctx context.Context, userID, sessionID string) (Session, error) {
	if resolved, err := s.ResolveSessionID(ctx, userID, sessionID); err != nil {
		return Session{}, err
	} else {
		sessionID = resolved
	}
	return s.getSessionQ(ctx, s.pool, userID, sessionID)
}

// getSessionQ reads one session row through an existing pool or transaction.
func (s *Store) getSessionQ(ctx context.Context, q queryer, userID, sessionID string) (Session, error) {
	var v Session
	var updated *time.Time
	var archived *time.Time
	err := q.QueryRow(ctx, `SELECT s.id,s.user_id,s.host_id,s.harness_id,h.kind,s.native_session_id,s.origin,s.title,s.cwd,s.native_updated_at,COALESCE(s.latest_native_msg_id,''),s.latest_seq,s.last_read_seq,s.archived_at,s.source_state,COALESCE(s.source_error,''),COALESCE(s.model,''),COALESCE(s.reasoning_effort,''),COALESCE(s.permission_mode,'')
		FROM agent_sessions s JOIN harnesses h ON h.id=s.harness_id WHERE s.id=$1 AND s.user_id=$2`, sessionID, userID).
		Scan(&v.ID, &v.UserID, &v.HostID, &v.HarnessID, &v.HarnessKind, &v.NativeSessionID, &v.Origin, &v.Title, &v.Cwd, &updated, &v.LatestNativeMsgID, &v.LatestSeq, &v.LastReadSeq, &archived, &v.SourceState, &v.SourceError, &v.Model, &v.ReasoningEffort, &v.PermissionMode)
	if errors.Is(err, pgx.ErrNoRows) {
		return Session{}, ErrNotFound
	}
	v.NativeUpdatedAt, v.ArchivedAt = updated, archived
	return v, err
}

func (s *Store) UpdateViewSync(ctx context.Context, viewerDeviceID, sessionID string, seq int64, msgID, cacheEpoch string) error {
	// ACKs can arrive out of order (for example two tabs or a retried frame).
	// acked_seq must never regress; when an older ACK arrives it must not
	// overwrite acked_msg_id or cache_epoch from a newer cursor either.
	_, err := s.pool.Exec(ctx, `INSERT INTO session_view_sync(viewer_device_id,session_id,acked_seq,acked_msg_id,cache_epoch,last_opened_at)
		VALUES($1,$2,$3,$4,$5,now())
		ON CONFLICT(viewer_device_id,session_id) DO UPDATE SET
			acked_seq=GREATEST(session_view_sync.acked_seq,EXCLUDED.acked_seq),
			acked_msg_id=CASE
				WHEN EXCLUDED.acked_seq >= session_view_sync.acked_seq
				THEN COALESCE(NULLIF(EXCLUDED.acked_msg_id,''),session_view_sync.acked_msg_id)
				ELSE session_view_sync.acked_msg_id
			END,
			cache_epoch=CASE
				WHEN EXCLUDED.acked_seq >= session_view_sync.acked_seq
				THEN EXCLUDED.cache_epoch
				ELSE session_view_sync.cache_epoch
			END,
			last_opened_at=now(),updated_at=now()`,
		viewerDeviceID, sessionID, seq, msgID, cacheEpoch)
	return err
}

func (s *Store) MarkSessionOpened(ctx context.Context, viewerDeviceID, sessionID string) error {
	_, err := s.pool.Exec(ctx, `INSERT INTO session_view_sync(viewer_device_id,session_id) VALUES($1,$2) ON CONFLICT(viewer_device_id,session_id) DO UPDATE SET last_opened_at=now(),updated_at=now()`, viewerDeviceID, sessionID)
	return err
}

// MarkSessionRead advances the shared user-level read cursor for a session.
// Reads are idempotent and monotonic: a stale/replayed request cannot move the
// cursor backwards, and a cursor beyond latest_seq is clamped so future items
// are never marked read. It intentionally does not touch updated_at (read
// activity must not reorder the session list) or session_view_sync (that is a
// per-device delivery cursor, not a read receipt).
type PushSubscription struct {
	Endpoint string
	P256dh   string
	Auth     string
}

func (s *Store) UpsertPushSubscription(ctx context.Context, userID, endpoint, p256dh, auth string) error {
	for _, value := range []string{endpoint, p256dh, auth} {
		if strings.TrimSpace(value) == "" {
			return errors.New("endpoint and encryption keys are required")
		}
	}
	_, err := s.pool.Exec(ctx, `INSERT INTO push_subscriptions(id,user_id,endpoint,p256dh,auth)
		VALUES($1,$2,$3,$4,$5)
		ON CONFLICT(user_id,endpoint) DO UPDATE SET p256dh=EXCLUDED.p256dh,auth=EXCLUDED.auth,updated_at=now()`,
		uuid.NewString(), userID, strings.TrimSpace(endpoint), strings.TrimSpace(p256dh), strings.TrimSpace(auth))
	return err
}

func (s *Store) DeletePushSubscription(ctx context.Context, userID, endpoint string) error {
	_, err := s.pool.Exec(ctx, `DELETE FROM push_subscriptions WHERE user_id=$1 AND endpoint=$2`, userID, strings.TrimSpace(endpoint))
	return err
}

func (s *Store) ListPushSubscriptions(ctx context.Context, userID string) ([]PushSubscription, error) {
	rows, err := s.pool.Query(ctx, `SELECT endpoint,p256dh,auth FROM push_subscriptions WHERE user_id=$1`, userID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []PushSubscription{}
	for rows.Next() {
		var item PushSubscription
		if err := rows.Scan(&item.Endpoint, &item.P256dh, &item.Auth); err != nil {
			return nil, err
		}
		out = append(out, item)
	}
	return out, rows.Err()
}

func (s *Store) MarkSessionRead(ctx context.Context, userID, sessionID string, seq int64) (int64, int64, error) {
	if resolved, err := s.ResolveSessionID(ctx, userID, sessionID); err != nil {
		return 0, 0, err
	} else {
		sessionID = resolved
	}
	var latestSeq, lastReadSeq int64
	err := s.pool.QueryRow(ctx, `UPDATE agent_sessions
		SET last_read_seq=GREATEST(last_read_seq, LEAST(latest_seq, GREATEST($3::bigint,0))),
		    last_read_at=now()
		WHERE id=$1 AND user_id=$2
		RETURNING latest_seq,last_read_seq`, sessionID, userID, seq).Scan(&latestSeq, &lastReadSeq)
	if errors.Is(err, pgx.ErrNoRows) {
		return 0, 0, ErrNotFound
	}
	return latestSeq, lastReadSeq, err
}

const commandSelectColumns = `id,user_id,host_id,COALESCE(session_id,''),kind,payload,idempotency_key,state,attempts,expires_at,COALESCE(result::text,''),COALESCE(last_error::text,''),client_message_id,created_at`

func scanCommand(row pgx.Row) (Command, error) {
	var cmd Command
	var resultJSON, errorJSON string
	err := row.Scan(&cmd.ID, &cmd.UserID, &cmd.HostID, &cmd.SessionID, &cmd.Kind, &cmd.PayloadJSON,
		&cmd.IdempotencyKey, &cmd.State, &cmd.Attempts, &cmd.ExpiresAt, &resultJSON, &errorJSON,
		&cmd.ClientMessageID, &cmd.CreatedAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return Command{}, ErrNotFound
	}
	if err != nil {
		return Command{}, err
	}
	cmd.ResultJSON = []byte(resultJSON)
	cmd.ErrorJSON = []byte(errorJSON)
	return cmd, nil
}

func (s *Store) commandByID(ctx context.Context, commandID string) (Command, error) {
	return scanCommand(s.pool.QueryRow(ctx, `SELECT `+commandSelectColumns+` FROM commands WHERE id=$1`, commandID))
}

func (s *Store) GetCommand(ctx context.Context, userID, commandID string) (Command, error) {
	cmd, err := s.commandByID(ctx, commandID)
	if err != nil {
		return Command{}, err
	}
	if cmd.UserID != userID {
		return Command{}, ErrNotFound
	}
	return cmd, nil
}

func commandErrorJSON(code, message string) []byte {
	body, _ := json.Marshal(map[string]string{"code": code, "message": message})
	return body
}

// neverExpiringCommandAt is the far-future sentinel written when a command has
// no TTL (zero). Negative/clamped-real TTLs still expire normally.
var neverExpiringCommandAt = time.Date(9999, 12, 31, 23, 59, 59, 0, time.UTC)

func commandExpiresAt(ttl time.Duration) time.Time {
	if ttl == 0 {
		return neverExpiringCommandAt
	}
	return time.Now().Add(ttl)
}

func (s *Store) CreateCommand(ctx context.Context, userID, hostID, sessionID, kind string, payload []byte, idempotencyKey, clientMessageID string, ttl time.Duration) (Command, bool, error) {
	if strings.TrimSpace(idempotencyKey) == "" {
		idempotencyKey = newID()
	}
	id := idempotencyKey
	row := s.pool.QueryRow(ctx, `INSERT INTO commands(id,user_id,host_id,session_id,kind,payload,idempotency_key,client_message_id,expires_at)
		VALUES($1,$2,$3,NULLIF($4,'')::text,$5,$6,$7,$8,$9)
		ON CONFLICT DO NOTHING
		RETURNING `+commandSelectColumns,
		id, userID, hostID, sessionID, kind, payload, idempotencyKey, clientMessageID, commandExpiresAt(ttl))
	cmd, err := scanCommand(row)
	if err == nil {
		return cmd, true, nil
	}
	if !errors.Is(err, ErrNotFound) {
		return Command{}, false, err
	}
	existing, err := s.GetCommand(ctx, userID, idempotencyKey)
	if err == nil {
		return existing, false, nil
	}
	if !errors.Is(err, ErrNotFound) {
		return Command{}, false, err
	}
	if strings.TrimSpace(clientMessageID) != "" && strings.TrimSpace(sessionID) != "" {
		existing, err = s.commandByClientMessage(ctx, userID, sessionID, clientMessageID)
		if err == nil {
			return existing, false, nil
		}
		if !errors.Is(err, ErrNotFound) {
			return Command{}, false, err
		}
	}
	// The command id is global. A collision with another user's command must
	// not reveal or reuse that command.
	return Command{}, false, ErrConflict
}

func (s *Store) commandByClientMessage(ctx context.Context, userID, sessionID, clientMessageID string) (Command, error) {
	return scanCommand(s.pool.QueryRow(ctx, `SELECT `+commandSelectColumns+` FROM commands
		WHERE user_id=$1 AND session_id=$2 AND client_message_id=$3`, userID, sessionID, clientMessageID))
}

func (s *Store) ExpireCommand(ctx context.Context, userID, commandID string) (Command, error) {
	row := s.pool.QueryRow(ctx, `UPDATE commands
		SET state=CASE WHEN state='queued' THEN 'expired' ELSE 'result_unknown' END,
		    last_error=CASE WHEN state='queued' THEN $3::jsonb ELSE $4::jsonb END,
		    updated_at=now()
		WHERE id=$1 AND user_id=$2 AND state IN ('queued','dispatched') AND expires_at<=now()
		RETURNING `+commandSelectColumns,
		commandID, userID,
		string(commandErrorJSON("command_expired", "command expired before host execution")),
		string(commandErrorJSON("result_unknown", "command was dispatched but no terminal result arrived before expiry")))
	cmd, err := scanCommand(row)
	if err == nil {
		return cmd, nil
	}
	if !errors.Is(err, ErrNotFound) {
		return Command{}, err
	}
	return s.GetCommand(ctx, userID, commandID)
}

func (s *Store) ExpireCommandsForHost(ctx context.Context, hostID string) ([]Command, error) {
	rows, err := s.pool.Query(ctx, `UPDATE commands
		SET state=CASE WHEN state='queued' THEN 'expired' ELSE 'result_unknown' END,
		    last_error=CASE WHEN state='queued' THEN $2::jsonb ELSE $3::jsonb END,
		    updated_at=now()
		WHERE host_id=$1 AND state IN ('queued','dispatched') AND expires_at<=now()
		RETURNING `+commandSelectColumns,
		hostID,
		string(commandErrorJSON("command_expired", "command expired before host execution")),
		string(commandErrorJSON("result_unknown", "command was dispatched but no terminal result arrived before expiry")))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []Command{}
	for rows.Next() {
		cmd, err := scanCommand(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, cmd)
	}
	return out, rows.Err()
}

func (s *Store) MarkCommandDispatched(ctx context.Context, commandID string) (Command, error) {
	row := s.pool.QueryRow(ctx, `UPDATE commands
		SET state=CASE WHEN state IN ('queued','dispatched') THEN 'dispatched' ELSE state END,
		    attempts=attempts+1,updated_at=now()
		WHERE id=$1 AND state IN ('queued','dispatched','result_unknown')
		RETURNING `+commandSelectColumns, commandID)
	cmd, err := scanCommand(row)
	if errors.Is(err, ErrNotFound) {
		return s.commandByID(ctx, commandID)
	}
	return cmd, err
}

func (s *Store) PendingCommands(ctx context.Context, hostID string, limit int) ([]Command, error) {
	if limit <= 0 || limit > 100 {
		limit = 50
	}
	rows, err := s.pool.Query(ctx, `SELECT `+commandSelectColumns+` FROM commands
		WHERE host_id=$1 AND state IN ('queued','dispatched','accepted','running') AND expires_at>now()
		  AND NOT EXISTS (
		    SELECT 1 FROM session_queue q
		    WHERE q.dispatch_command_id = commands.id
		      AND q.state IN ('queued','failed','done','cancelled'))
		ORDER BY created_at ASC LIMIT $2`, hostID, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []Command{}
	for rows.Next() {
		cmd, err := scanCommand(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, cmd)
	}
	return out, rows.Err()
}

// ApplyCommandResult persists one connector-reported state transition. The
// update is scoped to the authenticated connector's host and user so one host
// can never apply a result for (or learn the state of) another host's command.
// Terminal states are immutable so a late or conflicting result cannot rewrite
// the command the user already observed.
func (s *Store) ApplyCommandResult(ctx context.Context, hostID, userID, commandID, state string, resultJSON, errorJSON []byte) (Command, error) {
	if !validConnectorCommandState(state) {
		return Command{}, fmt.Errorf("%w: command state %q", ErrInvalidState, state)
	}
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return Command{}, err
	}
	defer tx.Rollback(ctx)

	cmd, err := scanCommand(tx.QueryRow(ctx, `SELECT `+commandSelectColumns+` FROM commands
		WHERE id=$1 AND host_id=$2 AND user_id=$3 FOR UPDATE`, commandID, hostID, userID))
	if err != nil {
		return Command{}, err
	}
	if commandStateTerminal(cmd.State) {
		if err := tx.Commit(ctx); err != nil {
			return Command{}, err
		}
		return cmd, nil
	}
	if cmd.State == commandResultUnknown &&
		(state == commandResultUnknown || state == commandRunning || state == commandAccepted || state == commandDispatched) {
		if err := tx.Commit(ctx); err != nil {
			return Command{}, err
		}
		return cmd, nil
	}
	updated, err := scanCommand(tx.QueryRow(ctx, `UPDATE commands
		SET state=$2,result=NULLIF($3,'')::jsonb,last_error=NULLIF($4,'')::jsonb,updated_at=now()
		WHERE id=$1 AND host_id=$5 AND user_id=$6
		RETURNING `+commandSelectColumns,
		commandID, state, string(resultJSON), string(errorJSON), hostID, userID))
	if err != nil {
		return Command{}, err
	}
	if err := tx.Commit(ctx); err != nil {
		return Command{}, err
	}
	return updated, nil
}

// UpdateSessionSelection persists a selection.update result so every viewer
// sees the new model/effort immediately, even before the next scan snapshot.
func (s *Store) UpdateSessionSelection(ctx context.Context, userID, sessionID, model, reasoningEffort, permissionMode string) error {
	if resolved, err := s.ResolveSessionID(ctx, userID, sessionID); err != nil {
		return err
	} else {
		sessionID = resolved
	}
	tag, err := s.pool.Exec(ctx, `UPDATE agent_sessions SET
		model=COALESCE(NULLIF($3,''),model),
		reasoning_effort=COALESCE(NULLIF($4,''),reasoning_effort),
		permission_mode=COALESCE(NULLIF($5,''),permission_mode),
		updated_at=now()
		WHERE id=$1 AND user_id=$2`, sessionID, userID, model, reasoningEffort, permissionMode)
	if err != nil {
		return err
	}
	if tag.RowsAffected() == 0 {
		return ErrNotFound
	}
	return nil
}

func (s *Store) SessionOwner(ctx context.Context, sessionID string) (userID, hostID string, err error) {
	if resolved, resolveErr := s.ResolveSessionID(ctx, "", sessionID); resolveErr != nil {
		return "", "", resolveErr
	} else {
		sessionID = resolved
	}
	err = s.pool.QueryRow(ctx, `SELECT user_id,host_id FROM agent_sessions WHERE id=$1`, sessionID).Scan(&userID, &hostID)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", "", ErrNotFound
	}
	return userID, hostID, err
}

func (s *Store) HostOwner(ctx context.Context, hostID string) (userID string, err error) {
	err = s.pool.QueryRow(ctx, `SELECT user_id FROM devices WHERE id=$1 AND revoked_at IS NULL`, hostID).Scan(&userID)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", ErrNotFound
	}
	return userID, err
}

func (s *Store) HarnessForHost(ctx context.Context, userID, hostID, harnessID string) (Harness, error) {
	var h Harness
	err := s.pool.QueryRow(ctx, `SELECT id,host_id,kind,display_name,version,enabled,sync_policy,root_hint,config_revision FROM harnesses WHERE id=$1 AND host_id=$2 AND user_id=$3`, harnessID, hostID, userID).
		Scan(&h.ID, &h.HostID, &h.Kind, &h.DisplayName, &h.Version, &h.Enabled, &h.SyncPolicy, &h.RootHint, &h.ConfigRev)
	if errors.Is(err, pgx.ErrNoRows) {
		return Harness{}, ErrNotFound
	}
	return h, err
}

func (s *Store) SetArchived(ctx context.Context, userID, sessionID string, archived bool) error {
	if resolved, err := s.ResolveSessionID(ctx, userID, sessionID); err != nil {
		return err
	} else {
		sessionID = resolved
	}
	var archivedAt any
	if archived {
		archivedAt = time.Now().UTC()
	}
	tag, err := s.pool.Exec(ctx, `UPDATE agent_sessions SET archived_at=$3, updated_at=now() WHERE id=$1 AND user_id=$2`, sessionID, userID, archivedAt)
	if err != nil {
		return err
	}
	if tag.RowsAffected() == 0 {
		return ErrNotFound
	}
	return nil
}

func ptrTime(t time.Time) *time.Time { return &t }
