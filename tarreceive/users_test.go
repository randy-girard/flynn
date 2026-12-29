package main

import (
	"archive/tar"
	"bufio"
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	api "github.com/randy-girard/flynn/controller/api"
	"github.com/randy-girard/flynn/controller/authorizer"
	"github.com/randy-girard/flynn/controller/authz"
	"github.com/randy-girard/flynn/controller/tokensigner"
	ct "github.com/randy-girard/flynn/controller/types"
	"google.golang.org/protobuf/types/known/timestamppb"
)

// CORE-90: the users of an app push its images. tarreceive stores and registers what it gets
// with the cluster key, so it decides what a user may bring.

// usersServer is a tarreceive whose controller answers by the credential.
type usersServer struct {
	*server
	t       *testing.T
	sign    func(*api.AccessToken) string
	up      *recordedUploads
	layers  map[string]*ct.ImageLayer
	made    []*ct.Artifact
	answers map[string]func(http.ResponseWriter)
}

func newUsersServer(t *testing.T) *usersServer {
	t.Helper()
	pubKey, privKey, err := tokensigner.GenerateKeyPair()
	if err != nil {
		t.Fatal(err)
	}
	pk, err := authorizer.ParseTokenKey(pubKey)
	if err != nil {
		t.Fatal(err)
	}
	signer, err := tokensigner.ParseSigningKey(privKey)
	if err != nil {
		t.Fatal(err)
	}
	u := &usersServer{t: t, up: &recordedUploads{}, layers: map[string]*ct.ImageLayer{}, answers: map[string]func(http.ResponseWriter){}}
	ctrl := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if answer := u.answers[strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")]; answer != nil && r.URL.Path == "/whoami/grants" {
			answer(w)
			return
		}
		w.WriteHeader(http.StatusUnauthorized)
	}))
	t.Cleanup(ctrl.Close)
	t.Setenv("CONTROLLER_URL", ctrl.URL)
	u.server = newServer(authorizer.New([]string{"tar-secret"}, nil, pk, time.Hour), nil)
	u.squash, u.upload = fakeSquash, u.up.upload
	u.fetchLayer = func(app, id string) (*ct.ImageLayer, error) {
		if l := u.layers[app+"/"+id]; l != nil {
			return l, nil
		}
		return nil, ct.ErrNotFound
	}
	u.layerExists = func(string) (bool, error) { return true, nil }
	var mu sync.Mutex
	u.createArtifact = func(a *ct.Artifact) error {
		mu.Lock()
		defer mu.Unlock()
		u.made = append(u.made, a)
		return nil
	}
	u.sign = func(in *api.AccessToken) string {
		now := time.Now()
		in.IssueTime, in.ExpireTime = timestamppb.New(now), timestamppb.New(now.Add(10*time.Minute))
		tok, err := signer.Sign(in)
		if err != nil {
			t.Fatal(err)
		}
		return tok
	}
	return u
}

// grants lets the controller answer for the credential.
func (u *usersServer) grants(credential, user string, grants ...ct.CallerAppGrant) string {
	u.answers[credential] = func(w http.ResponseWriter) {
		json.NewEncoder(w).Encode(ct.CallerGrants{UserID: user, AppGrants: grants})
	}
	return credential
}

func (u *usersServer) login(user string) string {
	// Each one is another token.
	return u.sign(&api.AccessToken{UserId: user, UserEmail: hex.EncodeToString([]byte(u.t.Name()))[:8] + time.Now().String()})
}

func on(app string, perms ...string) ct.CallerAppGrant {
	return ct.CallerAppGrant{AppID: app, Permissions: perms}
}

func (u *usersServer) manifest(token, app string, m *ct.ImageManifest) *httptest.ResponseRecorder {
	path := "/artifact"
	if app != "" {
		path += "?app=" + app
	}
	return postLayer(u.server, path, m.RawManifest(), bearer(token))
}

