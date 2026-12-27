package main

import (
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"errors"
	"fmt"
	"log"
	"net/http"
	"net/url"
	"os"
	"strings"
	"time"
	"unicode/utf8"

	api "github.com/randy-girard/flynn/controller/api"
	"github.com/randy-girard/flynn/controller/data"
	"github.com/randy-girard/flynn/controller/tenancy"
	ct "github.com/randy-girard/flynn/controller/types"
	"github.com/randy-girard/flynn/pkg/httphelper"
	"github.com/randy-girard/flynn/pkg/random"
	"golang.org/x/net/context"
	"google.golang.org/protobuf/types/known/timestamppb"
)

const (
	oauthSessionCookie  = "flynn_oauth_session"
	oauthCodeTTL        = 10 * time.Minute
	oauthRefreshTTL     = 30 * 24 * time.Hour
	oauthSessionTTL     = 12 * time.Hour
	oauthAccessTokenTTL = 55 * time.Minute
	oauthClientID       = "flynn-cli"
	// oauthDashboardClientID is what the dashboard sends with a password.
	oauthDashboardClientID = "flynn-dashboard"
)

func oauthPublicPath(method, path string) bool {
	switch path {
	case "/.well-known/oauth-authorization-server":
		return method == http.MethodGet || method == http.MethodHead
	case "/oauth/authorize":
		return method == http.MethodGet || method == http.MethodHead || method == http.MethodPost
	case "/oauth/token":
		return method == http.MethodPost
	case "/oauth/audiences":
		return method == http.MethodGet || method == http.MethodHead
	default:
		return false
	}
}

func (c *controllerAPI) oauthIssuer(r *http.Request) string {
	domain := strings.TrimSpace(os.Getenv("DEFAULT_ROUTE_DOMAIN"))
	host := ""
	if r != nil {
		host = r.Host
	}
	if domain != "" && (host == "" || strings.HasPrefix(host, "controller.") || strings.HasPrefix(host, "auth.")) {
		return "https://auth." + domain
	}
	scheme := "http"
	if r != nil && r.TLS != nil {
		scheme = "https"
	}
	if r != nil && r.Header.Get("X-Forwarded-Proto") == "https" {
		scheme = "https"
	}
	if host == "" {
		return "https://auth.local"
	}
	return scheme + "://" + host
}

func (c *controllerAPI) oauthAudience(r *http.Request) string {
	if domain := strings.TrimSpace(os.Getenv("DEFAULT_ROUTE_DOMAIN")); domain != "" {
		return "https://controller." + domain
	}
	host := ""
	if r != nil {
		host = r.Host
	}
	if strings.HasPrefix(host, "auth.") {
		host = "controller." + strings.TrimPrefix(host, "auth.")
	}
	if host == "" {
		return c.oauthIssuer(r)
	}
	scheme := "http"
	if r != nil && r.TLS != nil {
		scheme = "https"
	}
	if r != nil && r.Header.Get("X-Forwarded-Proto") == "https" {
		scheme = "https"
	}
	return scheme + "://" + host
}

func (c *controllerAPI) OAuthMetadata(_ context.Context, w http.ResponseWriter, req *http.Request) {
	issuer := c.oauthIssuer(req)
	httphelper.JSON(w, 200, map[string]interface{}{
		"issuer":                                issuer,
		"authorization_endpoint":                issuer + "/oauth/authorize",
		"token_endpoint":                        issuer + "/oauth/token",
		"audiences_endpoint":                    issuer + "/oauth/audiences",
		"response_types_supported":              []string{"code"},
		"grant_types_supported":                 []string{"authorization_code", "refresh_token", "password"},
		"code_challenge_methods_supported":      []string{"S256"},
		"token_endpoint_auth_methods_supported": []string{"client_secret_post", "none"},
	})
}

func (c *controllerAPI) OAuthAudiences(_ context.Context, w http.ResponseWriter, req *http.Request) {
	httphelper.JSON(w, 200, map[string]interface{}{
		"audiences": []map[string]string{{
			"url":  c.oauthAudience(req),
			"name": "Flynn controller",
			"type": "flynn_controller",
		}},
	})
}

