package main

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	api "github.com/randy-girard/flynn/controller/api"
	"github.com/randy-girard/flynn/controller/authorizer"
	"github.com/randy-girard/flynn/controller/authz"
	"github.com/randy-girard/flynn/controller/tokensigner"
	ct "github.com/randy-girard/flynn/controller/types"
	"github.com/randy-girard/flynn/pkg/blobstoreauth"
	"github.com/randy-girard/flynn/pkg/callergrants"
	"github.com/randy-girard/flynn/pkg/status"
	"google.golang.org/protobuf/types/known/timestamppb"
)

func authServer(t *testing.T, keys []string, tokens *authorizer.Authorizer) *httptest.Server {
	t.Helper()
	return authServerWithObjects(t, keys, tokens, nil)
}

// authServerWithObjects serves protect over an inner handler that records
// every call; existing names the objects the store already holds.
func authServerWithObjects(t *testing.T, keys []string, tokens *authorizer.Authorizer, existing map[string]bool) *httptest.Server {
	t.Helper()
	inner := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("X-Inner", r.Method+" "+r.URL.Path)
		w.WriteHeader(http.StatusOK)
		io.WriteString(w, "ok")
	})
	exists := func(p string) (bool, error) { return existing[p], nil }
	return httptest.NewServer(protect(inner, keys, tokens, nil, exists))
}

// buildTokenAuthorizer signs a build:artifacts token for appID the way
// buildtoken.Mint does and returns it with an authorizer that verifies it.
func buildTokenAuthorizer(t *testing.T, appID string) (string, *authorizer.Authorizer) {
	t.Helper()
	priv, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	pub, err := x509.MarshalPKIXPublicKey(&priv.PublicKey)
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	token, err := tokensigner.New(priv).Sign(&api.AccessToken{
		UserEmail:  "build:myapp",
		IssueTime:  timestamppb.New(now),
		ExpireTime: timestamppb.New(now.Add(15 * time.Minute)),
		Scopes:     []string{authz.ScopeBuildArtifacts},
		AppGrants:  []*api.AppGrant{{AppId: appID, Permissions: []string{"app:write"}}},
	})
	if err != nil {
		t.Fatal(err)
	}
	pk, err := authorizer.ParseTokenKey(base64.URLEncoding.EncodeToString(pub))
	if err != nil {
		t.Fatal(err)
	}
	return token, authorizer.New([]string{"secret"}, nil, pk, time.Hour)
}

// statusWith sends method path with body "x" after setup and returns the
// status and whether the inner handler ran.
func statusWith(t *testing.T, srv *httptest.Server, method, path string, setup func(*http.Request)) (int, bool) {
	t.Helper()
	req, err := http.NewRequest(method, srv.URL+path, strings.NewReader("x"))
	if err != nil {
		t.Fatal(err)
	}
	setup(req)
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	res.Body.Close()
	return res.StatusCode, res.Header.Get("X-Inner") != ""
}

func TestProtectRejectsUnauthenticatedObjectMethods(t *testing.T) {
	srv := authServer(t, []string{"secret"}, authorizer.New([]string{"secret"}, nil, nil, 0))
	defer srv.Close()

	for _, method := range []string{http.MethodGet, http.MethodPut, http.MethodDelete} {
		req, err := http.NewRequest(method, srv.URL+"/file.txt", strings.NewReader("x"))
		if err != nil {
			t.Fatal(err)
		}
		res, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		res.Body.Close()
		if res.StatusCode != http.StatusUnauthorized {
			t.Fatalf("%s unauthenticated = %d, want 401", method, res.StatusCode)
		}
	}
}

func TestProtectAcceptsClusterKeyBasicAndBearer(t *testing.T) {
	keys := []string{"secret"}
	srv := authServer(t, keys, authorizer.New(keys, nil, nil, 0))
	defer srv.Close()

	for _, setup := range []func(*http.Request){
		func(req *http.Request) { req.SetBasicAuth("", "secret") },
		func(req *http.Request) { req.Header.Set("Authorization", "Bearer secret") },
	} {
		for _, method := range []string{http.MethodGet, http.MethodPut, http.MethodDelete} {
			req, err := http.NewRequest(method, srv.URL+"/file.txt", strings.NewReader("x"))
			if err != nil {
				t.Fatal(err)
			}
			setup(req)
			res, err := http.DefaultClient.Do(req)
			if err != nil {
				t.Fatal(err)
			}
			res.Body.Close()
			if res.StatusCode != http.StatusOK {
				t.Fatalf("%s with cluster key = %d", method, res.StatusCode)
			}
		}
	}

	req, err := http.NewRequest(http.MethodGet, srv.URL+"/file.txt", nil)
	if err != nil {
		t.Fatal(err)
	}
	req.SetBasicAuth("", "wrong")
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	res.Body.Close()
	if res.StatusCode != http.StatusUnauthorized {
		t.Fatalf("wrong key = %d", res.StatusCode)
	}
}