func image(ids ...string) *ct.ImageManifest {
	m := &ct.ImageManifest{Type: ct.ImageManifestTypeV1, Rootfs: []*ct.ImageRootfs{{Platform: ct.DefaultImagePlatform}}}
	for _, id := range ids {
		m.Rootfs[0].Layers = append(m.Rootfs[0].Layers, &ct.ImageLayer{ID: id, Type: ct.ImageLayerTypeSquashfs, Length: 8, Hashes: map[string]string{"sha512_256": "x"}})
	}
	return m
}

func TestTheUsersOfAnAppPushItsImages(t *testing.T) {
	u := newUsersServer(t)
	body, id := layerTar(t, "an image")
	down := u.login("down")
	u.answers[down] = func(w http.ResponseWriter) { w.WriteHeader(500) }
	suspended := u.login("suspended")
	u.answers[suspended] = func(w http.ResponseWriter) { w.WriteHeader(403) }
	mixed := u.login("mixed")
	u.grants(mixed, "somebody-else", on("app-1", authz.PermAppAdmin))
	signed := u.sign(&api.AccessToken{UserId: "sso", AppGrants: []*api.AppGrant{{AppId: "app-1", Permissions: []string{authz.PermAppDeploy}}}})
	revoked := u.sign(&api.AccessToken{UserId: "sso-2", AppGrants: []*api.AppGrant{{AppId: "app-1", Permissions: []string{authz.PermAppDeploy}}}})

	for name, tc := range map[string]struct {
		token, app string
		want       int
	}{
		"admin of the app":                 {u.grants(u.login("a"), "a", on("app-1", authz.PermAppAdmin)), "app-1", 200},
		"manage":                           {u.grants(u.login("m"), "m", on("app-1", authz.PermAppWrite)), "app-1", 200},
		"deploy":                           {u.grants(u.login("d"), "d", on("app-1", authz.PermAppDeploy)), "app-1", 200},
		"view":                             {u.grants(u.login("v"), "v", on("app-1", authz.PermAppRead)), "app-1", 403},
		"env and one-offs only":            {u.grants(u.login("e"), "e", on("app-1", authz.PermAppEnvWrite, authz.PermAppJobsRun)), "app-1", 403},
		"a user of another account":        {u.grants(u.login("o"), "o", on("app-2", authz.PermAppAdmin)), "app-1", 403},
		"view here, admin there":           {u.grants(u.login("b"), "b", on("app-1", authz.PermAppRead), on("app-2", authz.PermAppAdmin)), "app-1", 403},
		"no app named":                     {u.grants(u.login("n"), "n", on("app-1", authz.PermAppAdmin)), "", 400},
		"an app that is no ID":             {u.grants(u.login("t"), "t", on("app-1", authz.PermAppAdmin)), "../app-1", 400},
		"no grants":                        {u.grants(u.login("z"), "z"), "app-1", 403},
		"access token":                     {u.grants("flynn_pat_mine", "p", on("app-1", authz.PermAppWrite)), "app-1", 200},
		"access token of another account":  {u.grants("flynn_pat_other", "q", on("app-2", authz.PermAppWrite)), "app-1", 403},
		"access token without a user":      {u.grants("flynn_pat_nobody", "", on("app-1", authz.PermAppWrite)), "app-1", 401},
		"revoked access token":             {"flynn_pat_gone", "app-1", 401},
		"no token at all":                  {"nonsense", "app-1", 401},
		"token of the dashboard":           {u.grants(signed, "sso", on("app-1", authz.PermAppDeploy)), "app-1", 200},
		"what a token says is not enough":  {u.grants(revoked, "sso-2"), "app-1", 403},
		"the controller does not answer":   {down, "app-1", 503},
		"suspended":                        {suspended, "app-1", 403},
		"the controller names another one": {mixed, "app-1", 503},
		"a token without a user":           {u.sign(&api.AccessToken{AppGrants: []*api.AppGrant{{AppId: "app-1", Permissions: []string{authz.PermAppWrite}}}}), "app-1", 403},
		"a plugin job": {u.sign(&api.AccessToken{UserId: "x", Scopes: []string{authz.ScopePluginJob},
			AppGrants: []*api.AppGrant{{AppId: "app-1", Permissions: []string{authz.PermAppAdmin}}}}), "app-1", 403},
		"the event stream": {u.sign(&api.AccessToken{UserId: "x", Scopes: []string{authz.ScopeEventsRead},
			AppGrants: []*api.AppGrant{{AppId: "app-1", Permissions: []string{authz.PermAppAdmin}}}}), "app-1", 403},
	} {
		t.Run(name, func(t *testing.T) {
			u.up.urls, u.made, u.layers = nil, nil, map[string]*ct.ImageLayer{}
			path := "/layer/" + id
			if tc.app != "" {
				path += "?app=" + tc.app
			}
			rec := postLayer(u.server, path, body, bearer(tc.token))
			if rec.Code != tc.want {
				t.Fatalf("POST %s = %d %s, want %d", path, rec.Code, rec.Body.String(), tc.want)
			}
			u.layers["app-1/"+id] = &ct.ImageLayer{ID: id, Type: ct.ImageLayerTypeSquashfs, Length: 8}
			get := httptest.NewRecorder()
			req := httptest.NewRequest("GET", path, nil)
			bearer(tc.token)(req)
			u.ServeHTTP(get, req)
			if get.Code != tc.want {
				t.Fatalf("GET %s = %d %s, want %d", path, get.Code, get.Body.String(), tc.want)
			}
			if rec := u.manifest(tc.token, tc.app, image(id)); rec.Code != tc.want {
				t.Fatalf("the image = %d %s, want %d", rec.Code, rec.Body.String(), tc.want)
			}
			if tc.want != 200 {
				if len(u.up.list()) != 0 || len(u.made) != 0 {
					t.Fatalf("stored %v, registered %v", u.up.list(), u.made)
				}
				return
			}
			for _, url := range u.up.list() {
				if !strings.HasPrefix(url, "http://blobstore.discoverd/tarreceive/apps/app-1/") {
					t.Errorf("stored %s", url)
				}
			}
			if len(u.made) != 1 || !strings.HasPrefix(u.made[0].URI, "http://blobstore.discoverd/tarreceive/apps/app-1/images/") ||
				u.made[0].LayerURLTemplate != "http://blobstore.discoverd/tarreceive/apps/app-1/layers/{id}.squashfs" {
				t.Fatalf("registered %+v", u.made)
			}
		})
	}
}