// maxOAuthForm is the longest form of a sign-in. Anybody can send one, and it is read
// before the failed attempts are counted.
const maxOAuthForm = 64 << 10

func (c *controllerAPI) OAuthAuthorize(_ context.Context, w http.ResponseWriter, req *http.Request) {
	if req.Method == http.MethodPost {
		c.oauthAuthorizeLogin(w, req)
		return
	}
	q := req.URL.Query()
	if err := validateAuthorizeQuery(q); err != nil {
		httphelper.ValidationError(w, "oauth", err.Error())
		return
	}
	userID := c.oauthSessionUser(req)
	if userID == "" {
		c.writeAuthorizeLoginForm(w, q, "")
		return
	}
	u, err := c.tenancy.GetUser(userID)
	if err != nil || u == nil || u.Disabled || u.Suspended {
		c.writeAuthorizeLoginForm(w, q, "")
		return
	}
	// An existing session never issues a code by itself: a crafted link
	// must not mint one without the user seeing which account and where.
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	fmt.Fprint(w, authorizeConsentHTML(q, u.Email))
}

func (c *controllerAPI) oauthAuthorizeLogin(w http.ResponseWriter, req *http.Request) {
	req.Body = http.MaxBytesReader(w, req.Body, maxOAuthForm)
	if err := req.ParseForm(); err != nil {
		httphelper.ValidationError(w, "oauth", "invalid form")
		return
	}
	q := req.Form
	if err := validateAuthorizeQuery(q); err != nil {
		httphelper.ValidationError(w, "oauth", err.Error())
		return
	}
	if q.Get("consent") != "" {
		c.oauthAuthorizeConsent(w, req, q)
		return
	}
	identifier := firstNonEmpty(q.Get("login"), q.Get("email"), q.Get("username"))
	password := q.Get("password")
	res, retry, ok := c.reserveLogin(req, identifier)
	if !ok {
		w.Header().Set("Retry-After", retryAfterHeader(retry))
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		w.WriteHeader(http.StatusTooManyRequests)
		fmt.Fprint(w, authorizeLoginHTML(q, loginThrottledMessage(retry)))
		return
	}
	u, err := c.authenticatePassword(req.Context(), identifier, password)
	res.settle(err)
	if err != nil {
		if errors.As(err, new(loginStoreError)) {
			log.Printf("oauth: the request could not be checked: %v", err)
			c.writeAuthorizeLoginForm(w, q, "the controller cannot reach its database, try again")
			return
		}
		c.writeAuthorizeLoginForm(w, q, "invalid credentials")
		return
	}
	tok := random.Hex(32)
	if err := c.tenancy.CreateOAuthSession(u.ID, tok, time.Now().Add(oauthSessionTTL)); err != nil {
		httphelper.Error(w, err)
		return
	}
	http.SetCookie(w, &http.Cookie{
		Name:     oauthSessionCookie,
		Value:    tok,
		Path:     "/",
		HttpOnly: true,
		SameSite: http.SameSiteLaxMode,
		Secure:   req.TLS != nil || req.Header.Get("X-Forwarded-Proto") == "https",
		Expires:  time.Now().Add(oauthSessionTTL),
	})
	c.completeAuthorize(w, req, q, u)
}

// oauthAuthorizeConsent issues a code for the session user after they
// pressed Continue on the consent page. The session cookie is SameSite=Lax,
// so a cross-site POST does not carry it; oauthCrossSiteRequest is a second
// line of defence.
func (c *controllerAPI) oauthAuthorizeConsent(w http.ResponseWriter, req *http.Request, q url.Values) {
	if oauthCrossSiteRequest(req) {
		httphelper.JSON(w, http.StatusForbidden, map[string]string{"error": "access_denied", "error_description": "cross-site authorize request"})
		return
	}
	userID := c.oauthSessionUser(req)
	if userID == "" {
		c.writeAuthorizeLoginForm(w, q, "")
		return
	}
	u, err := c.tenancy.GetUser(userID)
	if err != nil || u == nil || u.Disabled || u.Suspended {
		c.writeAuthorizeLoginForm(w, q, "")
		return
	}
	c.completeAuthorize(w, req, q, u)
}

