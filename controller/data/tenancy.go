package data

import (
	"encoding/json"
	"errors"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/jackc/pgx"
	"github.com/randy-girard/flynn/controller/redact"
	ct "github.com/randy-girard/flynn/controller/types"
	"github.com/randy-girard/flynn/controller/utils"
	"github.com/randy-girard/flynn/host/resource"
	"github.com/randy-girard/flynn/pkg/httphelper"
	"github.com/randy-girard/flynn/pkg/postgres"
)

// ErrConflict is a unique-constraint failure (handle, email, token).
var ErrConflict = errors.New("tenancy: conflict")

// TenancyRepo stores users, memberships, quotas, and tenancy settings.
type TenancyRepo struct {
	db *postgres.DB
	// caller serves the queries that check a caller: db, or the transaction
	// of BoundedCheck.
	caller callerQuerier
}

type callerQuerier interface {
	rowsQuerier
	rowQueryer
}

func NewTenancyRepo(db *postgres.DB) *TenancyRepo {
	return &TenancyRepo{db: db, caller: db}
}

// BoundedCheck runs check with a repo whose queries about a caller (GetUser,
// AccountSuspended, AccessibleApps, LookupPAT) use one connection
// together. Each fails after d.
func (r *TenancyRepo) BoundedCheck(d time.Duration, check func(*TenancyRepo) error) error {
	tx, err := beginBoundedRead(r.db, d)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	return check(&TenancyRepo{db: r.db, caller: tx})
}

// AppAccess is one app the caller might see, plus the roles used to resolve it.
type AppAccess struct {
	AppID          string
	Name           string
	OwnerAccount   string
	AccountRole    string
	AppRole        string
	OrgRole        string
	AppLedgerRole  string
	OwnerSuspended bool
}

func (r *TenancyRepo) GetSettings() (*ct.TenancySettings, error) {
	s := &ct.TenancySettings{}
	err := r.db.QueryRow(`SELECT tenancy_mode, signup_enabled FROM cluster_settings WHERE id = 1`).Scan(&s.Mode, &s.SignupEnabled)
	if err == pgx.ErrNoRows {
		return &ct.TenancySettings{Mode: "self_hosted", SignupEnabled: false}, nil
	}
	return s, err
}

func (r *TenancyRepo) SetSettings(mode string, signup *bool) error {
	if signup == nil {
		return r.db.Exec(`UPDATE cluster_settings SET tenancy_mode = $1 WHERE id = 1`, mode)
	}
	return r.db.Exec(`UPDATE cluster_settings SET tenancy_mode = $1, signup_enabled = $2 WHERE id = 1`, mode, *signup)
}

// CountNonSystemOwnedApps is non-deleted apps that are not flynn-system-app
// and still have an owner_account. PutTenancy uses this to refuse a hosted
// to self_hosted reversal. System apps and deleted apps do not count.
func (r *TenancyRepo) CountNonSystemOwnedApps() (int, error) {
	var n int
	err := r.db.QueryRow(`
		SELECT COUNT(*) FROM apps
		WHERE deleted_at IS NULL
		  AND COALESCE(owner_account, '') <> ''
		  AND COALESCE(meta->>'flynn-system-app', '') <> 'true'`).Scan(&n)
	return n, err
}

func (r *TenancyRepo) CreateUser(u *ct.User) error {
	err := r.db.QueryRow(`
		INSERT INTO users (id, handle, email, password_hash, cluster_admin, disabled, suspended, email_verified)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8)
		RETURNING created_at, updated_at`,
		u.ID, u.Handle, u.Email, u.PasswordHash, u.ClusterAdmin, u.Disabled, u.Suspended, u.EmailVerified,
	).Scan(&u.CreatedAt, &u.UpdatedAt)
	if postgres.IsUniquenessError(err, "") {
		return ErrConflict
	}
	if err != nil {
		return err
	}
	err = r.db.Exec(`INSERT INTO handles (handle, account, kind) VALUES ($1, $2, 'user')`, u.Handle, "user:"+u.ID)
	if postgres.IsUniquenessError(err, "") {
		return ErrConflict
	}
	return err
}

func scanUser(s postgres.Scanner) (*ct.User, error) {
	u := &ct.User{}
	err := s.Scan(&u.ID, &u.Handle, &u.Email, &u.PasswordHash, &u.ClusterAdmin, &u.Disabled, &u.Suspended, &u.EmailVerified, &u.CreatedAt, &u.UpdatedAt, &u.TokensValidAfter)
	if err == pgx.ErrNoRows {
		return nil, ErrNotFound
	}
	return u, err
}

const userCols = `id, handle, email, password_hash, cluster_admin, disabled, suspended, email_verified, created_at, updated_at, tokens_valid_after`

func (r *TenancyRepo) GetUser(id string) (*ct.User, error) {
	return scanUser(r.caller.QueryRow(`SELECT `+userCols+` FROM users WHERE id = $1`, id))
}

func (r *TenancyRepo) GetUserByEmail(email string) (*ct.User, error) {
	email = strings.ToLower(strings.TrimSpace(email))
	return scanUser(r.db.QueryRow(`SELECT `+userCols+` FROM users WHERE LOWER(email) = $1`, email))
}

func (r *TenancyRepo) GetUserByHandle(handle string) (*ct.User, error) {
	return scanUser(r.db.QueryRow(`SELECT `+userCols+` FROM users WHERE handle = $1`, handle))
}