// cacheQuery is the query string of a signed cache URL for app-1's tarball.
func cacheQuery(key string, op blobstoreauth.CacheOp, exp time.Time) string {
	u := blobstoreauth.SignedCacheURL("", "app-1", "cache", op, exp, key)
	return u[strings.Index(u, "?"):]
}

func TestProtectSignedCacheURL(t *testing.T) {
	key := "cluster-key"
	srv := authServer(t, []string{key}, authorizer.New([]string{key}, nil, nil, 0))
	defer srv.Close()

	exp := time.Now().Add(time.Hour)
	readQ := cacheQuery(key, blobstoreauth.CacheRead, exp)
	writeQ := cacheQuery(key, blobstoreauth.CacheWrite, exp)
	do := func(method, path string) int {
		t.Helper()
		req, err := http.NewRequest(method, srv.URL+path, strings.NewReader("x"))
		if err != nil {
			t.Fatal(err)
		}
		res, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		res.Body.Close()
		return res.StatusCode
	}

	for _, c := range []struct {
		method, path string
		want         int
	}{
		{http.MethodGet, "/app-1-cache.tgz" + readQ, http.StatusOK},
		{http.MethodHead, "/app-1-cache.tgz" + readQ, http.StatusOK},
		{http.MethodPut, "/app-1-cache.tgz" + writeQ, http.StatusOK},
		// BUILD-07: read and write are separate capabilities.
		{http.MethodPut, "/app-1-cache.tgz" + readQ, http.StatusUnauthorized},
		{http.MethodGet, "/app-1-cache.tgz" + writeQ, http.StatusUnauthorized},
		// Tampered token.
		{http.MethodGet, "/app-1-cache.tgz" + readQ + "ff", http.StatusUnauthorized},
		// Valid token on another app's cache.
		{http.MethodGet, "/app-2-cache.tgz" + readQ, http.StatusUnauthorized},
		// Cache token cannot DELETE or read non-cache paths.
		{http.MethodDelete, "/app-1-cache.tgz" + writeQ, http.StatusUnauthorized},
		{http.MethodGet, "/slugs/layers/x.squashfs" + readQ, http.StatusUnauthorized},
		// The old unsigned-expiry token no longer works.
		{http.MethodGet, "/app-1-cache.tgz?token=" + legacyCacheToken("app-1", key), http.StatusUnauthorized},
	} {
		if got := do(c.method, c.path); got != c.want {
			t.Errorf("%s %s = %d, want %d", c.method, c.path, got, c.want)
		}
	}
}

// BUILD-07: a cache URL stops working at its expiry.
func TestProtectExpiredCacheURL(t *testing.T) {
	key := "cluster-key"
	srv := authServer(t, []string{key}, authorizer.New([]string{key}, nil, nil, 0))
	defer srv.Close()

	for _, op := range []blobstoreauth.CacheOp{blobstoreauth.CacheRead, blobstoreauth.CacheWrite} {
		method := http.MethodGet
		if op == blobstoreauth.CacheWrite {
			method = http.MethodPut
		}
		q := cacheQuery(key, op, time.Now().Add(-time.Minute))
		req, err := http.NewRequest(method, srv.URL+"/app-1-cache.tgz"+q, strings.NewReader("x"))
		if err != nil {
			t.Fatal(err)
		}
		res, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		res.Body.Close()
		if res.StatusCode != http.StatusUnauthorized {
			t.Fatalf("expired %s cache URL = %d, want 401", op, res.StatusCode)
		}
	}
}

func legacyCacheToken(appID, key string) string {
	mac := hmac.New(sha256.New, []byte(key))
	mac.Write([]byte(appID))
	return hex.EncodeToString(mac.Sum(nil))
}