// oauthCrossSiteRequest reports whether req is not known to come from this
// host: its Origin, or its Referer when it has no Origin, names another host or
// is missing. A browser that says same-origin needs neither.
func oauthCrossSiteRequest(req *http.Request) bool {
	site := strings.ToLower(req.Header.Get("Sec-Fetch-Site"))
	if site == "cross-site" || site == "same-site" {
		return true
	}
	from := firstNonEmpty(req.Header.Get("Origin"), req.Header.Get("Referer"))
	if from == "" {
		return site != "same-origin"
	}
	u, err := url.Parse(from)
	return err != nil || u.Host == "" || !strings.EqualFold(u.Host, req.Host)
}

func (c *controllerAPI) completeAuthorize(w http.ResponseWriter, req *http.Request, q url.Values, u *ct.User) {
	code := random.Hex(32)
	oc := &data.OAuthCode{
		Code:          code,
		ClientID:      q.Get("client_id"),
		RedirectURI:   q.Get("redirect_uri"),
		CodeChallenge: q.Get("code_challenge"),
		UserID:        u.ID,
		ExpiresAt:     time.Now().Add(oauthCodeTTL),
		CreatedAt:     time.Now(),
		Nonce:         q.Get("nonce"),
		Scopes:        q.Get("scope"),
	}
	if err := c.tenancy.SaveOAuthCode(oc); err != nil {
		httphelper.Error(w, err)
		return
	}
	redirectURI := q.Get("redirect_uri")
	state := q.Get("state")
	if isOAuthOutOfBandRedirect(redirectURI) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		fmt.Fprint(w, oobAuthorizeHTML(code, state, redirectURI))
		return
	}
	loc, err := oauthHTTPRedirectLocation(redirectURI, code, state)
	if err != nil {
		httphelper.ValidationError(w, "redirect_uri", err.Error())
		return
	}
	http.Redirect(w, req, loc, http.StatusFound)
}

func (c *controllerAPI) oauthSessionUser(req *http.Request) string {
	cookie, err := req.Cookie(oauthSessionCookie)
	if err != nil || cookie.Value == "" {
		return ""
	}
	sess, err := c.tenancy.GetOAuthSession(cookie.Value, time.Now())
	if err != nil || sess == nil {
		return ""
	}
	return sess.UserID
}

func validateAuthorizeQuery(q url.Values) error {
	if q.Get("response_type") != "code" {
		return fmt.Errorf("unsupported response_type")
	}
	if q.Get("code_challenge") == "" {
		return fmt.Errorf("code_challenge required (PKCE)")
	}
	if q.Get("code_challenge_method") != "S256" {
		return fmt.Errorf("code_challenge_method must be S256")
	}
	if strings.TrimSpace(q.Get("redirect_uri")) == "" {
		return fmt.Errorf("redirect_uri required")
	}
	if q.Get("client_id") != oauthClientID {
		return fmt.Errorf("unknown or missing client_id")
	}
	if !oauthRedirectURIAllowed(q.Get("redirect_uri")) {
		return fmt.Errorf("redirect_uri must be the out-of-band URN or an http loopback address")
	}
	return nil
}

// oauthRedirectURIAllowed accepts only what the flynn CLI (the one
// registered client) uses: the out-of-band URN, or http on a loopback
// address (127.0.0.1, ::1, localhost) with no userinfo or fragment. Any
// other host would receive the authorization code.
func oauthRedirectURIAllowed(redirectURI string) bool {
	if isOAuthOutOfBandRedirect(redirectURI) {
		return true
	}
	u, err := url.Parse(strings.TrimSpace(redirectURI))
	if err != nil || u.Scheme != "http" || u.User != nil || u.Fragment != "" || u.Opaque != "" {
		return false
	}
	switch strings.ToLower(u.Hostname()) {
	case "127.0.0.1", "::1", "localhost":
		return true
	}
	return false
}

