package types

import (
	"encoding/json"
	"time"
)

// TenancySettings is the cluster tenancy mode. SignupEnabled stays false
// unless an operator sets it; switching to hosted does not enable signup.
type TenancySettings struct {
	Mode          string `json:"mode"`
	SignupEnabled bool   `json:"signup_enabled"`
}

// TenancyModeUpdate is the PUT /tenancy body. Force is the cluster-key-only
// override for the hosted → self_hosted refuse while a non-system app still
// has an owner_account. It is recorded as tenancy.force_self_hosted.
type TenancyModeUpdate struct {
	Mode  string `json:"mode"`
	Force bool   `json:"force,omitempty"`
}

// WorkloadPlacement is cluster_settings.workload_placement. mixed is today's
// scheduler. split places by the host tag flynn-role. It is not a region.
type WorkloadPlacement struct {
	Mode string `json:"mode"`
}

// DefaultEventRetentionDays is how long a cluster keeps its events when nobody set it.
const DefaultEventRetentionDays = 90

// MaxEventRetentionDays is the longest time that can be set, a hundred years.
const MaxEventRetentionDays = 36500

// EventRetention is cluster_settings.event_retention_days: the controller deletes older
// events, apart from the ones that it still reads. 0 keeps all.
type EventRetention struct {
	Days int `json:"days"`
}

// PostgresAvailability is cluster_settings.postgres_continuous_availability.
// system keeps one platform replica per primary. manual does not.
// Tenancy mode does not change it after the initial default.
type PostgresAvailability struct {
	Mode string `json:"mode"`
}

// MySQLAvailability is cluster_settings.mysql_continuous_availability.
// system keeps one platform replica per primary. manual does not.
// Tenancy mode does not change it after the initial default.
type MySQLAvailability struct {
	Mode string `json:"mode"`
}

// RedisAvailability is cluster_settings.redis_continuous_availability.
// system keeps one platform replica per primary. manual does not.
// Tenancy mode does not change it after the initial default.
type RedisAvailability struct {
	Mode string `json:"mode"`
}

// MongoDBAvailability is cluster_settings.mongodb_continuous_availability.
// system grows each resource one member at a time up to three on three hosts.
// manual does not. Tenancy mode does not change it after the initial default.
type MongoDBAvailability struct {
	Mode string `json:"mode"`
}

// KafkaAvailability is cluster_settings.kafka_continuous_availability.
// system grows each resource one member at a time up to three on three hosts.
// manual does not. Tenancy mode does not change it after the initial default.
type KafkaAvailability struct {
	Mode string `json:"mode"`
}

// ClickHouseAvailability is cluster_settings.clickhouse_continuous_availability.
// system grows each resource one member at a time up to three on three hosts.
// manual does not. Tenancy mode does not change it after the initial default.
type ClickHouseAvailability struct {
	Mode string `json:"mode"`
}

// AppDomain is the hostname suffix for apps. Domain is the operator override;
// empty means new apps use ClusterDomain (the domain Flynn itself runs on).
// Effective is the suffix actually appended to app names.
type AppDomain struct {
	Domain        string `json:"domain"`
	Effective     string `json:"effective"`
	ClusterDomain string `json:"cluster_domain"`
}

// ClusterPolicy is the deploy policy pushed by the enterprise plugin. The
// zero value applies no restrictions. Only non-system apps are checked.
// Enforced is set by the controller on reads: the stored policy only applies
// while the enterprise plugin is installed.
type ClusterPolicy struct {
	DefaultRuntime      string     `json:"default_runtime,omitempty"`
	RequireGitHubChecks bool       `json:"require_github_checks"`
	DisableCustomCPU    bool       `json:"disable_custom_cpu"`
	AllowedBuildpacks   []string   `json:"allowed_buildpacks,omitempty"`
	ImageAllowlist      []string   `json:"image_allowlist,omitempty"`
	Enforced            bool       `json:"enforced"`
	UpdatedAt           *time.Time `json:"updated_at,omitempty"`
}

// AuditEntry is one core_audit row: a privileged controller action.
type AuditEntry struct {
	ID      int64           `json:"id"`
	At      time.Time       `json:"at"`
	Actor   string          `json:"actor"`
	Action  string          `json:"action"`
	Account string          `json:"account,omitempty"`
	AppID   string          `json:"app_id,omitempty"`
	Data    json.RawMessage `json:"data,omitempty"`
}

// User is a controller identity. PasswordHash is never serialized.
type User struct {
	ID            string     `json:"id"`
	Handle        string     `json:"handle"`
	Email         string     `json:"email"`
	PasswordHash  string     `json:"-"`
	ClusterAdmin  bool       `json:"cluster_admin"`
	Disabled      bool       `json:"disabled"`
	Suspended     bool       `json:"suspended"`
	EmailVerified bool       `json:"email_verified"`
	CreatedAt     *time.Time `json:"created_at,omitempty"`
	UpdatedAt     *time.Time `json:"updated_at,omitempty"`
	// TokensValidAfter is when the password last changed. Login tokens
	// signed before it are refused.
	TokensValidAfter *time.Time `json:"tokens_valid_after,omitempty"`
}

// WhoAmI is the authenticated caller.
type WhoAmI struct {
	User
	Account string `json:"account"`
}