// Hosts read the layers of an image with the cluster key, from the URL that the template and the
// ID of the layer give.
func TestAnImageOfAnAppHasItsOwnLayers(t *testing.T) {
	u := newUsersServer(t)
	user := u.grants(u.login("a"), "a", on("app-1", authz.PermAppAdmin))
	build := u.sign(&api.AccessToken{Scopes: []string{authz.ScopeBuildArtifacts}, AppGrants: []*api.AppGrant{{AppId: "app-1", Permissions: []string{authz.PermAppWrite}}}})
	mine, theirs := strings.Repeat("a", 64), strings.Repeat("b", 64)
	stored := &ct.ImageLayer{ID: mine, Type: ct.ImageLayerTypeSquashfs, Length: 4096, Hashes: map[string]string{"sha512_256": "stored"}, Meta: map[string]string{"tar.layer_id": mine}}
	u.layers["app-1/"+mine] = stored
	u.layers["app-2/"+theirs] = &ct.ImageLayer{ID: theirs}
	u.layers["app-1/../../app-2/layers/"+theirs] = &ct.ImageLayer{ID: theirs}

	odd := image(mine)
	odd.Rootfs[0].Layers[0].Type = "tar"
	odd.Rootfs[0].Layers[0].Meta = map[string]string{"layer_url": "file:///etc/shadow"}
	odd.Entrypoints = map[string]*ct.ImageEntrypoint{"_default": {Args: []string{"/run"}, LinuxCapabilities: []string{"CAP_SYS_ADMIN"}}, "other": nil}
	two := image(mine)
	two.Rootfs = append(two.Rootfs, image(mine).Rootfs...)
	for who, token := range map[string]string{"user": user, "build": build} {
		for name, tc := range map[string]struct {
			image *ct.ImageManifest
			want  int
		}{
			"its own layer":           {image(mine), 200},
			"other facts of a layer":  {odd, 200},
			"a layer of another app":  {image(theirs), 400},
			"one of each":             {image(mine, theirs), 400},
			"a path to another app":   {image("../../app-2/layers/" + theirs), 400},
			"a URL":                   {image("http://169.254.169.254/x"), 400},
			"no layer":                {image(), 400},
			"no root":                 {&ct.ImageManifest{Type: ct.ImageManifestTypeV1}, 400},
			"two roots":               {two, 400},
			"an empty root":           {&ct.ImageManifest{Type: ct.ImageManifestTypeV1, Rootfs: []*ct.ImageRootfs{nil}}, 400},
			"an empty layer":          {&ct.ImageManifest{Type: ct.ImageManifestTypeV1, Rootfs: []*ct.ImageRootfs{{Layers: []*ct.ImageLayer{nil}}}}, 400},
			"more layers than a host": {image(strings.Split(strings.Repeat(mine+" ", 200), " ")[:200]...), 400},
		} {
			u.up.urls, u.up.body, u.made = nil, nil, nil
			rec := u.manifest(token, "app-1", tc.image)
			if rec.Code != tc.want {
				t.Errorf("%s, %s: %d %s, want %d", who, name, rec.Code, rec.Body.String(), tc.want)
				continue
			}
			if tc.want != 200 {
				if len(u.made) != 0 || len(u.up.list()) != 0 {
					t.Errorf("%s, %s: registered %v, stored %v", who, name, u.made, u.up.list())
				}
				if strings.Contains(rec.Body.String(), "app-2") && !strings.Contains(name, "path") {
					t.Errorf("%s, %s: the answer names the other app: %s", who, name, rec.Body.String())
				}
				continue
			}
			for _, raw := range [][]byte{u.made[0].RawManifest, u.up.body[u.made[0].URI]} {
				var got ct.ImageManifest
				if err := json.Unmarshal(raw, &got); err != nil {
					t.Fatal(err)
				}
				l := got.Rootfs[0].Layers[0]
				if l.Type != stored.Type || l.Length != stored.Length || l.Hashes["sha512_256"] != "stored" || len(l.Meta) != 1 {
					t.Errorf("%s, %s: the layer is what the caller says: %+v", who, name, l)
				}
				if e := got.Entrypoints["_default"]; e != nil && (len(e.LinuxCapabilities) != 0 || len(e.Args) != 1) {
					t.Errorf("%s, %s: entrypoint %+v", who, name, e)
				}
			}
		}
	}
}