func (c *controllerAPI) writeAuthorizeLoginForm(w http.ResponseWriter, q url.Values, errMsg string) {
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	if errMsg != "" {
		w.WriteHeader(http.StatusUnauthorized)
	}
	fmt.Fprint(w, authorizeLoginHTML(q, errMsg))
}

func (c *controllerAPI) OAuthToken(_ context.Context, w http.ResponseWriter, req *http.Request) {
	req.Body = http.MaxBytesReader(w, req.Body, maxOAuthForm)
	if err := req.ParseForm(); err != nil {
		oauthTokenError(w, http.StatusBadRequest, "invalid_request", "invalid form")
		return
	}
	switch req.FormValue("grant_type") {
	case "authorization_code":
		c.oauthTokenAuthCode(w, req)
	case "refresh_token":
		c.oauthTokenRefresh(w, req)
	case "password":
		c.oauthTokenPassword(w, req)
	default:
		oauthTokenError(w, http.StatusBadRequest, "unsupported_grant_type", "unsupported grant_type")
	}
}

// A code is redeemed at most once: ConsumeOAuthCode deletes it as it reads
// it, so a failed check below also burns it (RFC 6749 10.5).
func (c *controllerAPI) oauthTokenAuthCode(w http.ResponseWriter, req *http.Request) {
	code := req.FormValue("code")
	oc, err := c.tenancy.ConsumeOAuthCode(code)
	if oauthUnavailable(w, err) {
		return
	}
	if err != nil || oc == nil {
		oauthTokenError(w, http.StatusBadRequest, "invalid_grant", "invalid code")
		return
	}
	if time.Now().After(oc.ExpiresAt) {
		oauthTokenError(w, http.StatusBadRequest, "invalid_grant", "code expired")
		return
	}
	if oc.RedirectURI != req.FormValue("redirect_uri") {
		oauthTokenError(w, http.StatusBadRequest, "invalid_grant", "redirect URI mismatch")
		return
	}
	if !verifyPKCE(req.FormValue("code_verifier"), oc.CodeChallenge) {
		oauthTokenError(w, http.StatusBadRequest, "invalid_grant", "invalid code_verifier")
		return
	}
	// A code is bound to the client it was issued for (RFC 6749 4.1.3).
	// ConsumeOAuthCode already deleted it, so a mismatch burns the code.
	// A request with no client_id is still accepted for older clients.
	if oauthClientMismatch(req.FormValue("client_id"), oc.ClientID) {
		oauthTokenError(w, http.StatusBadRequest, "invalid_grant", "client_id does not match the authorization code")
		return
	}
	u, err := c.tenancy.GetUser(oc.UserID)
	if oauthUnavailable(w, err) {
		return
	}
	if err != nil || u == nil {
		oauthTokenError(w, http.StatusBadRequest, "invalid_grant", "user not found")
		return
	}
	cid := oc.ClientID
	if cid == "" {
		cid = firstNonEmpty(req.FormValue("client_id"), oauthClientID)
	}
	c.writeOAuthTokens(w, req, u, cid, oc.Nonce, "")
}