func TestProtectPublicEndpoints(t *testing.T) {
	srv := authServer(t, []string{"secret"}, authorizer.New([]string{"secret"}, nil, nil, 0))
	defer srv.Close()

	res, err := http.Head(srv.URL + "/")
	if err != nil {
		t.Fatal(err)
	}
	res.Body.Close()
	if res.StatusCode != http.StatusOK {
		t.Fatalf("HEAD / = %d", res.StatusCode)
	}

	res, err = http.Get(srv.URL + status.Path)
	if err != nil {
		t.Fatal(err)
	}
	res.Body.Close()
	if res.StatusCode != http.StatusOK {
		t.Fatalf("status = %d", res.StatusCode)
	}

	res, err = http.Get(srv.URL + "/")
	if err != nil {
		t.Fatal(err)
	}
	res.Body.Close()
	if res.StatusCode != http.StatusUnauthorized {
		t.Fatalf("GET / listing must require auth, got %d", res.StatusCode)
	}
}

func TestProtectBuildTokenPaths(t *testing.T) {
	priv, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	pub, err := x509.MarshalPKIXPublicKey(&priv.PublicKey)
	if err != nil {
		t.Fatal(err)
	}
	signer := tokensigner.New(priv)
	now := time.Now()
	token, err := signer.Sign(&api.AccessToken{
		UserEmail:  "build:myapp",
		IssueTime:  timestamppb.New(now),
		ExpireTime: timestamppb.New(now.Add(15 * time.Minute)),
		Scopes:     []string{authz.ScopeBuildArtifacts},
		AppGrants: []*api.AppGrant{
			{AppId: "app-1", Permissions: []string{"app:write"}},
		},
	})
	if err != nil {
		t.Fatal(err)
	}

	pk, err := authorizer.ParseTokenKey(base64.URLEncoding.EncodeToString(pub))
	if err != nil {
		t.Fatal(err)
	}
	tokens := authorizer.New([]string{"secret"}, nil, pk, time.Hour)
	srv := authServer(t, []string{"secret"}, tokens)
	defer srv.Close()

	do := func(method, path string) int {
		req, err := http.NewRequest(method, srv.URL+path, strings.NewReader("x"))
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Authorization", "Bearer "+token)
		res, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		res.Body.Close()
		return res.StatusCode
	}

	if got := do(http.MethodPut, "/slugs/apps/app-1/layers/abc.squashfs"); got != http.StatusOK {
		t.Fatalf("build PUT slug = %d", got)
	}
	if got := do(http.MethodPut, "/tarreceive/apps/app-1/images/x.json"); got != http.StatusOK {
		t.Fatalf("build PUT tarreceive = %d", got)
	}
	if got := do(http.MethodGet, "/repos/app.tar"); got != http.StatusUnauthorized {
		t.Fatalf("build GET repo = %d", got)
	}
	if got := do(http.MethodDelete, "/slugs/layers/abc.squashfs"); got != http.StatusUnauthorized {
		t.Fatalf("build DELETE = %d", got)
	}
}

// TestProtectFailsClosedWithoutKeys: a release with no AUTH_KEY,
// CONTROLLER_KEY or ACCESS_TOKEN_KEY (an old backup, a hand-edited release, a
// partial upgrade) must not serve objects to anyone. Status stays public so
// discoverd and the cluster health checks still see the process.
func TestProtectFailsClosedWithoutKeys(t *testing.T) {
	t.Setenv(allowUnauthenticatedEnv, "")
	var calls int
	inner := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls++
		w.WriteHeader(http.StatusOK)
	})
	srv := httptest.NewServer(protect(inner, nil, nil, nil, nil))
	defer srv.Close()
	do := func(method, p string, setup func(*http.Request)) int {
		t.Helper()
		req, err := http.NewRequest(method, srv.URL+p, nil)
		if err != nil {
			t.Fatal(err)
		}
		if setup != nil {
			setup(req)
		}
		res, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		res.Body.Close()
		return res.StatusCode
	}
	for _, tc := range []struct {
		method, path string
		setup        func(*http.Request)
	}{
		{http.MethodGet, "/file.txt", nil},
		{http.MethodGet, "/slugs/apps/app-1/layers/abc.squashfs", nil},
		{http.MethodGet, "/repos/app.tar", nil},
		{http.MethodPut, "/repos/app.tar", nil},
		{http.MethodDelete, "/repos/app.tar", nil},
		{http.MethodGet, "/repos/app.tar", func(r *http.Request) { r.SetBasicAuth("", "") }},
		{http.MethodGet, "/repos/app.tar", func(r *http.Request) { r.Header.Set("Authorization", "Bearer ") }},
		{http.MethodGet, "/slugs/apps/app-1/cache.tgz?token=x&exp=9999999999", nil},
	} {
		if got := do(tc.method, tc.path, tc.setup); got != http.StatusUnauthorized {
			t.Fatalf("%s %s with no keys = %d, want 401", tc.method, tc.path, got)
		}
	}
	if calls != 0 {
		t.Fatalf("inner handler ran %d times with no keys", calls)
	}
	if got := do(http.MethodGet, status.Path, nil); got != http.StatusOK {
		t.Fatalf("status with no keys = %d, want 200", got)
	}
	if got := do(http.MethodHead, "/", nil); got != http.StatusOK {
		t.Fatalf("HEAD / with no keys = %d, want 200", got)
	}
}