func TestAManifestHasALimit(t *testing.T) {
	u := newUsersServer(t)
	mine := strings.Repeat("a", 64)
	u.layers["app-1/"+mine] = &ct.ImageLayer{ID: mine}
	user := u.grants(u.login("a"), "a", on("app-1", authz.PermAppAdmin))
	build := u.sign(&api.AccessToken{Scopes: []string{authz.ScopeBuildArtifacts}, AppGrants: []*api.AppGrant{{AppId: "app-1", Permissions: []string{authz.PermAppWrite}}}})
	for name, tc := range map[string]struct {
		auth func(*http.Request)
		size int
		want int
	}{
		"a user":               {bearer(user), 1<<20 - 2000, 200},
		"a user with more":     {bearer(user), 1 << 20, 413},
		"a build with more":    {bearer(build), 1 << 20, 413},
		"the cluster":          {clusterKey, 2 << 20, 200},
		"the cluster has some": {clusterKey, 17 << 20, 413},
	} {
		m := image(mine)
		m.Entrypoints = map[string]*ct.ImageEntrypoint{"_default": {Args: []string{strings.Repeat("x", tc.size)}}}
		if rec := postLayer(u.server, "/artifact?app=app-1", m.RawManifest(), tc.auth); rec.Code != tc.want {
			t.Errorf("%s: %d %.200s, want %d", name, rec.Code, rec.Body.String(), tc.want)
		}
	}
}