// Refresh tokens rotate: writeOAuthTokens replaces the presented token with the
// new one in one statement, so two concurrent refreshes cannot both succeed. A
// refused token is deleted. A token is kept when the database fails.
func (c *controllerAPI) oauthTokenRefresh(w http.ResponseWriter, req *http.Request) {
	raw := req.FormValue("refresh_token")
	rt, err := c.tenancy.GetRefreshToken(raw)
	if oauthUnavailable(w, err) {
		return
	}
	if err != nil || rt == nil {
		oauthTokenError(w, http.StatusBadRequest, "invalid_grant", "invalid refresh token")
		return
	}
	refuse := func(status int, desc string) {
		if err := c.tenancy.DeleteRefreshToken(raw); err != nil {
			log.Printf("oauth: a refused refresh token was not deleted: %v", err)
		}
		oauthTokenError(w, status, "invalid_grant", desc)
	}
	if time.Now().After(rt.ExpiresAt) {
		refuse(http.StatusBadRequest, "refresh token expired")
		return
	}
	// It is bound to the client that it was issued for (RFC 6749 6).
	requested := req.FormValue("client_id")
	if oauthClientMismatch(requested, rt.ClientID) {
		refuse(http.StatusBadRequest, "client_id does not match the refresh token")
		return
	}
	u, err := c.tenancy.GetUser(rt.UserID)
	if oauthUnavailable(w, err) {
		return
	}
	if err != nil || u == nil {
		refuse(http.StatusBadRequest, "user not found")
		return
	}
	if err := c.loginBlocked(u); err != nil {
		if !loginUnchecked(w, err) {
			refuse(http.StatusForbidden, err.Error())
		}
		return
	}
	cid := firstNonEmpty(rt.ClientID, requested, oauthClientID)
	c.writeOAuthTokens(w, req, u, cid, "", raw)
}

func (c *controllerAPI) oauthTokenPassword(w http.ResponseWriter, req *http.Request) {
	// An old client may send none. This comes before the password, so the answer says
	// nothing about it.
	cid := firstNonEmpty(req.FormValue("client_id"), oauthClientID)
	if cid != oauthClientID && cid != oauthDashboardClientID {
		oauthTokenError(w, http.StatusBadRequest, "invalid_client", "unknown client_id")
		return
	}
	identifier := firstNonEmpty(req.FormValue("username"), req.FormValue("login"), req.FormValue("email"))
	res, retry, ok := c.reserveLogin(req, identifier)
	if !ok {
		w.Header().Set("Retry-After", retryAfterHeader(retry))
		oauthTokenError(w, http.StatusTooManyRequests, "too_many_attempts", loginThrottledMessage(retry))
		return
	}
	u, err := c.authenticatePassword(req.Context(), identifier, req.FormValue("password"))
	res.settle(err)
	if err != nil {
		if !loginUnchecked(w, err) {
			oauthTokenError(w, http.StatusUnauthorized, "invalid_grant", "invalid credentials")
		}
		return
	}
	c.writeOAuthTokens(w, req, u, cid, "", "")
}

// writeOAuthTokens answers with a new pair of tokens. replaces is the refresh
// token that was used for it, if any.
func (c *controllerAPI) writeOAuthTokens(w http.ResponseWriter, req *http.Request, u *ct.User, clientID, nonce, replaces string) {
	if err := c.loginBlocked(u); err != nil {
		if !loginUnchecked(w, err) {
			oauthTokenError(w, http.StatusForbidden, "invalid_grant", err.Error())
		}
		return
	}
	access, expiresIn, err := c.mintUserAccessToken(clientID, u)
	if err != nil {
		log.Printf("oauth: failed to mint token: %v", err)
		desc := "failed to mint token"
		if c.tokenSigner == nil {
			desc = "cluster login signing key is not configured"
		}
		oauthTokenError(w, http.StatusInternalServerError, "server_error", desc)
		return
	}
	refresh := "flynn_rt_" + random.Hex(32)
	if replaces == "" {
		_, err = c.tenancy.CreateRefreshToken(u.ID, refresh, clientID, time.Now().Add(oauthRefreshTTL))
	} else {
		err = c.tenancy.RotateRefreshToken(replaces, refresh, clientID, time.Now().Add(oauthRefreshTTL))
	}
	if oauthUnavailable(w, err) {
		return
	}
	if err != nil {
		oauthTokenError(w, http.StatusBadRequest, "invalid_grant", "invalid refresh token")
		return
	}
	audience := req.FormValue("audience")
	if audience == "" {
		audience = c.oauthAudience(req)
	}
	resp := map[string]interface{}{
		"access_token":             access,
		"token_type":               "Bearer",
		"expires_in":               expiresIn,
		"refresh_token":            refresh,
		"refresh_token_expires_in": int(oauthRefreshTTL.Seconds()),
		"refresh_token_issue_time": time.Now().UTC().Format(time.RFC3339Nano),
		"audience":                 audience,
	}
	if nonce != "" {
		resp["nonce"] = nonce
	}
	httphelper.JSON(w, 200, resp)
}