// TestProtectAllowUnauthenticatedOverride: only an explicit
// BLOBSTORE_ALLOW_UNAUTHENTICATED=1 restores the old open behaviour.
func TestProtectAllowUnauthenticatedOverride(t *testing.T) {
	inner := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	})
	for _, tc := range []struct {
		value string
		want  int
	}{
		{"1", http.StatusOK},
		{"true", http.StatusOK},
		{"", http.StatusUnauthorized},
		{"0", http.StatusUnauthorized},
		{"false", http.StatusUnauthorized},
		{"yes please", http.StatusUnauthorized},
	} {
		t.Run(tc.value, func(t *testing.T) {
			t.Setenv(allowUnauthenticatedEnv, tc.value)
			srv := httptest.NewServer(protect(inner, nil, nil, nil, nil))
			defer srv.Close()
			res, err := http.Get(srv.URL + "/file.txt")
			if err != nil {
				t.Fatal(err)
			}
			res.Body.Close()
			if res.StatusCode != tc.want {
				t.Fatalf("%s=%q: got %d want %d", allowUnauthenticatedEnv, tc.value, res.StatusCode, tc.want)
			}
		})
	}
}

// TestProtectOverrideIgnoredWithKeys: the override never opens a blobstore
// that has a cluster key.
func TestProtectOverrideIgnoredWithKeys(t *testing.T) {
	t.Setenv(allowUnauthenticatedEnv, "1")
	srv := authServer(t, []string{"secret"}, nil)
	defer srv.Close()
	res, err := http.Get(srv.URL + "/file.txt")
	if err != nil {
		t.Fatal(err)
	}
	res.Body.Close()
	if res.StatusCode != http.StatusUnauthorized {
		t.Fatalf("override with keys: got %d want 401", res.StatusCode)
	}
}

func copyFromStatus(t *testing.T, srv *httptest.Server, path string, setup func(*http.Request), values ...string) int {
	t.Helper()
	req, err := http.NewRequest(http.MethodPut, srv.URL+path, nil)
	if err != nil {
		t.Fatal(err)
	}
	for _, v := range values {
		req.Header.Add("Blobstore-Copy-From", v)
	}
	setup(req)
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	res.Body.Close()
	return res.StatusCode
}

// A signed BUILD_CACHE_URL token is scoped to one app's cache object. It must
// not be able to name any other object as a copy source and read it back.
func TestProtectCacheTokenRejectsCopyFrom(t *testing.T) {
	key := "cluster-key"
	srv := authServer(t, []string{key}, authorizer.New([]string{key}, nil, nil, 0))
	defer srv.Close()

	q := cacheQuery(key, blobstoreauth.CacheWrite, time.Now().Add(time.Hour))
	for _, src := range []string{"/repos/victim.tar", "/app-2-cache.tgz", "/slugs/layers/x.squashfs"} {
		got := copyFromStatus(t, srv, "/app-1-cache.tgz"+q, func(*http.Request) {}, src)
		if got < 400 {
			t.Fatalf("cache token Copy-From %s = %d, want >= 400", src, got)
		}
	}
	// Plain PUT with the same token still works.
	if got := copyFromStatus(t, srv, "/app-1-cache.tgz"+q, func(*http.Request) {}); got != http.StatusOK {
		t.Fatalf("cache token plain PUT = %d", got)
	}
}