// Small JSON objects become large ones in memory. What an image has no use for is not kept.
func TestAManifestTakesLittleMemory(t *testing.T) {
	u := newUsersServer(t)
	user := u.grants(u.login("a"), "a", on("app-1", authz.PermAppDeploy))
	for name, tc := range map[string]struct{ before, item, after string }{
		"layers":      {`{"rootfs":[{"layers":[`, `{"meta":{"":""},"hashes":{"":""}}`, `]}]}`},
		"nothing":     {`{"rootfs":[{"layers":[`, `{}`, `]}]}`},
		"roots":       {`{"rootfs":[`, `{"layers":[{}]}`, `]}`},
		"the meta":    {`{"rootfs":[],"meta":{`, `"%06d":""`, `}}`},
		"other names": {`{"rootfs":[],"x":[`, `{}`, `]}`},
	} {
		var body strings.Builder
		body.WriteString(tc.before)
		for i := 0; body.Len() < 1<<20-100; i++ {
			if i > 0 {
				body.WriteByte(',')
			}
			body.WriteString(strings.ReplaceAll(tc.item, "%06d", fmt.Sprintf("%06d", i)))
		}
		body.WriteString(tc.after)
		var before, after runtime.MemStats
		runtime.ReadMemStats(&before)
		rec := postLayer(u.server, "/artifact?app=app-1", []byte(body.String()), bearer(user))
		runtime.ReadMemStats(&after)
		if rec.Code != http.StatusBadRequest {
			t.Errorf("%s: %d %s", name, rec.Code, rec.Body.String())
		}
		if made := after.TotalAlloc - before.TotalAlloc; made > 40<<20 {
			t.Errorf("%s: a manifest of %d bytes takes %d MiB", name, body.Len(), made>>20)
		}
	}
}

// slowBody gives its first part and waits for go before the rest.
type slowBody struct {
	io.Reader
	rest    io.Reader
	started chan<- struct{}
	more    <-chan struct{}
}

func (b *slowBody) Read(p []byte) (int, error) {
	n, err := b.Reader.Read(p)
	if err == io.EOF && b.rest != nil {
		b.started <- struct{}{}
		<-b.more
		b.Reader, b.rest = b.rest, nil
		return b.Reader.Read(p)
	}
	return n, err
}

func TestManifestsTakeTurns(t *testing.T) {
	u := newUsersServer(t)
	u.slotWait = 50 * time.Millisecond
	mine := strings.Repeat("a", 64)
	u.layers["app-1/"+mine] = &ct.ImageLayer{ID: mine}
	raw := image(mine).RawManifest()
	started, more := make(chan struct{}, 9), make(chan struct{})
	slow := func(token string) chan int {
		out := make(chan int, 1)
		go func() {
			rec := httptest.NewRecorder()
			req := httptest.NewRequest("POST", "/artifact?app=app-1", &slowBody{bytes.NewReader(raw[:9]), bytes.NewReader(raw[9:]), started, more})
			bearer(token)(req)
			u.ServeHTTP(rec, req)
			out <- rec.Code
		}()
		<-started
		return out
	}
	a := u.grants(u.login("a"), "a", on("app-1", authz.PermAppDeploy))
	b := u.grants(u.login("b"), "b", on("app-1", authz.PermAppDeploy))
	build := u.sign(&api.AccessToken{Scopes: []string{authz.ScopeBuildArtifacts}, AppGrants: []*api.AppGrant{{AppId: "app-1", Permissions: []string{authz.PermAppWrite}}}})
	first, second := slow(a), slow(a)
	if rec := postLayer(u.server, "/artifact?app=app-1", raw, bearer(a)); rec.Code != 503 || rec.Header().Get("Retry-After") == "" {
		t.Errorf("the third manifest of one user = %d %s", rec.Code, rec.Body.String())
	}
	for name, auth := range map[string]func(*http.Request){"another user": bearer(b), "a build": bearer(build), "the cluster": clusterKey} {
		if rec := postLayer(u.server, "/artifact?app=app-1", raw, auth); rec.Code != 200 {
			t.Errorf("%s = %d %s", name, rec.Code, rec.Body.String())
		}
	}
	close(more)
	if x, y := <-first, <-second; x != 200 || y != 200 {
		t.Errorf("the slow ones = %d, %d", x, y)
	}
	if rec := postLayer(u.server, "/artifact?app=app-1", raw, bearer(a)); rec.Code != 200 {
		t.Errorf("afterwards = %d %s", rec.Code, rec.Body.String())
	}
}