func (c *controllerAPI) mintUserAccessToken(clientID string, u *ct.User) (string, int, error) {
	if c.tokenSigner == nil {
		return "", 0, fmt.Errorf("no signing key configured")
	}
	if clientID == "" {
		clientID = oauthClientID
	}
	now := time.Now().UTC()
	exp := now.Add(oauthAccessTokenTTL)
	tok := &api.AccessToken{
		ClientId:   clientID,
		UserId:     u.ID,
		UserEmail:  u.Email,
		IssueTime:  timestamppb.New(now),
		ExpireTime: timestamppb.New(exp),
	}
	if u.ClusterAdmin {
		tok.Scopes = []string{"cluster:admin"}
	}
	signed, err := c.tokenSigner.Sign(tok)
	if err != nil {
		return "", 0, err
	}
	return signed, int(exp.Sub(now).Seconds()), nil
}

func (c *controllerAPI) authenticatePassword(ctx context.Context, identifier, password string) (*ct.User, error) {
	identifier = strings.TrimSpace(identifier)
	if identifier == "" || password == "" {
		return nil, fmt.Errorf("invalid credentials")
	}
	u, err := c.lookupLoginUser(identifier)
	if err != nil && err != data.ErrNotFound {
		return nil, loginStoreError{err}
	}
	// Compared for every login name: the time must not tell who is a user.
	hash := ""
	if err == nil {
		hash = u.PasswordHash
	}
	right, err := tenancy.CheckPassword(ctx, hash, password)
	if err != nil {
		return nil, loginStoreError{err}
	}
	if !right || u.Disabled || u.Suspended {
		return nil, fmt.Errorf("invalid credentials")
	}
	if err := c.loginBlocked(u); err != nil {
		if !errors.As(err, new(loginStoreError)) {
			err = loginRefusedError{err}
		}
		return nil, err
	}
	return u, nil
}

func (c *controllerAPI) loginBlocked(u *ct.User) error {
	if u.Disabled || u.Suspended {
		return fmt.Errorf("invalid credentials")
	}
	s, err := c.tenancy.GetSettings()
	if err != nil {
		return loginStoreError{err}
	}
	if s.Mode == tenancy.ModeHosted && !u.EmailVerified {
		return fmt.Errorf("verify your email before logging in")
	}
	return nil
}

func (c *controllerAPI) lookupLoginUser(identifier string) (*ct.User, error) {
	id := strings.ToLower(strings.TrimSpace(identifier))
	// Postgres has no text with a NUL byte, and answers it with an error.
	if !strings.Contains(id, "@") || strings.Contains(id, "\x00") {
		return nil, data.ErrNotFound
	}
	return c.tenancy.GetUserByEmail(id)
}

func loginThrottledMessage(retry time.Duration) string {
	return fmt.Sprintf("too many failed sign-in attempts; try again in %d seconds", retryAfterSeconds(retry))
}

// oauthClientMismatch reports whether a token request names a client other
// than the one the code or refresh token was issued for. An empty value on
// either side (an old client that sends none, or a row stored before client_id
// was recorded) is not a mismatch.
func oauthClientMismatch(requested, issued string) bool {
	return requested != "" && issued != "" && requested != issued
}

// loginStoreError is a login that could not be checked, because the database
// did not answer or the client went away first. It says nothing about the
// credentials.
type loginStoreError struct{ error }

// loginRefusedError is a user who may not sign in, though the password is
// right. It was not a guess, so it does not count as a failure.
type loginRefusedError struct{ error }