func TestProtectBuildTokenRejectsCopyFrom(t *testing.T) {
	priv, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	pub, err := x509.MarshalPKIXPublicKey(&priv.PublicKey)
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	token, err := tokensigner.New(priv).Sign(&api.AccessToken{
		UserEmail:  "build:myapp",
		IssueTime:  timestamppb.New(now),
		ExpireTime: timestamppb.New(now.Add(15 * time.Minute)),
		Scopes:     []string{authz.ScopeBuildArtifacts},
		AppGrants:  []*api.AppGrant{{AppId: "app-1", Permissions: []string{"app:write"}}},
	})
	if err != nil {
		t.Fatal(err)
	}
	pk, err := authorizer.ParseTokenKey(base64.URLEncoding.EncodeToString(pub))
	if err != nil {
		t.Fatal(err)
	}
	srv := authServer(t, []string{"secret"}, authorizer.New([]string{"secret"}, nil, pk, time.Hour))
	defer srv.Close()

	bearer := func(req *http.Request) { req.Header.Set("Authorization", "Bearer "+token) }
	for _, src := range []string{"/repos/victim.tar", "/slugs/layers/other.squashfs", "/tarreceive/images/x.json"} {
		if got := copyFromStatus(t, srv, "/slugs/apps/app-1/layers/x.squashfs", bearer, src); got < 400 {
			t.Fatalf("build token Copy-From %s = %d, want >= 400", src, got)
		}
	}
	// A second Copy-From value must not slip past a check on the first.
	if got := copyFromStatus(t, srv, "/slugs/apps/app-1/layers/x.squashfs", bearer, "", "/repos/victim.tar"); got < 400 {
		t.Fatalf("build token multi-value Copy-From = %d, want >= 400", got)
	}
	if got := copyFromStatus(t, srv, "/slugs/apps/app-1/layers/x.squashfs", bearer); got != http.StatusOK {
		t.Fatalf("build token plain PUT = %d", got)
	}
}

// The cluster key (operators, backups) keeps Copy-From.
func TestProtectClusterKeyMayCopyFrom(t *testing.T) {
	keys := []string{"secret"}
	srv := authServer(t, keys, authorizer.New(keys, nil, nil, 0))
	defer srv.Close()
	for _, setup := range []func(*http.Request){
		func(req *http.Request) { req.SetBasicAuth("", "secret") },
		func(req *http.Request) { req.Header.Set("Authorization", "Bearer secret") },
	} {
		if got := copyFromStatus(t, srv, "/dst.txt", setup, "/src.txt"); got != http.StatusOK {
			t.Fatalf("cluster key Copy-From = %d", got)
		}
	}
}

// NEW-05: a build token for app-1 reads and writes only app-1's prefix. It
// cannot read or replace app-2's slug, nor the legacy shared directories.
func TestProtectBuildTokenScopedToOwnApp(t *testing.T) {
	token, tokens := buildTokenAuthorizer(t, "app-1")
	srv := authServer(t, []string{"secret"}, tokens)
	defer srv.Close()
	bearer := func(req *http.Request) { req.Header.Set("Authorization", "Bearer "+token) }

	for _, c := range []struct {
		method, path string
		ok           bool
	}{
		{http.MethodPut, "/slugs/apps/app-1/layers/abc.squashfs", true},
		{http.MethodGet, "/slugs/apps/app-1/layers/abc.squashfs", true},
		{http.MethodHead, "/slugs/apps/app-1/images/abc.json", true},
		{http.MethodPut, "/tarreceive/apps/app-1/images/abc.json", true},
		{http.MethodGet, "/slugs/apps/app-2/layers/abc.squashfs", false},
		{http.MethodPut, "/slugs/apps/app-2/layers/abc.squashfs", false},
		{http.MethodGet, "/tarreceive/apps/app-2/images/abc.json", false},
		{http.MethodGet, "/slugs/layers/abc.squashfs", false},
		{http.MethodPut, "/slugs/layers/abc.squashfs", false},
		{http.MethodPut, "/slugs/images/abc.json", false},
		{http.MethodGet, "/tarreceive/images/abc.json", false},
		{http.MethodPut, "/tarreceive/layers/abc.squashfs", false},
		{http.MethodGet, "/slugs/apps/app-1/layers/../../app-2/layers/abc.squashfs", false},
		{http.MethodDelete, "/slugs/apps/app-1/layers/abc.squashfs", false},
	} {
		code, ran := statusWith(t, srv, c.method, c.path, bearer)
		if c.ok && (code != http.StatusOK || !ran) {
			t.Errorf("%s %s = %d (inner ran %v), want 200", c.method, c.path, code, ran)
		}
		if !c.ok && (code < 400 || ran) {
			t.Errorf("%s %s = %d (inner ran %v), want refused", c.method, c.path, code, ran)
		}
	}
}

