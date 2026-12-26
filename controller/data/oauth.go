package data

import (
	"crypto/sha256"
	"encoding/hex"
	"time"

	"github.com/jackc/pgx"
)

// OAuthCode is a short-lived authorization code (PKCE). Code is the secret
// the client holds; the row stores only its hash.
type OAuthCode struct {
	Code          string
	ClientID      string
	RedirectURI   string
	CodeChallenge string
	UserID        string
	ExpiresAt     time.Time
	CreatedAt     time.Time
	Nonce         string
	Scopes        string
}

// OAuthRefreshToken is a rotating refresh token for the controller issuer.
type OAuthRefreshToken struct {
	Token     string
	UserID    string
	ClientID  string
	CreatedAt time.Time
	ExpiresAt time.Time
}

// OAuthSession is a browser cookie used by GET /oauth/authorize.
type OAuthSession struct {
	Token     string
	UserID    string
	CreatedAt time.Time
	ExpiresAt time.Time
}

// The three tables below are keyed by OAuthSecretHash of the secret, never
// by the secret (CORE-31-F2). Every function takes the secret, and returns it
// in the struct it was looked up with.

func (r *TenancyRepo) SaveOAuthCode(c *OAuthCode) error {
	return r.db.Exec(`
		INSERT INTO oauth_codes (code_hash, client_id, redirect_uri, code_challenge, user_id, expires_at, created_at, nonce, scopes)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9)`,
		OAuthSecretHash(c.Code), c.ClientID, c.RedirectURI, c.CodeChallenge, c.UserID, c.ExpiresAt, c.CreatedAt, c.Nonce, c.Scopes)
}

func (r *TenancyRepo) GetOAuthCode(code string) (*OAuthCode, error) {
	c := &OAuthCode{Code: code}
	err := r.db.QueryRow(`
		SELECT client_id, redirect_uri, code_challenge, user_id, expires_at, created_at, COALESCE(nonce, ''), COALESCE(scopes, '')
		FROM oauth_codes WHERE code_hash=$1`, OAuthSecretHash(code)).Scan(
		&c.ClientID, &c.RedirectURI, &c.CodeChallenge, &c.UserID, &c.ExpiresAt, &c.CreatedAt, &c.Nonce, &c.Scopes)
	if err == pgx.ErrNoRows {
		return nil, ErrNotFound
	}
	return c, err
}

func (r *TenancyRepo) DeleteOAuthCode(code string) error {
	return r.db.Exec(`DELETE FROM oauth_codes WHERE code_hash=$1`, OAuthSecretHash(code))
}

func (r *TenancyRepo) CreateRefreshToken(userID, token, clientID string, expires time.Time) (*OAuthRefreshToken, error) {
	rt := &OAuthRefreshToken{Token: token, UserID: userID, ClientID: clientID, ExpiresAt: expires}
	err := r.db.QueryRow(`
		INSERT INTO oauth_refresh_tokens (token_hash, user_id, client_id, expires_at)
		VALUES ($1, $2, $3, $4) RETURNING created_at`,
		OAuthSecretHash(token), userID, clientID, expires).Scan(&rt.CreatedAt)
	return rt, err
}

func (r *TenancyRepo) GetRefreshToken(token string) (*OAuthRefreshToken, error) {
	rt := &OAuthRefreshToken{Token: token}
	err := r.db.QueryRow(`
		SELECT user_id, client_id, created_at, expires_at
		FROM oauth_refresh_tokens WHERE token_hash=$1`, OAuthSecretHash(token)).Scan(
		&rt.UserID, &rt.ClientID, &rt.CreatedAt, &rt.ExpiresAt)
	if err == pgx.ErrNoRows {
		return nil, ErrNotFound
	}
	return rt, err
}

func (r *TenancyRepo) DeleteRefreshToken(token string) error {
	return r.db.Exec(`DELETE FROM oauth_refresh_tokens WHERE token_hash=$1`, OAuthSecretHash(token))
}

func (r *TenancyRepo) CreateOAuthSession(userID, token string, expires time.Time) error {
	return r.db.Exec(`
		INSERT INTO oauth_sessions (token_hash, user_id, expires_at) VALUES ($1, $2, $3)`,
		OAuthSecretHash(token), userID, expires)
}

func (r *TenancyRepo) GetOAuthSession(token string, now time.Time) (*OAuthSession, error) {
	s := &OAuthSession{Token: token}
	err := r.db.QueryRow(`
		SELECT user_id, created_at, expires_at
		FROM oauth_sessions WHERE token_hash=$1 AND expires_at > $2`, OAuthSecretHash(token), now).Scan(
		&s.UserID, &s.CreatedAt, &s.ExpiresAt)
	if err == pgx.ErrNoRows {
		return nil, ErrNotFound
	}
	return s, err
}

// ConsumeOAuthCode deletes the code and returns it, in one statement, so
// two concurrent token requests cannot both redeem it.
func (r *TenancyRepo) ConsumeOAuthCode(code string) (*OAuthCode, error) {
	c := &OAuthCode{Code: code}
	err := r.db.QueryRow(`
		DELETE FROM oauth_codes WHERE code_hash=$1
		RETURNING client_id, redirect_uri, code_challenge, user_id, expires_at, created_at, COALESCE(nonce, ''), COALESCE(scopes, '')`, OAuthSecretHash(code)).Scan(
		&c.ClientID, &c.RedirectURI, &c.CodeChallenge, &c.UserID, &c.ExpiresAt, &c.CreatedAt, &c.Nonce, &c.Scopes)
	if err == pgx.ErrNoRows {
		return nil, ErrNotFound
	}
	return c, err
}

// RotateRefreshToken replaces a refresh token with a new one of the same user,
// in one statement: two concurrent uses cannot both succeed, and when the
// database fails the old token is still there (NEW-142).
func (r *TenancyRepo) RotateRefreshToken(old, token, clientID string, expires time.Time) error {
	var created time.Time
	err := r.db.QueryRow(`
		WITH used AS (DELETE FROM oauth_refresh_tokens WHERE token_hash=$1 RETURNING user_id)
		INSERT INTO oauth_refresh_tokens (token_hash, user_id, client_id, expires_at)
		SELECT $2, user_id, $3, $4 FROM used RETURNING created_at`,
		OAuthSecretHash(old), OAuthSecretHash(token), clientID, expires).Scan(&created)
	if err == pgx.ErrNoRows {
		return ErrNotFound
	}
	return err
}

// PurgeExpiredOAuth deletes authorization codes, refresh tokens and browser
// sessions that expired before now, and returns how many rows went.
func (r *TenancyRepo) PurgeExpiredOAuth(now time.Time) (int64, error) {
	var total int64
	for _, q := range []string{
		`DELETE FROM oauth_codes WHERE expires_at < $1`,
		`DELETE FROM oauth_refresh_tokens WHERE expires_at < $1`,
		`DELETE FROM oauth_sessions WHERE expires_at < $1`,
	} {
		tag, err := r.db.ConnPool.Exec(q, now)
		if err != nil {
			return total, err
		}
		total += tag.RowsAffected()
	}
	return total, nil
}

// OAuthSecretHash is what the database stores in place of a refresh token,
// an authorization code or an /oauth/authorize session token: the hex
// SHA-256 of the secret. The secrets are 32 random bytes, so a plain hash is
// enough; it only has to stop someone who can read the table (or a backup)
// from presenting what they read.
func OAuthSecretHash(secret string) string {
	sum := sha256.Sum256([]byte(secret))
	return hex.EncodeToString(sum[:])
}