func (r *TenancyRepo) ListUsers() ([]*ct.User, error) {
	rows, err := r.db.Query(`SELECT ` + userCols + ` FROM users ORDER BY created_at`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []*ct.User
	for rows.Next() {
		u, err := scanUser(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, u)
	}
	return out, rows.Err()
}

func (r *TenancyRepo) UpdateUser(u *ct.User) error {
	err := r.db.QueryRow(`
		UPDATE users SET handle=$2, email=$3, password_hash=$4, cluster_admin=$5, disabled=$6, suspended=$7, email_verified=$8, updated_at=now()
		WHERE id=$1 RETURNING updated_at`,
		u.ID, u.Handle, u.Email, u.PasswordHash, u.ClusterAdmin, u.Disabled, u.Suspended, u.EmailVerified,
	).Scan(&u.UpdatedAt)
	if err == pgx.ErrNoRows {
		return ErrNotFound
	}
	if postgres.IsUniquenessError(err, "") {
		return ErrConflict
	}
	return err
}

// UpdateUserRevokingCredentials saves u and, in the same transaction, revokes
// every credential the user holds: authorization codes, refresh tokens and
// /oauth/authorize sessions are deleted, personal access tokens are marked
// revoked, and login tokens signed before at are refused from now on
// (users.tokens_valid_after). Used when the password changes.
func (r *TenancyRepo) UpdateUserRevokingCredentials(u *ct.User, at time.Time) error {
	tx, err := r.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	err = tx.QueryRow(`
		UPDATE users SET handle=$2, email=$3, password_hash=$4, cluster_admin=$5, disabled=$6, suspended=$7, email_verified=$8,
			tokens_valid_after=$9, updated_at=now()
		WHERE id=$1 RETURNING updated_at`,
		u.ID, u.Handle, u.Email, u.PasswordHash, u.ClusterAdmin, u.Disabled, u.Suspended, u.EmailVerified, at,
	).Scan(&u.UpdatedAt)
	if err == pgx.ErrNoRows {
		return ErrNotFound
	}
	if postgres.IsUniquenessError(err, "") {
		return ErrConflict
	}
	if err != nil {
		return err
	}
	for _, q := range []string{
		`DELETE FROM oauth_codes WHERE user_id=$1`,
		`DELETE FROM oauth_refresh_tokens WHERE user_id=$1`,
		`DELETE FROM oauth_sessions WHERE user_id=$1`,
	} {
		if err := tx.Exec(q, u.ID); err != nil {
			return err
		}
	}
	if err := tx.Exec(`UPDATE personal_access_tokens SET revoked_at=$2 WHERE user_id=$1 AND revoked_at IS NULL`, u.ID, at); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	u.TokensValidAfter = &at
	return nil
}

// ErrUserOwnsApps is returned by DeleteUser while the user still owns a
// live app: one in their personal account, or one with no owner account that
// they created (build tokens treat created_by as the owner then).
var ErrUserOwnsApps = errors.New("tenancy: user still owns apps")

// UserInUseError is returned by DeleteUser when a row the delete does not
// clean up still references the user. Table names the referencing table.
type UserInUseError struct{ Table string }

func (e *UserInUseError) Error() string {
	if e.Table == "" {
		return "tenancy: user is still referenced"
	}
	return "tenancy: user is still referenced by " + e.Table
}

// DeleteUser removes a user and everything that only exists for them, in
// one transaction (CORE-51). Apps keep their rows when deleted (soft delete)
// and apps.created_by references users, so the creator is cleared on every
// app the user created; an app in another account stays with that account.
func (r *TenancyRepo) DeleteUser(id string) error {
	tx, err := r.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	// lockAppOwner waits for this lock, and this waits for its lock, so the
	// count below has every app that the user was given.
	if err := tx.QueryRow(`SELECT id::text FROM users WHERE id = $1 FOR UPDATE`, id).Scan(&id); err != nil {
		if err == pgx.ErrNoRows {
			return ErrNotFound
		}
		return err
	}
	var n int
	if err := tx.QueryRow(`SELECT COUNT(*) FROM apps WHERE deleted_at IS NULL
		AND (owner_account = $1 OR (COALESCE(owner_account, '') = '' AND created_by = $2))`, "user:"+id, id).Scan(&n); err != nil {
		return err
	}
	if n > 0 {
		return ErrUserOwnsApps
	}
	for _, q := range []string{
		`UPDATE apps SET created_by = NULL WHERE created_by = $1`,
		`DELETE FROM oauth_codes WHERE user_id = $1`,
		`DELETE FROM oauth_refresh_tokens WHERE user_id = $1`,
		`DELETE FROM oauth_sessions WHERE user_id = $1`,
		`DELETE FROM personal_access_tokens WHERE user_id = $1`,
		`DELETE FROM account_collaborators WHERE user_id = $1`,
		`DELETE FROM app_collaborators WHERE user_id = $1`,
		`DELETE FROM memberships WHERE user_id = $1`,
		`DELETE FROM users WHERE id = $1`,
	} {
		if err := tx.Exec(q, id); err != nil {
			return userDeleteError(err)
		}
	}
	if err := tx.Exec(`DELETE FROM handles WHERE account = $1`, "user:"+id); err != nil {
		return err
	}
	return userDeleteError(tx.Commit())
}

// lockAppOwner keeps the user that owner names from being deleted until tx
// ends, and refuses a user that is not there. It waits for a delete that has
// begun (CORE-51-F2). Every users.id is a UUID: an owner that is none is an
// organization, or an account that only the dashboard knows.
func lockAppOwner(tx *postgres.DBTx, owner string) error {
	id, ok := strings.CutPrefix(owner, "user:")
	if !ok || !utils.AppIDPattern.MatchString(strings.ToLower(id)) {
		return nil
	}
	var n int
	err := tx.QueryRow(`SELECT 1 FROM users WHERE id = $1 FOR KEY SHARE`, id).Scan(&n)
	if err == pgx.ErrNoRows {
		return ct.ValidationError{Field: "owner_account", Message: "names a user that does not exist"}
	}
	return err
}

func userDeleteError(err error) error {
	if e, ok := err.(pgx.PgError); ok && e.Code == postgres.ForeignKeyViolation {
		return &UserInUseError{Table: e.TableName}
	}
	return err
}

func (r *TenancyRepo) CountOwnedApps(account string) (int, error) {
	var n int
	err := r.db.QueryRow(`SELECT COUNT(*) FROM apps WHERE owner_account=$1 AND deleted_at IS NULL`, account).Scan(&n)
	return n, err
}

func (r *TenancyRepo) ReserveHandle(h *ct.Handle) error {
	err := r.db.Exec(`INSERT INTO handles (handle, account, kind) VALUES ($1, $2, $3)`, h.Handle, h.Account, h.Kind)
	if postgres.IsUniquenessError(err, "") {
		return ErrConflict
	}
	return err
}

func (r *TenancyRepo) DeleteHandle(handle string) error {
	return r.db.Exec(`DELETE FROM handles WHERE handle=$1`, handle)
}

func (r *TenancyRepo) GetHandle(handle string) (*ct.Handle, error) {
	h := &ct.Handle{}
	err := r.db.QueryRow(`SELECT handle, account, kind FROM handles WHERE handle=$1`, handle).Scan(&h.Handle, &h.Account, &h.Kind)
	if err == pgx.ErrNoRows {
		return nil, ErrNotFound
	}
	return h, err
}

func (r *TenancyRepo) PutMembership(m ct.Membership) error {
	return r.db.Exec(`
		INSERT INTO memberships (user_id, subject, role) VALUES ($1, $2, $3)
		ON CONFLICT (user_id, subject) DO UPDATE SET role = EXCLUDED.role`,
		m.UserID, m.Subject, m.Role)
}

func (r *TenancyRepo) DeleteMembership(userID, subject string) error {
	return r.db.Exec(`DELETE FROM memberships WHERE user_id=$1 AND subject=$2`, userID, subject)
}

func (r *TenancyRepo) ListMemberships(userID string) ([]ct.Membership, error) {
	rows, err := r.db.Query(`SELECT user_id, subject, role FROM memberships WHERE user_id=$1 ORDER BY subject`, userID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []ct.Membership
	for rows.Next() {
		var m ct.Membership
		if err := rows.Scan(&m.UserID, &m.Subject, &m.Role); err != nil {
			return nil, err
		}
		out = append(out, m)
	}
	return out, rows.Err()
}

func (r *TenancyRepo) CreatePAT(userID, id, name, scopes, hash string, expires *time.Time) (*ct.AccessTokenRecord, error) {
	rec := &ct.AccessTokenRecord{ID: id, Name: name, Scopes: scopes, ExpiresAt: expires}
	err := r.db.QueryRow(`
		INSERT INTO personal_access_tokens (id, user_id, name, scopes, token_hash, expires_at)
		VALUES ($1, $2, $3, $4, $5, $6) RETURNING created_at`,
		id, userID, name, scopes, hash, expires).Scan(&rec.CreatedAt)
	return rec, err
}

func (r *TenancyRepo) ListPATs(userID string) ([]ct.AccessTokenRecord, error) {
	rows, err := r.db.Query(`
		SELECT id, name, scopes, expires_at, revoked_at, created_at
		FROM personal_access_tokens WHERE user_id=$1 ORDER BY created_at`, userID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []ct.AccessTokenRecord
	for rows.Next() {
		var rec ct.AccessTokenRecord
		if err := rows.Scan(&rec.ID, &rec.Name, &rec.Scopes, &rec.ExpiresAt, &rec.RevokedAt, &rec.CreatedAt); err != nil {
			return nil, err
		}
		out = append(out, rec)
	}
	return out, rows.Err()
}

func (r *TenancyRepo) RevokePAT(userID, id string) error {
	err := r.db.Exec(`UPDATE personal_access_tokens SET revoked_at=now() WHERE id=$1 AND user_id=$2 AND revoked_at IS NULL`, id, userID)
	return err
}

// PATPrincipal is a token lookup that passed hash, expiry, and revocation checks.
type PATPrincipal struct {
	UserID string
	Email  string
	Scopes string
}

func (r *TenancyRepo) LookupPAT(hash string, now time.Time) (*PATPrincipal, error) {
	p := &PATPrincipal{}
	var disabled, suspended bool
	err := r.caller.QueryRow(`
		SELECT u.id, u.email, t.scopes, u.disabled, u.suspended
		FROM personal_access_tokens t
		JOIN users u ON u.id = t.user_id
		WHERE t.token_hash=$1 AND t.revoked_at IS NULL AND (t.expires_at IS NULL OR t.expires_at > $2)`,
		hash, now).Scan(&p.UserID, &p.Email, &p.Scopes, &disabled, &suspended)
	if err == pgx.ErrNoRows {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	if disabled || suspended {
		return nil, ErrNotFound
	}
	accSuspended, err := r.AccountSuspended("user:" + p.UserID)
	if err != nil {
		return nil, err
	}
	if accSuspended {
		return nil, ErrNotFound
	}
	return p, nil
}

func (r *TenancyRepo) GetQuota(account string) (*ct.AccountQuota, error) {
	q := &ct.AccountQuota{Account: account}
	err := r.db.QueryRow(`
		SELECT max_apps, max_processes, max_memory_mb, max_resources, max_collaborators
		FROM account_quotas WHERE account=$1`, account).Scan(&q.MaxApps, &q.MaxProcesses, &q.MaxMemoryMB, &q.MaxResources, &q.MaxCollaborators)
	if err == pgx.ErrNoRows {
		return nil, ErrNotFound
	}
	return q, err
}

func (r *TenancyRepo) SetQuota(q *ct.AccountQuota) error {
	return r.db.Exec(`
		INSERT INTO account_quotas (account, max_apps, max_processes, max_memory_mb, max_resources, max_collaborators)
		VALUES ($1, $2, $3, $4, $5, $6)
		ON CONFLICT (account) DO UPDATE SET
			max_apps=EXCLUDED.max_apps, max_processes=EXCLUDED.max_processes, max_memory_mb=EXCLUDED.max_memory_mb,
			max_resources=EXCLUDED.max_resources, max_collaborators=EXCLUDED.max_collaborators`,
		q.Account, q.MaxApps, q.MaxProcesses, q.MaxMemoryMB, q.MaxResources, q.MaxCollaborators)
}

// GetClusterPolicy returns the stored deploy policy (zero value when unset).
func (r *TenancyRepo) GetClusterPolicy() (*ct.ClusterPolicy, error) {
	var raw []byte
	var updatedAt time.Time
	err := r.db.QueryRow(`SELECT policy, updated_at FROM cluster_policy WHERE id = 1`).Scan(&raw, &updatedAt)
	if err == pgx.ErrNoRows {
		return &ct.ClusterPolicy{}, nil
	}
	if err != nil {
		return nil, err
	}
	p := &ct.ClusterPolicy{}
	if len(raw) > 0 {
		if err := json.Unmarshal(raw, p); err != nil {
			return nil, err
		}
	}
	p.UpdatedAt = &updatedAt
	return p, nil
}

// SetClusterPolicy replaces the stored deploy policy.
func (r *TenancyRepo) SetClusterPolicy(p *ct.ClusterPolicy) error {
	stored := *p
	stored.UpdatedAt = nil
	raw, err := json.Marshal(&stored)
	if err != nil {
		return err
	}
	var updatedAt time.Time
	if err := r.db.QueryRow(`
		INSERT INTO cluster_policy (id, policy, updated_at) VALUES (1, $1, now())
		ON CONFLICT (id) DO UPDATE SET policy = EXCLUDED.policy, updated_at = now()
		RETURNING updated_at`, raw).Scan(&updatedAt); err != nil {
		return err
	}
	p.UpdatedAt = &updatedAt
	return nil
}

func (r *TenancyRepo) SetAccountSuspended(account string, suspended bool) error {
	if suspended {
		return r.db.Exec(`
			INSERT INTO account_state (account, suspended, suspended_at) VALUES ($1, true, now())
			ON CONFLICT (account) DO UPDATE SET suspended=true, suspended_at=now()`, account)
	}
	return r.db.Exec(`
		INSERT INTO account_state (account, suspended, suspended_at) VALUES ($1, false, NULL)
		ON CONFLICT (account) DO UPDATE SET suspended=false, suspended_at=NULL`, account)
}

func (r *TenancyRepo) AccountSuspended(account string) (bool, error) {
	var suspended bool
	err := r.caller.QueryRow(`SELECT suspended FROM account_state WHERE account=$1`, account).Scan(&suspended)
	if err == pgx.ErrNoRows {
		return false, nil
	}
	return suspended, err
}

// SuspendedAccounts is the subset of accounts that is suspended, in one
// query.
func (r *TenancyRepo) SuspendedAccounts(accounts []string) (map[string]bool, error) {
	out := map[string]bool{}
	if len(accounts) == 0 {
		return out, nil
	}
	rows, err := r.db.Query(`SELECT account FROM account_state WHERE suspended AND account = ANY($1::text[])`, accounts)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var account string
		if err := rows.Scan(&account); err != nil {
			return nil, err
		}
		out[account] = true
	}
	return out, rows.Err()
}

// ListUserAccountCollaborations maps each account userID collaborates on to
// the role, the rows ListAccountCollaborators returns for that user. The id
// is compared as text, as accessForAccount compares it, so an id that is
// not a uuid matches nothing instead of failing.
func (r *TenancyRepo) ListUserAccountCollaborations(userID string) (map[string]string, error) {
	rows, err := r.db.Query(`
		SELECT c.account, c.role
		FROM account_collaborators c JOIN users u ON u.id=c.user_id
		WHERE c.user_id::text = $1`, userID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]string{}
	for rows.Next() {
		var account, role string
		if err := rows.Scan(&account, &role); err != nil {
			return nil, err
		}
		out[account] = role
	}
	return out, rows.Err()
}

func (r *TenancyRepo) UpsertAccountCollaborator(account, userID, role string) error {
	return r.db.Exec(`
		INSERT INTO account_collaborators (account, user_id, role) VALUES ($1, $2, $3)
		ON CONFLICT (account, user_id) DO UPDATE SET role=EXCLUDED.role`, account, userID, role)
}

func (r *TenancyRepo) DeleteAccountCollaborator(account, userID string) error {
	return r.db.Exec(`DELETE FROM account_collaborators WHERE account=$1 AND user_id=$2`, account, userID)
}

func (r *TenancyRepo) ListAccountCollaborators(account string) ([]ct.Collaborator, error) {
	return r.listCollaborators(`
		SELECT c.user_id, u.handle, u.email, c.role
		FROM account_collaborators c JOIN users u ON u.id=c.user_id
		WHERE c.account=$1 ORDER BY u.email`, account)
}

func (r *TenancyRepo) UpsertAppCollaborator(appID, userID, role string) error {
	return r.db.Exec(`
		INSERT INTO app_collaborators (app_id, user_id, role) VALUES ($1, $2, $3)
		ON CONFLICT (app_id, user_id) DO UPDATE SET role=EXCLUDED.role`, appID, userID, role)
}

func (r *TenancyRepo) DeleteAppCollaborator(appID, userID string) error {
	return r.db.Exec(`DELETE FROM app_collaborators WHERE app_id=$1 AND user_id=$2`, appID, userID)
}

func (r *TenancyRepo) ListAppCollaborators(appID string) ([]ct.Collaborator, error) {
	return r.listCollaborators(`
		SELECT c.user_id, u.handle, u.email, c.role
		FROM app_collaborators c JOIN users u ON u.id=c.user_id
		WHERE c.app_id=$1 ORDER BY u.email`, appID)
}

func (r *TenancyRepo) listCollaborators(sql, arg string) ([]ct.Collaborator, error) {
	rows, err := r.db.Query(sql, arg)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []ct.Collaborator
	for rows.Next() {
		var c ct.Collaborator
		if err := rows.Scan(&c.UserID, &c.Handle, &c.Email, &c.Role); err != nil {
			return nil, err
		}
		out = append(out, c)
	}
	return out, rows.Err()
}

func (r *TenancyRepo) CountCollaborators(account string) (int, error) {
	var n int
	err := r.db.QueryRow(`SELECT COUNT(*) FROM account_collaborators WHERE account=$1`, account).Scan(&n)
	return n, err
}

func (r *TenancyRepo) CountResources(account string) (int, error) {
	var n int
	err := r.db.QueryRow(`SELECT COUNT(*) FROM resources WHERE owner_account=$1 AND deleted_at IS NULL`, account).Scan(&n)
	return n, err
}

// ErrDomainClaimed is returned by InsertDomain when another account holds
// the hostname: its claim is verified, or unverified and younger than the
// hold.
var ErrDomainClaimed = errors.New("hostname is already claimed by another account")

// InsertDomain stores a claim with a new token. The owner may always
// re-claim (a new token, verification cleared); that keeps the first
// claimed_at while the hold is running, so an owner cannot extend it by
// claiming again. Another account may replace only an unverified claim
// whose claimed_at is older than hold (CORE-55).
func (r *TenancyRepo) InsertDomain(hostname, owner, token string, hold time.Duration, rotate bool) error {
	err := r.db.QueryRow(`
		INSERT INTO verified_domains (hostname, owner_account, token, verified_at, claimed_at)
		VALUES ($1, $2, $3, NULL, now())
		ON CONFLICT (hostname) DO UPDATE SET owner_account=EXCLUDED.owner_account, token=EXCLUDED.token, verified_at=NULL, checked_at=NULL,
			claimed_at = CASE
				WHEN verified_domains.owner_account=EXCLUDED.owner_account
					AND verified_domains.claimed_at >= now() - $4::bigint * interval '1 second'
				THEN verified_domains.claimed_at ELSE now() END
		WHERE (verified_domains.owner_account=EXCLUDED.owner_account AND ($5 OR verified_domains.verified_at IS NULL))
			OR (verified_domains.verified_at IS NULL AND verified_domains.claimed_at < now() - $4::bigint * interval '1 second')
		RETURNING hostname`,
		hostname, owner, token, int64(hold/time.Second), rotate).Scan(&hostname)
	if err == pgx.ErrNoRows {
		// The owner of a verified name keeps it as it is (CORE-55-F2).
		if d, err := r.GetDomain(hostname); err == nil && d.OwnerAccount == owner && d.VerifiedAt != nil {
			return nil
		}
		return ErrDomainClaimed
	}
	return err
}

const domainColumns = `hostname, owner_account, token, verified_at, claimed_at, checked_at`

func scanDomain(s postgres.Scanner) (*ct.DomainVerification, error) {
	d := &ct.DomainVerification{}
	var claimed time.Time
	if err := s.Scan(&d.Hostname, &d.OwnerAccount, &d.Token, &d.VerifiedAt, &claimed, &d.CheckedAt); err != nil {
		return nil, err
	}
	d.ClaimedAt = &claimed
	return d, nil
}

func (r *TenancyRepo) GetDomain(hostname string) (*ct.DomainVerification, error) {
	d, err := scanDomain(r.db.QueryRow(`SELECT `+domainColumns+` FROM verified_domains WHERE hostname=$1`, hostname))
	if err == pgx.ErrNoRows {
		return nil, ErrNotFound
	}
	return d, err
}

// ListDomains returns the claims of owner, or every claim when owner is
// empty, sorted by hostname.
func (r *TenancyRepo) ListDomains(owner string) ([]*ct.DomainVerification, error) {
	rows, err := r.db.Query(`SELECT `+domainColumns+` FROM verified_domains WHERE $1 = '' OR owner_account = $1 ORDER BY hostname`, owner)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []*ct.DomainVerification{}
	for rows.Next() {
		d, err := scanDomain(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, d)
	}
	return out, rows.Err()
}

// DeleteDomain removes a claim, verified or not.
func (r *TenancyRepo) DeleteDomain(hostname string) error {
	err := r.db.QueryRow(`DELETE FROM verified_domains WHERE hostname=$1 RETURNING hostname`, hostname).Scan(&hostname)
	if err == pgx.ErrNoRows {
		return ErrNotFound
	}
	return err
}

// MarkDomainVerified records a matching TXT check: verified_at and
// checked_at are both set to at.
func (r *TenancyRepo) MarkDomainVerified(hostname string, at time.Time) error {
	err := r.db.QueryRow(`UPDATE verified_domains SET verified_at=$2, checked_at=$2 WHERE hostname=$1 RETURNING hostname`, hostname, at).Scan(&hostname)
	if err == pgx.ErrNoRows {
		return ErrNotFound
	}
	return err
}

// MarkDomainChecked moves checked_at after a re-check found the record
// again. It changes nothing when the claim was re-claimed (new token) or
// unverified meanwhile.
func (r *TenancyRepo) MarkDomainChecked(hostname, token string, at time.Time) error {
	return r.db.Exec(`UPDATE verified_domains SET checked_at=$3 WHERE hostname=$1 AND token=$2 AND verified_at IS NOT NULL`, hostname, token, at)
}

// ClearDomainVerification unverifies a claim whose TXT record a re-check
// no longer found (CORE-56). The claim, token and claimed_at stay, so the
// owner can publish the record and check again. It reports whether the row
// changed; a re-claim (new token) meanwhile is left alone.
func (r *TenancyRepo) ClearDomainVerification(hostname, token string) (bool, error) {
	err := r.db.QueryRow(`UPDATE verified_domains SET verified_at=NULL, checked_at=NULL WHERE hostname=$1 AND token=$2 AND verified_at IS NOT NULL RETURNING hostname`, hostname, token).Scan(&hostname)
	if err == pgx.ErrNoRows {
		return false, nil
	}
	return err == nil, err
}

// VerifiedDomains returns the verified claims of owner. Callers decide from
// CheckedAt whether each one is fresh enough to trust.
func (r *TenancyRepo) VerifiedDomains(owner string) ([]*ct.DomainVerification, error) {
	rows, err := r.db.Query(`SELECT `+domainColumns+` FROM verified_domains WHERE owner_account=$1 AND verified_at IS NOT NULL ORDER BY hostname`, owner)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []*ct.DomainVerification
	for rows.Next() {
		d, err := scanDomain(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, d)
	}
	return out, rows.Err()
}

// Audit writes a core_audit row. data passes through redact.Value first, so
// a secret-named field (password, key, token, secret, ...) is stored as
// "[redacted]" even if a handler hands over a request body.
func (r *TenancyRepo) Audit(actor, action, account, appID string, data interface{}) error {
	raw, err := redact.Value(data)
	if err != nil {
		return err
	}
	var app interface{}
	if appID != "" {
		app = appID
	}
	var acct interface{}
	if account != "" {
		acct = account
	}
	return r.db.Exec(`INSERT INTO core_audit (actor, action, account, app_id, data) VALUES ($1, $2, $3, $4, $5)`,
		actor, action, acct, app, raw)
}

// ListAudit returns up to limit core_audit rows with id > afterID, oldest first.
func (r *TenancyRepo) ListAudit(afterID int64, limit int) ([]*ct.AuditEntry, error) {
	if limit <= 0 || limit > 1000 {
		limit = 1000
	}
	rows, err := r.db.Query(`
		SELECT id, at, actor, action, COALESCE(account, ''), COALESCE(app_id::text, ''), data
		FROM core_audit WHERE id > $1 ORDER BY id LIMIT $2`, afterID, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []*ct.AuditEntry{}
	for rows.Next() {
		e := &ct.AuditEntry{}
		var raw []byte
		if err := rows.Scan(&e.ID, &e.At, &e.Actor, &e.Action, &e.Account, &e.AppID, &raw); err != nil {
			return nil, err
		}
		if len(raw) > 0 {
			e.Data = json.RawMessage(raw)
		}
		out = append(out, e)
	}
	return out, rows.Err()
}

// PruneAudit deletes core_audit rows older than before with id <= maxID and
// returns how many were removed.
func (r *TenancyRepo) PruneAudit(before time.Time, maxID int64) (int64, error) {
	var n int64
	err := r.db.QueryRow(`
		WITH d AS (DELETE FROM core_audit WHERE at < $1 AND id <= $2 RETURNING 1)
		SELECT count(*) FROM d`, before, maxID).Scan(&n)
	return n, err
}

func (r *TenancyRepo) AccessibleApps(userID string) ([]AppAccess, error) {
	rows, err := r.caller.Query(`
		SELECT a.app_id, a.name, COALESCE(a.owner_account, ''),
			COALESCE(ac.role, ''), COALESCE(ap.role, ''),
			COALESCE(m.role, ''), COALESCE(am.role, ''),
			COALESCE(st.suspended, false)
		FROM apps a
		LEFT JOIN account_collaborators ac ON ac.account = a.owner_account AND ac.user_id = $1
		LEFT JOIN app_collaborators ap ON ap.app_id = a.app_id AND ap.user_id = $1
		LEFT JOIN memberships m ON m.user_id = $1 AND m.subject = a.owner_account
		LEFT JOIN memberships am ON am.user_id = $1 AND am.subject = 'app:' || a.app_id::text
		LEFT JOIN account_state st ON st.account = a.owner_account
		WHERE a.deleted_at IS NULL
		AND (
			a.owner_account = $2
			OR ac.user_id IS NOT NULL
			OR ap.user_id IS NOT NULL
			OR m.user_id IS NOT NULL
			OR am.user_id IS NOT NULL
		)`, userID, "user:"+userID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []AppAccess
	for rows.Next() {
		var row AppAccess
		if err := rows.Scan(&row.AppID, &row.Name, &row.OwnerAccount, &row.AccountRole, &row.AppRole, &row.OrgRole, &row.AppLedgerRole, &row.OwnerSuspended); err != nil {
			return nil, err
		}
		out = append(out, row)
	}
	return out, rows.Err()
}

// moveResources + a condition + moveResourcesTo gives resources to account $2.
// Tenant backups stay stored under the account they were made for. A backup
// without one (from an older controller) is of the account the resource has
// until now, so that is written down first (NEW-118).
const (
	moveResources = `
		WITH moved AS (
			SELECT resource_id, COALESCE(owner_account, '') AS owner FROM resources WHERE deleted_at IS NULL AND `
	moveResourcesTo = `
			ORDER BY resource_id FOR UPDATE
		), kept AS (
			UPDATE tenant_backup_dumps d SET owner_account = moved.owner FROM moved
			WHERE d.resource_id = moved.resource_id AND d.owner_account IS NULL
		)
		UPDATE resources r SET owner_account=$2 FROM moved WHERE r.resource_id = moved.resource_id`
)

func (r *TenancyRepo) SetResourceOwner(resourceID, owner string) error {
	return setResourceOwner(r.db.Exec, resourceID, owner)
}

func setResourceOwner(exec func(string, ...interface{}) error, resourceID, owner string) error {
	return exec(moveResources+`resource_id=$1`+moveResourcesTo, resourceID, owner)
}

// TransferApp gives the app and its resources to the account owner.
func (r *TenancyRepo) TransferApp(appID, owner string) error {
	return r.TransferApps([]string{appID}, owner)
}

// TransferApps gives all of the apps and their resources to the account owner, or none. It
// locks all apps before the first resource, as holdApps does: an attach to the last app can
// wait for a resource of the first one.
func (r *TenancyRepo) TransferApps(appIDs []string, owner string) error {
	appIDs = slices.Compact(slices.Sorted(slices.Values(appIDs))) // in one order, or two of these could wait for each other
	tx, err := r.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err := lockAppOwner(tx, owner); err != nil {
		return err
	}
	var moved []*ct.App
	for _, appID := range appIDs {
		app, err := selectApp(tx, appID, true)
		if err != nil {
			return err
		}
		if err := tx.Exec(`UPDATE apps SET owner_account=$2, updated_at=now() WHERE app_id=$1`, appID, owner); err != nil {
			return err
		}
		if app.OwnerAccount != owner {
			app.OwnerAccount = owner
			moved = append(moved, app)
		}
	}
	if err := tx.Exec(moveResources+`resource_id IN (
			SELECT resource_id FROM app_resources WHERE app_id = ANY($1::text[]::uuid[]) AND deleted_at IS NULL
		)`+moveResourcesTo, appIDs, owner); err != nil {
		return err
	}
	// With the resources locked: whoever attaches one of them now waits, and sees the new owner.
	if err := checkSharedResources(tx, appIDs, owner); err != nil {
		return err
	}
	// The last thing before the commit: see serviceNamesLock.
	if err := lockTransferredNames(tx, moved); err != nil {
		return err
	}
	return tx.Commit()
}

// checkSharedResources refuses a transfer when one of the apps has a resource with an app that
// is not one of them and stays in another account.
func checkSharedResources(tx *postgres.DBTx, appIDs []string, newOwner string) error {
	var n int
	err := tx.QueryRow(`
		SELECT COUNT(*) FROM app_resources ar
		JOIN resources res ON res.resource_id = ar.resource_id AND res.deleted_at IS NULL
		WHERE ar.app_id = ANY($1::text[]::uuid[]) AND ar.deleted_at IS NULL
		AND EXISTS (
			SELECT 1 FROM app_resources ar2
			JOIN apps a2 ON a2.app_id = ar2.app_id
			WHERE ar2.resource_id = res.resource_id AND ar2.deleted_at IS NULL AND ar2.app_id <> ALL($1::text[]::uuid[])
			AND COALESCE(a2.owner_account, '') <> $2
		)`, appIDs, newOwner).Scan(&n)
	if err == nil && n > 0 {
		err = httphelper.JSONError{Code: httphelper.ConflictErrorCode, Message: "detach resources shared with another account before transfer"}
	}
	return err
}

// AccountUsage is current consumption for quota checks.
type AccountUsage struct {
	Apps          int
	Processes     int
	MemoryMB      int
	Resources     int
	Collaborators int
}

func (r *TenancyRepo) Usage(account string) (AccountUsage, error) {
	var u AccountUsage
	if err := r.db.QueryRow(`SELECT COUNT(*) FROM apps WHERE owner_account=$1 AND deleted_at IS NULL`, account).Scan(&u.Apps); err != nil {
		return u, err
	}
	if err := r.db.QueryRow(`SELECT COUNT(*) FROM resources WHERE owner_account=$1 AND deleted_at IS NULL`, account).Scan(&u.Resources); err != nil {
		return u, err
	}
	if err := r.db.QueryRow(`SELECT COUNT(*) FROM account_collaborators WHERE account=$1`, account).Scan(&u.Collaborators); err != nil {
		return u, err
	}
	rows, err := r.db.Query(`
		SELECT r.processes, f.processes
		FROM apps a
		JOIN releases r ON r.release_id = a.release_id
		JOIN formations f ON f.app_id = a.app_id AND f.release_id = a.release_id AND f.deleted_at IS NULL
		WHERE a.owner_account=$1 AND a.deleted_at IS NULL AND r.deleted_at IS NULL`, account)
	if err != nil {
		return u, err
	}
	defer rows.Close()
	for rows.Next() {
		var procRaw, formRaw []byte
		if err := rows.Scan(&procRaw, &formRaw); err != nil {
			return u, err
		}
		procs, mem := usageFromFormation(procRaw, formRaw)
		u.Processes += procs
		u.MemoryMB += mem
	}
	return u, rows.Err()
}

func usageFromFormation(procRaw, formRaw []byte) (procs, memoryMB int) {
	var types map[string]ct.ProcessType
	var counts map[string]int
	if err := json.Unmarshal(procRaw, &types); err != nil {
		return 0, 0
	}
	if err := json.Unmarshal(formRaw, &counts); err != nil {
		return 0, 0
	}
	for name, n := range counts {
		if n <= 0 {
			continue
		}
		procs += n
		spec := types[name].Resources[resource.TypeMemory]
		var bytes int64
		if spec.Limit != nil {
			bytes = *spec.Limit
		} else if spec.Request != nil {
			bytes = *spec.Request
		}
		memoryMB += n * int((bytes+1024*1024-1)/(1024*1024))
	}
	return procs, memoryMB
}

// OneOffJob is a one-off job counted toward an account quota.
type OneOffJob struct {
	UUID     string
	MemoryMB int64
}

// ActiveOneOffs lists the account's one-off jobs that hold a process: those that are
// pending, starting, up, or stopping, and those that HoldOneOff has just admitted. A
// one-off is a job_cache row the controller stamped with ct.JobMetaOneOffMemoryMB when it
// admitted the job. Formation jobs never carry that key, and tenants cannot set it.
func (r *TenancyRepo) ActiveOneOffs(account string) ([]OneOffJob, error) {
	if r == nil || r.db == nil || account == "" {
		return nil, nil
	}
	return activeOneOffs(r.db, account)
}

func activeOneOffs(q rowsQuerier, account string) ([]OneOffJob, error) {
	// A hold ends with the first row of its job, also when this says that the job is down.
	rows, err := q.Query(`
		SELECT j.job_id::text, (j.meta ->> $2)::bigint
		FROM job_cache j
		JOIN apps a ON a.app_id = j.app_id
		WHERE a.owner_account = $1 AND a.deleted_at IS NULL
		  AND j.state IN ('pending', 'starting', 'up', 'stopping')
		  AND (j.meta ->> $2) ~ '^[0-9]{1,12}$'
		UNION ALL
		SELECT h.job_id::text, h.memory_mb FROM one_off_holds h
		WHERE h.account = $1 AND h.expires_at > now()
		  AND NOT EXISTS (SELECT 1 FROM job_cache j WHERE j.job_id = h.job_id)`, account, ct.JobMetaOneOffMemoryMB)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []OneOffJob
	for rows.Next() {
		var j OneOffJob
		if err := rows.Scan(&j.UUID, &j.MemoryMB); err != nil {
			return nil, err
		}
		out = append(out, j)
	}
	return out, rows.Err()
}

// oneOffHoldLock is the first key of the advisory lock of an account's one-offs. The
// second one is the hash of the account.
const oneOffHoldLock = 83420191

// HoldOneOff admits job unless allow refuses it because of the active one-offs of the
// account. The scheduler normally writes the job's row within a second. Until then, but not
// longer than ttl, the job counts through its hold, for every controller process. The
// requests of one account are admitted one after the other. allow must not use the
// database: it could wait for a connection that the requests that wait here have.
func (r *TenancyRepo) HoldOneOff(account string, job OneOffJob, ttl time.Duration, allow func(active []OneOffJob) error) error {
	tx, err := r.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err := tx.QueryRow("SELECT pg_advisory_xact_lock($1::int, hashtext($2))::text", oneOffHoldLock, account).Scan(new(string)); err != nil {
		return err
	}
	active, err := activeOneOffs(tx, account)
	if err != nil {
		return err
	}
	if err := allow(active); err != nil {
		return err
	}
	// The old holds of any account. Another request can be deleting them already.
	if err := tx.Exec(`DELETE FROM one_off_holds WHERE job_id IN (
		SELECT job_id FROM one_off_holds WHERE expires_at <= now() FOR UPDATE SKIP LOCKED)`); err != nil {
		return err
	}
	if err := tx.Exec(`INSERT INTO one_off_holds (job_id, account, memory_mb, expires_at)
		VALUES ($1, $2, $3, now() + $4::bigint * interval '1 millisecond')`, job.UUID, account, job.MemoryMB, ttl.Milliseconds()); err != nil {
		return err
	}
	return tx.Commit()
}

// DropOneOffHold ends the hold of a job that did not start.
func (r *TenancyRepo) DropOneOffHold(jobID string) error {
	return r.db.Exec(`DELETE FROM one_off_holds WHERE job_id = $1`, jobID)
}

var jobUUIDPattern = regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$`)

// KnownJobs reports which of these job UUIDs have a job_cache row in any
// state. Malformed ids are skipped.
func (r *TenancyRepo) KnownJobs(uuids []string) (map[string]bool, error) {
	out := make(map[string]bool, len(uuids))
	if r == nil || r.db == nil || len(uuids) == 0 {
		return out, nil
	}
	ids := make([]string, 0, len(uuids))
	for _, id := range uuids {
		if jobUUIDPattern.MatchString(id) {
			ids = append(ids, id)
		}
	}
	if len(ids) == 0 {
		return out, nil
	}
	rows, err := r.db.Query(`SELECT job_id::text FROM job_cache WHERE job_id = ANY($1::text[]::uuid[])`, ids)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		out[id] = true
	}
	return out, rows.Err()
}

// RunnableFormation is a non-deleted formation whose process counts sum to
// more than zero. Release is the formation's own release, not apps.release_id,
// so an old release still being scheduled is included.
type RunnableFormation struct {
	AppID     string
	ReleaseID string
	Owner     string
	Processes map[string]int
	Tags      map[string]map[string]string
	Types     map[string]ct.ProcessType
}

// RunnableFormations lists the formations the scheduler can run for account.
// The inclusion predicate matches formation_list_active.
func (r *TenancyRepo) RunnableFormations(account string) ([]RunnableFormation, error) {
	if r == nil || r.db == nil || account == "" {
		return nil, nil
	}
	rows, err := r.db.Query(`
		SELECT f.app_id::text, f.release_id::text, COALESCE(a.owner_account, ''),
		       f.processes, f.tags, r.processes
		FROM formations f
		JOIN apps a ON a.app_id = f.app_id
		JOIN releases r ON r.release_id = f.release_id
		WHERE f.deleted_at IS NULL
		  AND COALESCE(a.owner_account, '') = $1
		  AND (f.app_id, f.release_id) IN (
		    SELECT app_id, release_id
		    FROM formations, json_each_text(formations.processes::json)
		    WHERE processes != 'null'
		    GROUP BY app_id, release_id
		    HAVING SUM(value::int) > 0
		  )`, account)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []RunnableFormation
	for rows.Next() {
		var procRaw, tagRaw, typeRaw []byte
		var row RunnableFormation
		if err := rows.Scan(&row.AppID, &row.ReleaseID, &row.Owner, &procRaw, &tagRaw, &typeRaw); err != nil {
			return nil, err
		}
		if len(procRaw) > 0 {
			if err := json.Unmarshal(procRaw, &row.Processes); err != nil {
				return nil, err
			}
		}
		if len(tagRaw) > 0 {
			if err := json.Unmarshal(tagRaw, &row.Tags); err != nil {
				return nil, err
			}
		}
		if len(typeRaw) > 0 {
			if err := json.Unmarshal(typeRaw, &row.Types); err != nil {
				return nil, err
			}
		}
		out = append(out, row)
	}
	return out, rows.Err()
}