// oauthUnavailable answers a request that failed on the database, and reports
// whether it did. invalid_grant would tell the client to throw its login away.
func oauthUnavailable(w http.ResponseWriter, err error) bool {
	if err == nil || err == data.ErrNotFound {
		return false
	}
	log.Printf("oauth: the request could not be checked: %v", err)
	w.Header().Set("Retry-After", "5")
	oauthTokenError(w, http.StatusServiceUnavailable, "temporarily_unavailable", "the controller cannot reach its database, try again")
	return true
}

// loginUnchecked is oauthUnavailable for the error of a login check: any other
// error than loginStoreError is a refusal.
func loginUnchecked(w http.ResponseWriter, err error) bool {
	var se loginStoreError
	return errors.As(err, &se) && oauthUnavailable(w, se.error)
}

func oauthTokenError(w http.ResponseWriter, status int, code, desc string) {
	httphelper.JSON(w, status, map[string]string{"error": code, "error_description": desc})
}

func verifyPKCE(codeVerifier, codeChallenge string) bool {
	if codeVerifier == "" || codeChallenge == "" {
		return false
	}
	n := len(codeVerifier)
	if n < 43 || n > 128 || n != utf8.RuneCountInString(codeVerifier) {
		return false
	}
	for i := 0; i < n; i++ {
		switch c := codeVerifier[i]; {
		case c >= 'A' && c <= 'Z', c >= 'a' && c <= 'z', c >= '0' && c <= '9':
		case c == '-', c == '.', c == '_', c == '~':
		default:
			return false
		}
	}
	sum := sha256.Sum256([]byte(codeVerifier))
	enc := base64.RawURLEncoding.EncodeToString(sum[:])
	return subtle.ConstantTimeCompare([]byte(enc), []byte(codeChallenge)) == 1
}

func isOAuthOutOfBandRedirect(redirectURI string) bool {
	s := strings.TrimSpace(redirectURI)
	if s == "" {
		return false
	}
	lower := strings.ToLower(s)
	if lower == "urn:ietf:wg:oauth:2.0:oob" || strings.HasPrefix(lower, "urn:ietf:wg:oauth:2.0:oob?") {
		return true
	}
	u, err := url.Parse(s)
	if err != nil {
		return false
	}
	if u.Scheme == "urn" {
		op := strings.ToLower(strings.TrimPrefix(u.Opaque, "//"))
		return op == "ietf:wg:oauth:2.0:oob" || strings.HasPrefix(op, "ietf:wg:oauth:2.0:oob?")
	}
	return false
}

func oauthHTTPRedirectLocation(redirectURI, code, state string) (string, error) {
	base, err := url.Parse(strings.TrimSpace(redirectURI))
	if err != nil {
		return "", err
	}
	if base.Scheme != "http" && base.Scheme != "https" {
		return "", fmt.Errorf("unsupported scheme %q", base.Scheme)
	}
	if base.Host == "" {
		return "", fmt.Errorf("missing host")
	}
	if !oauthRedirectURIAllowed(redirectURI) {
		return "", fmt.Errorf("redirect_uri host not allowed")
	}
	q := base.Query()
	q.Set("code", code)
	if state != "" {
		q.Set("state", state)
	}
	base.RawQuery = q.Encode()
	return base.String(), nil
}

// oauthPurgeInterval is how often expired authorization codes, refresh
// tokens and /oauth/authorize sessions are deleted. Every controller process
// runs the purge; the DELETEs are idempotent.
const oauthPurgeInterval = time.Hour

func (c *controllerAPI) purgeExpiredOAuthLoop() {
	time.Sleep(time.Minute)
	for {
		if n, err := c.tenancy.PurgeExpiredOAuth(time.Now()); err != nil {
			log.Printf("oauth: purge expired rows: %v", err)
		} else if n > 0 {
			log.Printf("oauth: purged %d expired codes, refresh tokens and sessions", n)
		}
		time.Sleep(oauthPurgeInterval)
	}
}