// CallerGrants is GET /whoami/grants: the caller's grants after the
// controller expands its credential (a login token or a personal access
// token) from the apps its user can reach. Grants are keyed by app id only.
// gitreceive asks for it on a tenant's behalf, since a tenant's login token
// names the user and carries no grants of its own.
type CallerGrants struct {
	UserID       string           `json:"user_id"`
	ClusterAdmin bool             `json:"cluster_admin"`
	AppGrants    []CallerAppGrant `json:"app_grants"`
}

// CallerAppGrant is one app's permissions in CallerGrants.
type CallerAppGrant struct {
	AppID       string   `json:"app_id"`
	Permissions []string `json:"permissions"`
}

// UserCreate is POST /users.
type UserCreate struct {
	Email        string `json:"email"`
	Handle       string `json:"handle"`
	Password     string `json:"password"`
	ClusterAdmin bool   `json:"cluster_admin"`
}

// UserPatch is PATCH /users/:id. Nil fields are left unchanged.
type UserPatch struct {
	Disabled      *bool   `json:"disabled"`
	ClusterAdmin  *bool   `json:"cluster_admin"`
	Handle        *string `json:"handle"`
	Email         *string `json:"email"`
	EmailVerified *bool   `json:"email_verified"`
	Suspended     *bool   `json:"suspended"`
	Password      *string `json:"password"`
}

// Handle is a row in the shared handle namespace.
type Handle struct {
	Handle  string `json:"handle"`
	Account string `json:"account"`
	Kind    string `json:"kind"`
}

// Membership is one ledger row the enterprise plugin writes.
type Membership struct {
	UserID  string `json:"user_id"`
	Subject string `json:"subject"`
	Role    string `json:"role"`
}

// AccessTokenRecord is a personal access token. Token is set only on create.
type AccessTokenRecord struct {
	ID        string     `json:"id"`
	Name      string     `json:"name"`
	Scopes    string     `json:"scopes"`
	Token     string     `json:"token,omitempty"`
	ExpiresAt *time.Time `json:"expires_at,omitempty"`
	CreatedAt *time.Time `json:"created_at,omitempty"`
	RevokedAt *time.Time `json:"revoked_at,omitempty"`
}

// TokenCreate is POST /tokens.
type TokenCreate struct {
	Name      string     `json:"name"`
	Scopes    string     `json:"scopes"`
	ExpiresAt *time.Time `json:"expires_at"`
}

// AccountQuota is the stored quota. Null integers mean unlimited.
type AccountQuota struct {
	Account          string `json:"account"`
	MaxApps          *int   `json:"max_apps"`
	MaxProcesses     *int   `json:"max_processes"`
	MaxMemoryMB      *int   `json:"max_memory_mb"`
	MaxResources     *int   `json:"max_resources"`
	MaxCollaborators *int   `json:"max_collaborators"`
	Source           string `json:"source,omitempty"`
	// Used is only in the answer to a read, and not there when it could not be counted.
	Used *AccountUse `json:"used,omitempty"`
}

// AccountQuotaExceeded is in the refusal of what an account has no quota for.
const AccountQuotaExceeded = "account quota exceeded"

// AccountUse is what an account has of what a quota limits. Processes and memory are those of the
// formations and of the one-off jobs that run.
type AccountUse struct {
	Apps          int `json:"apps"`
	Processes     int `json:"processes"`
	MemoryMB      int `json:"memory_mb"`
	Resources     int `json:"resources"`
	Collaborators int `json:"collaborators"`
}

// Collaborator is an account or app collaborator.
type Collaborator struct {
	UserID string `json:"user_id"`
	Email  string `json:"email,omitempty"`
	Handle string `json:"handle,omitempty"`
	Role   string `json:"role"`
}

// CollaboratorCreate accepts a user id or email.
type CollaboratorCreate struct {
	UserID string `json:"user_id"`
	Email  string `json:"email,omitempty"`
	Handle string `json:"handle,omitempty"`
	Role   string `json:"role"`
}

// TransferRequest is POST /apps/:app/transfer.
type TransferRequest struct {
	OwnerAccount string `json:"owner_account"`
	// With is the ID or name of each other app that goes along: apps that use the same
	// service name or the same add-on cannot go one after the other. A controller from
	// before NEW-248 ignores it.
	With []string `json:"with,omitempty"`
}

// DomainVerification is a TXT challenge for a custom hostname.
type DomainVerification struct {
	Hostname     string     `json:"hostname"`
	OwnerAccount string     `json:"owner_account"`
	Token        string     `json:"token"`
	TXTName      string     `json:"txt_name"`
	VerifiedAt   *time.Time `json:"verified_at"`
	// ClaimedAt is when this owner first claimed the name. Another account
	// may replace an unverified claim only once it is older than the
	// controller's claim hold (7 days).
	ClaimedAt *time.Time `json:"claimed_at,omitempty"`
	// CheckedAt is the last time the controller found the TXT record. A
	// verified name last checked more than a day ago is looked up again
	// before it allows a new route or keeps out another account's claim.
	CheckedAt *time.Time `json:"checked_at,omitempty"`
}

// DomainCheck is the body of POST /domains/verify/:hostname/check. Records
// are honoured only for the cluster key (operators and tests); every other
// caller gets the controller's own TXT lookup.
type DomainCheck struct {
	Records []string `json:"records"`
}