func TestAManifestThatStopsIsCutOff(t *testing.T) {
	u := newUsersServer(t)
	u.idleTimeout = 100 * time.Millisecond
	user := u.grants(u.login("a"), "a", on("app-1", authz.PermAppDeploy))
	srv := stallServer(t, u.server)
	conn, err := net.Dial("tcp", srv.Listener.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	fmt.Fprintf(conn, "POST /artifact?app=app-1 HTTP/1.1\r\nHost: x\r\nAuthorization: Bearer %s\r\nContent-Length: 1000\r\n\r\n{", user)
	if res, body := readAnswer(t, conn, bufio.NewReader(conn), 5*time.Second); res.StatusCode != http.StatusRequestTimeout {
		t.Fatalf("%d %s", res.StatusCode, body)
	}
}

func tarOf(t *testing.T, entries ...*tar.Header) ([]byte, string) {
	t.Helper()
	var buf bytes.Buffer
	tw := tar.NewWriter(&buf)
	for _, h := range entries {
		h.Uid, h.Gid, h.Mode = os.Getuid(), os.Getgid(), 0644
		if err := tw.WriteHeader(h); err != nil {
			t.Fatal(err)
		}
		if _, err := tw.Write(make([]byte, h.Size)); err != nil {
			t.Fatal(err)
		}
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256(buf.Bytes())
	return buf.Bytes(), hex.EncodeToString(sum[:])
}

// sparseTar is a file of size bytes that has none of them (GNU sparse format 0.1).
func sparseTar(t *testing.T, size string) ([]byte, string) {
	t.Helper()
	// archive/tar writes no sparse files: swap in records of the same length.
	records := map[string]string{"GNU.sparse.map": "0,0", "GNU.sparse.size": size, "GNU.sparse.numblocks": "1"}
	pax := map[string]string{}
	for k, v := range records {
		pax["XXX"+k[3:]] = v
	}
	body, _ := tarOf(t, &tar.Header{Name: "big", Typeflag: tar.TypeReg, PAXRecords: pax, Format: tar.FormatPAX})
	body = bytes.ReplaceAll(body, []byte("XXX.sparse"), []byte("GNU.sparse"))
	sum := sha256.Sum256(body)
	return body, hex.EncodeToString(sum[:])
}

func TestALayerOfAUserIsNoBomb(t *testing.T) {
	u := newUsersServer(t)
	user := u.grants(u.login("a"), "a", on("app-1", authz.PermAppAdmin))
	for name, tc := range map[string]struct {
		make func() ([]byte, string)
		auth func(*http.Request)
		want int
	}{
		"files":                     {func() ([]byte, string) { return tarOf(t, &tar.Header{Name: "a", Size: 5000, Typeflag: tar.TypeReg}) }, bearer(user), 200},
		"a small file with holes":   {func() ([]byte, string) { return sparseTar(t, "9") }, bearer(user), 200},
		"a file that is much more":  {func() ([]byte, string) { return sparseTar(t, "8388608") }, bearer(user), 400},
		"the same of the cluster":   {func() ([]byte, string) { return sparseTar(t, "8388608") }, clusterKey, 200},
		"a mark of the overlay":     {func() ([]byte, string) { return tarOf(t, xattr("trusted.overlay.redirect")) }, bearer(user), 400},
		"a capability of a program": {func() ([]byte, string) { return tarOf(t, xattr("user.capability")) }, bearer(user), 200},
	} {
		t.Run(name, func(t *testing.T) {
			u.up.urls = nil
			body, id := tc.make()
			rec := postLayer(u.server, "/layer/"+id+"?app=app-1", body, tc.auth)
			if rec.Code != tc.want {
				t.Fatalf("%d %s, want %d", rec.Code, rec.Body.String(), tc.want)
			}
			if tc.want != 200 && len(u.up.list()) != 0 {
				t.Fatalf("stored %v", u.up.list())
			}
		})
	}
}

func xattr(name string) *tar.Header {
	return &tar.Header{Name: "a", Typeflag: tar.TypeReg, Format: tar.FormatPAX, PAXRecords: map[string]string{"SCHILY.xattr." + name: "/x"}}
}

// The ID of a layer becomes a part of a blobstore URL.
func TestTheIDOfALayerIsNoPath(t *testing.T) {
	u := newUsersServer(t)
	user := u.grants(u.login("a"), "a", on("app-1", authz.PermAppAdmin))
	u.fetchLayer = func(app, id string) (*ct.ImageLayer, error) {
		t.Errorf("asked the blobstore for %s of %s", id, app)
		return nil, ct.ErrNotFound
	}
	for _, id := range []string{"..%252F..%252Fapp-2%252Flayers%252F" + strings.Repeat("b", 64), "x%3Fy", "..", strings.Repeat("A", 64), strings.Repeat("a", 65)} {
		for who, auth := range map[string]func(*http.Request){"user": bearer(user), "cluster key": clusterKey} {
			for method, want := range map[string]int{"GET": 404, "POST": 400} {
				rec := httptest.NewRecorder()
				req := httptest.NewRequest(method, "/layer/"+id+"?app=app-1", strings.NewReader("x"))
				auth(req)
				u.ServeHTTP(rec, req)
				if rec.Code != want && rec.Code != http.StatusMovedPermanently && rec.Code != http.StatusTemporaryRedirect && rec.Code != 404 {
					t.Errorf("%s %s as %s = %d, want %d", method, id, who, rec.Code, want)
				}
			}
		}
	}
	if len(u.up.list()) != 0 {
		t.Errorf("stored %v", u.up.list())
	}
}

// Users share a part of the slots and of the disk: a build always finds one.
func TestUsersLeaveRoomForBuilds(t *testing.T) {
	u := newUsersServer(t)
	u.setConcurrency(2)
	u.uploads = make(chan struct{}, 6)
	u.slotWait = 50 * time.Millisecond
	users := map[string]string{}
	for _, name := range []string{"a", "b"} {
		users[name] = u.grants(u.login(name), name, on("app-1", authz.PermAppDeploy))
	}
	build := u.sign(&api.AccessToken{Scopes: []string{authz.ScopeBuildArtifacts}, AppGrants: []*api.AppGrant{{AppId: "app-1", Permissions: []string{authz.PermAppWrite}}}})
	started, done := make(chan string, 9), make(chan struct{})
	u.squash = func(src, dst string) error { started <- dst; <-done; return fakeSquash(src, dst) }
	push := func(token, content string) chan *httptest.ResponseRecorder {
		body, id := layerTar(t, content)
		out := make(chan *httptest.ResponseRecorder, 1)
		go func() { out <- postLayer(u.server, "/layer/"+id+"?app=app-1", body, bearer(token)) }()
		return out
	}
	waitFor := func(what string, ok func() bool) {
		t.Helper()
		for end := time.Now().Add(5 * time.Second); !ok(); time.Sleep(time.Millisecond) {
			if time.Now().After(end) {
				t.Fatalf("no %s", what)
			}
		}
	}
	uploading := func(n int) func() bool {
		return func() bool { return len(u.uploads) == n }
	}
	first := push(users["a"], "1")
	<-started
	second := push(users["a"], "2")
	waitFor("second upload", uploading(2))
	if rec := <-push(users["a"], "3"); rec.Code != 503 || rec.Header().Get("Retry-After") == "" || !strings.Contains(rec.Body.String(), "you are already sending 2") {
		t.Fatalf("the third of one user = %d %s", rec.Code, rec.Body.String())
	}
	third := push(users["b"], "4")
	waitFor("upload of the other user", uploading(3))
	if rec := <-push(users["b"], "5"); rec.Code != 503 || !strings.Contains(rec.Body.String(), "half of MAX_CONCURRENT_UPLOADS=6") {
		t.Fatalf("more than half of the slots = %d %s", rec.Code, rec.Body.String())
	}
	// Only one of the users' layers is being squashed, so the one of the build starts at once.
	time.Sleep(50 * time.Millisecond)
	if n := len(started); n != 0 || len(u.sem) != 1 {
		t.Fatalf("%d more layers of users are being squashed, %d of 2 slots taken", n, len(u.sem))
	}
	fourth := push(build, "6")
	select {
	case <-started:
	case <-time.After(5 * time.Second):
		t.Fatal("the build waits for the users")
	}
	close(done)
	for name, out := range map[string]chan *httptest.ResponseRecorder{"first": first, "second": second, "third": third, "build": fourth} {
		if rec := <-out; rec.Code != 200 {
			t.Errorf("%s = %d %s", name, rec.Code, rec.Body.String())
		}
	}
	// All of them gave their slot back.
	if rec := <-push(users["a"], "7"); rec.Code != 200 || u.uploadTurns.all != 0 || u.unpackTurns.all != 0 {
		t.Errorf("afterwards = %d %s, %d uploads of users", rec.Code, rec.Body.String(), u.uploadTurns.all)
	}
}

func TestUsersLeaveHalfOfTheDisk(t *testing.T) {
	u := newUsersServer(t)
	user := u.grants(u.login("a"), "a", on("app-1", authz.PermAppDeploy))
	build := u.sign(&api.AccessToken{Scopes: []string{authz.ScopeBuildArtifacts}, AppGrants: []*api.AppGrant{{AppId: "app-1", Permissions: []string{authz.PermAppWrite}}}})
	body, id := layerTar(t, strings.Repeat("x", 100<<10))
	need := int64(2 * len(body))
	for name, tc := range map[string]struct {
		token             string
		free, outstanding int64
		want              int
	}{
		"half is enough":           {user, 2*need + 4*blockSize, 0, 200},
		"less than half":           {user, 2*need - 2, 0, 507},
		"others have reserved":     {user, 4 * need, 3 * need, 503},
		"not even one layer fits":  {user, need - 1, 0, 507},
		"a build takes all of it":  {build, need + 1, 0, 200},
		"a build beside the users": {build, 4 * need, 2 * need, 200},
	} {
		u.disk = &diskGuard{minFree: 1, free: func(string) (int64, error) { return tc.free, nil }, outstanding: tc.outstanding}
		if rec := postLayer(u.server, "/layer/"+id+"?app=app-1", body, bearer(tc.token)); rec.Code != tc.want {
			t.Errorf("%s = %d %s, want %d", name, rec.Code, rec.Body.String(), tc.want)
		}
	}
	// Without a length nothing could be reserved.
	req := httptest.NewRequest("POST", "/layer/"+id+"?app=app-1", onlyReader{bytes.NewReader(body)})
	req.ContentLength = -1
	bearer(user)(req)
	rec := httptest.NewRecorder()
	u.ServeHTTP(rec, req)
	if rec.Code != http.StatusLengthRequired {
		t.Errorf("no length = %d %s", rec.Code, rec.Body.String())
	}
}