// NEW-05: a scoped credential cannot replace a content-addressed object that
// already exists. The cluster key still can (operator repair, tarreceive).
func TestProtectRefusesScopedPutOverExistingLayer(t *testing.T) {
	token, tokens := buildTokenAuthorizer(t, "app-1")
	existing := map[string]bool{
		"/slugs/apps/app-1/layers/abc.squashfs":  true,
		"/slugs/apps/app-1/images/abc.json":      true,
		"/tarreceive/apps/app-1/images/abc.json": true,
	}
	srv := authServerWithObjects(t, []string{"secret"}, tokens, existing)
	defer srv.Close()
	bearer := func(req *http.Request) { req.Header.Set("Authorization", "Bearer "+token) }

	for p := range existing {
		code, ran := statusWith(t, srv, http.MethodPut, p, bearer)
		if code != http.StatusConflict || ran {
			t.Errorf("build PUT over existing %s = %d (inner ran %v), want 409", p, code, ran)
		}
		// Reading it back is still fine.
		if code, ran := statusWith(t, srv, http.MethodGet, p, bearer); code != http.StatusOK || !ran {
			t.Errorf("build GET existing %s = %d", p, code)
		}
	}
	// A new content-addressed object is written.
	if code, ran := statusWith(t, srv, http.MethodPut, "/slugs/apps/app-1/layers/new.squashfs", bearer); code != http.StatusOK || !ran {
		t.Errorf("build PUT new layer = %d (inner ran %v)", code, ran)
	}
	// The cluster key may still replace one.
	basic := func(req *http.Request) { req.SetBasicAuth("", "secret") }
	if code, ran := statusWith(t, srv, http.MethodPut, "/slugs/apps/app-1/layers/abc.squashfs", basic); code != http.StatusOK || !ran {
		t.Errorf("cluster key PUT over existing = %d (inner ran %v)", code, ran)
	}
}

// NEW-05: a store error while checking for an existing object refuses the
// scoped PUT rather than writing over something that might be there.
func TestProtectScopedPutFailsClosedOnLookupError(t *testing.T) {
	token, tokens := buildTokenAuthorizer(t, "app-1")
	inner := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("X-Inner", "1")
		w.WriteHeader(http.StatusOK)
	})
	exists := func(string) (bool, error) { return false, errors.New("db down") }
	srv := httptest.NewServer(protect(inner, []string{"secret"}, tokens, nil, exists))
	defer srv.Close()
	code, ran := statusWith(t, srv, http.MethodPut, "/slugs/apps/app-1/layers/abc.squashfs", func(req *http.Request) {
		req.Header.Set("Authorization", "Bearer "+token)
	})
	if code < 500 || ran {
		t.Fatalf("lookup error = %d (inner ran %v), want 5xx", code, ran)
	}
}

// CORE-77: an admin's login token has the rights that the user has now.
func TestAnAdminTokenIsCheckedWithTheController(t *testing.T) {
	priv, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	token, err := tokensigner.New(priv).Sign(&api.AccessToken{UserId: "u", Scopes: []string{"cluster:admin"},
		IssueTime: timestamppb.New(now), ExpireTime: timestamppb.New(now.Add(10 * time.Minute))})
	if err != nil {
		t.Fatal(err)
	}
	var status int
	var answer ct.CallerGrants
	asked := 0
	ctrl := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		asked++
		w.WriteHeader(status)
		json.NewEncoder(w).Encode(answer)
	}))
	defer ctrl.Close()
	inner := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {})
	h := protect(inner, []string{"secret"}, authorizer.New([]string{"secret"}, nil, &priv.PublicKey, time.Hour), callergrants.New(ctrl.URL), nil)
	get := func(user, password string) int {
		req := httptest.NewRequest("GET", "/slugs/apps/a/x", nil)
		req.SetBasicAuth(user, password)
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		return rec.Code
	}
	for _, tc := range []struct {
		status, want int
		admin        bool
	}{{200, 200, true}, {200, 401, false}, {401, 401, false}, {403, 401, false}, {500, 503, false}} {
		status, answer = tc.status, ct.CallerGrants{UserID: "u", ClusterAdmin: tc.admin}
		if got := get("Bearer", token); got != tc.want {
			t.Errorf("the controller answers %d, admin %v: status=%d, want %d", tc.status, tc.admin, got, tc.want)
		}
	}
	asked = 0
	if got := get("", "secret"); got != 200 || asked != 0 {
		t.Errorf("cluster key: status=%d, asked %d times", got, asked)
	}
}
