package data

import (
	"slices"
	"strings"
	"testing"
	"time"

	ct "github.com/randy-girard/flynn/controller/types"
	"github.com/randy-girard/flynn/pkg/random"
	"github.com/randy-girard/flynn/pkg/secretbox"
	router "github.com/randy-girard/flynn/router/types"
)

// scaledApp has a release that runs.
func scaledApp(t *testing.T, f *secretsFixture, formations *FormationRepo) (*ct.App, *ct.Release) {
	t.Helper()
	app := lifecycleApp(t, f.apps, nil)
	release := &ct.Release{AppID: app.ID, Env: map[string]string{"NAME": app.Name}, Processes: map[string]ct.ProcessType{"web": {}}}
	must(t, f.releases.Add(release))
	must(t, f.apps.SetRelease(app, release.ID))
	_, err := formations.AddScaleRequest(&ct.ScaleRequest{AppID: app.ID, ReleaseID: release.ID, NewProcesses: &map[string]int{"web": 1}}, false)
	must(t, err)
	return app, release
}

// CORE-112: one value that does not open ended the lists of all apps. A reader that keeps what it
// has asks for a mark at such a row, and gets the others. All other readers get the error.
func TestAListWithARowThatCannotBeRead(t *testing.T) {
	const dbname = "controllertest_unreadable"
	secretsDB(t, dbname)
	key := newMasterKey(t)
	db := newController(t, dbname, secretbox.Keys{key})
	must(t, NewSecretsRepo(db).Enable(key.ID()))
	f := newSecretsFixture(t, db)
	formations := NewFormationRepo(db, f.apps, f.releases, NewArtifactRepo(db))
	sinks, certs := NewSinkRepo(db), NewManagedCertificateRepo(db)
	broken, brokenRelease := scaledApp(t, f, formations)
	good, goodRelease := scaledApp(t, f, formations)
	addon, addonRelease := scaledApp(t, f, formations)
	resource := &ct.Resource{ProviderID: f.resource.ProviderID, ExternalID: "/x/" + random.String(8), Env: map[string]string{"A": "b"}, Apps: []string{addon.ID}}
	must(t, f.resources.Add(resource))
	goodSink := &ct.Sink{Kind: ct.SinkKindSyslog, Config: f.sink.Config}
	must(t, sinks.Add(goodSink))
	c := secretCert(t, "tcp.example.com")
	tcp := router.TCPRoute{Service: "x", Port: 13777, TLSMode: "terminate", Domain: "tcp.example.com", Certificate: &router.Certificate{Cert: c.Cert, Key: c.PrivateKey}}.ToRoute()
	tcp.ParentRef = f.route.ParentRef
	must(t, f.routes.Add(tcp))

	since := time.Time{}
	type row struct{ unreadable, secret string }
	type list struct {
		name       string
		bad, good  string // the ids of two rows
		read       func(mark bool) (map[string]row, error)
		wantReason string
	}
	expanded := func(read func(*FormationRepo) ([]*ct.ExpandedFormation, error)) func(bool) (map[string]row, error) {
		return func(mark bool) (map[string]row, error) {
			repo := formations
			if mark {
				repo = repo.MarkUnreadable()
			}
			list, err := read(repo)
			out := map[string]row{}
			for _, ef := range list {
				out[ef.Release.ID] = row{ef.Unreadable, ef.Release.Env["NAME"]}
				if (ef.DiscoverdAllow == nil) != (ef.Unreadable != "" && ef.App.ID == addon.ID) {
					t.Errorf("%s may open %#v, with the mark %q", ef.App.Name, ef.DiscoverdAllow, ef.Unreadable)
				}
			}
			return out, err
		}
	}
	routes := func(read func(*RouteRepo) ([]*router.Route, error)) func(bool) (map[string]row, error) {
		return func(mark bool) (map[string]row, error) {
			repo := f.routes
			if mark {
				repo = repo.MarkUnreadable()
			}
			list, err := read(repo)
			out := map[string]row{}
			for _, r := range list {
				secret := ""
				if r.Certificate != nil {
					secret = r.Certificate.Key + r.Certificate.Cert
				}
				out[r.ID] = row{r.Unreadable, secret}
			}
			return out, err
		}
	}
	managed := func(read func(*ManagedCertificateRepo) ([]*ct.ManagedCertificate, error)) func(bool) (map[string]row, error) {
		return func(mark bool) (map[string]row, error) {
			repo := certs
			if mark {
				repo = repo.MarkUnreadable()
			}
			list, err := read(repo)
			out := map[string]row{}
			for _, c := range list {
				out[c.ID] = row{c.Unreadable, c.Key}
			}
			return out, err
		}
	}
	sinkRows := func(read func(*SinkRepo) ([]*ct.Sink, error)) func(bool) (map[string]row, error) {
		return func(mark bool) (map[string]row, error) {
			repo := sinks
			if mark {
				repo = repo.MarkUnreadable()
			}
			list, err := read(repo)
			out := map[string]row{}
			for _, s := range list {
				secret := ""
				if s.Config != nil {
					secret = string(*s.Config)
				}
				out[s.ID] = row{s.Unreadable, secret}
			}
			return out, err
		}
	}
	active := expanded(func(r *FormationRepo) ([]*ct.ExpandedFormation, error) { return r.ListActive() })
	formationsSince := expanded(func(r *FormationRepo) ([]*ct.ExpandedFormation, error) { return r.ListSince(since) })
	one := expanded(func(r *FormationRepo) (list []*ct.ExpandedFormation, err error) {
		for _, x := range []struct{ app, release string }{{broken.ID, brokenRelease.ID}, {good.ID, goodRelease.ID}} {
			ef, err := r.GetExpanded(x.app, x.release, true)
			if err != nil {
				return nil, err
			}
			list = append(list, ef)
		}
		return list, nil
	})
	allRoutes := routes(func(r *RouteRepo) ([]*router.Route, error) { return r.List("") })
	routePage := routes(func(r *RouteRepo) ([]*router.Route, error) { return r.ListPage(RouteListScope{}, nil, "", "", 100) })
	managedRoute, err := certs.GetByRouteID(f.cert.RouteID)
	must(t, err)
	lists := []list{
		{"active formations", brokenRelease.ID, goodRelease.ID, active, "releases.env"},
		{"formations", brokenRelease.ID, goodRelease.ID, formationsSince, "releases.env"},
		{"one formation of the stream", brokenRelease.ID, goodRelease.ID, one, "releases.env"},
		{"active formations, with an add-on", addonRelease.ID, goodRelease.ID, active, "resources.env"},
		{"routes", f.route.ID, managedRoute.RouteID, allRoutes, "certificates.key"},
		{"a page of routes", f.route.ID, managedRoute.RouteID, routePage, "certificates.key"},
		{"tcp routes", tcp.ID, managedRoute.RouteID, allRoutes, "certificates.key"},
		{"a page of tcp routes", tcp.ID, managedRoute.RouteID, routePage, "certificates.key"},
		{"managed certificates", f.cert.ID, "", managed(func(r *ManagedCertificateRepo) ([]*ct.ManagedCertificate, error) { return r.ListSince(since) }), "managed_certificates.key"},
		{"all managed certificates", f.cert.ID, "", managed(func(r *ManagedCertificateRepo) ([]*ct.ManagedCertificate, error) { return r.List() }), "managed_certificates.key"},
		{"certificates that end", f.cert.ID, "", managed(func(r *ManagedCertificateRepo) ([]*ct.ManagedCertificate, error) {
			return r.ListExpiring(time.Now().Add(48 * time.Hour))
		}), "managed_certificates.key"},
		{"issued certificates", f.cert.ID, "", managed(func(r *ManagedCertificateRepo) ([]*ct.ManagedCertificate, error) {
			return r.ListByStatus(ct.ManagedCertificateStatusIssued)
		}), "managed_certificates.key"},
		{"sinks", f.sink.ID, goodSink.ID, sinkRows(func(r *SinkRepo) ([]*ct.Sink, error) { return r.List() }), "sinks.config"},
		{"sinks of the stream", f.sink.ID, goodSink.ID, sinkRows(func(r *SinkRepo) ([]*ct.Sink, error) { return r.ListSince(since) }), "sinks.config"},
	}
	if found, err := NewSecretsRepo(db).Unreadable(); err != nil || len(found) != 0 {
		t.Fatalf("before a row is damaged: %+v, %v", found, err)
	}
	for _, l := range lists {
		for _, mark := range []bool{false, true} {
			rows, err := l.read(mark)
			if err != nil || rows[l.bad].unreadable != "" || rows[l.bad].secret == "" {
				t.Fatalf("%s, before a row is damaged: %v, %v", l.name, rows, err)
			}
		}
	}

	// The value of one row in another one does not open.
	for _, sql := range []struct {
		query string
		args  []interface{}
	}{
		{`UPDATE releases SET env = (SELECT env FROM releases WHERE release_id = $1) WHERE release_id = $2`, []interface{}{f.first.ID, brokenRelease.ID}},
		{`UPDATE resources SET env = (SELECT env FROM releases WHERE release_id = $1) WHERE resource_id = $2`, []interface{}{f.first.ID, resource.ID}},
		{`UPDATE certificates SET key = (SELECT key FROM managed_certificates WHERE key <> '') WHERE id = $1`, []interface{}{f.route.Certificate.ID}},
		{`UPDATE certificates SET key = (SELECT key FROM managed_certificates WHERE key <> '') WHERE id = $1`, []interface{}{tcp.Certificate.ID}},
		{`UPDATE sinks SET config = (SELECT env FROM releases WHERE release_id = $1) WHERE sink_id = $2`, []interface{}{f.first.ID, f.sink.ID}},
	} {
		execSQL(t, db, sql.query, sql.args...)
	}
	execSQL(t, db, `UPDATE managed_certificates SET key = (SELECT key FROM certificates LIMIT 1) || 'x' WHERE key <> ''`)
	for _, l := range lists {
		if _, err := l.read(false); !isSecretError(err) {
			t.Errorf("%s: %v, want a SecretError for a reader that did not ask for marks", l.name, err)
		}
		rows, err := l.read(true)
		if err != nil {
			t.Errorf("%s: %v", l.name, err)
			continue
		}
		bad, ok := rows[l.bad]
		if !ok || !strings.Contains(bad.unreadable, "cannot decrypt "+l.wantReason) || l.wantReason != "resources.env" && bad.secret != "" {
			t.Errorf("%s: the damaged row is %+v (%v)", l.name, bad, ok)
		}
		if g := rows[l.good]; l.good != "" && (g.unreadable != "" || g.secret == "") {
			t.Errorf("%s: the good row is %+v", l.name, g)
		}
	}

	// The same rows are reported, with a name that says something to a person. An old release that
	// cannot be read stops nobody, and neither does what was deleted.
	execSQL(t, db, `UPDATE releases SET env = (SELECT env FROM releases WHERE release_id = $1) WHERE release_id = $2`, f.first.ID, f.second.ID)
	stopped, stoppedRelease := scaledApp(t, f, formations)
	next := &ct.Release{AppID: stopped.ID, Processes: stoppedRelease.Processes}
	must(t, f.releases.Add(next))
	must(t, f.apps.SetRelease(stopped, next.ID))
	execSQL(t, db, `UPDATE releases SET env = (SELECT env FROM releases WHERE release_id = $1) WHERE release_id = $2`, f.first.ID, stoppedRelease.ID)
	report := func() []string {
		t.Helper()
		found, err := NewSecretsRepo(db).Unreadable()
		must(t, err)
		var out []string
		for _, u := range found {
			if !strings.Contains(u.Error, "cannot decrypt "+u.Secret) || strings.Contains(u.Error, f.marker) {
				t.Errorf("the error of %+v", u)
			}
			out = append(out, u.Secret+" "+u.Row+" "+u.Name)
		}
		slices.Sort(out)
		return out
	}
	want := []string{
		"certificates.key " + f.route.Certificate.ID + " " + f.route.Domain,
		"certificates.key " + tcp.Certificate.ID + " " + tcp.Domain,
		"managed_certificates.key " + f.cert.ID + " " + f.cert.Domain,
		"releases.env " + brokenRelease.ID + " " + broken.Name,
		"releases.env " + f.second.ID + " " + f.app.Name,
		"releases.env " + stoppedRelease.ID + " " + stopped.Name, // it runs still
		"resources.env " + resource.ID + " " + addon.Name,
		"sinks.config " + f.sink.ID + " " + f.app.Name,
	}
	slices.Sort(want)
	if got := report(); !slices.Equal(got, want) {
		t.Errorf("reported:\n%s\nwant:\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
	execSQL(t, db, `UPDATE formations SET processes = '{"web": 0}' WHERE release_id = $1`, stoppedRelease.ID)
	execSQL(t, db, `UPDATE resources SET deleted_at = now()`)
	execSQL(t, db, `UPDATE sinks SET deleted_at = now()`)
	want = slices.DeleteFunc(want, func(s string) bool {
		return strings.Contains(s, stoppedRelease.ID) || strings.HasPrefix(s, "resources") || strings.HasPrefix(s, "sinks")
	})
	if got := report(); !slices.Equal(got, want) {
		t.Errorf("after some are gone, reported:\n%s\nwant:\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
	execSQL(t, db, `UPDATE sinks SET deleted_at = NULL`)

	// Without a key nothing opens. That is no matter of a row, and stays an error.
	other := secretsPool(t, dbname, secretsAppName, PrepareStatements)
	if _, err := NewSecretsRepo(other).Unreadable(); !isSecretError(err) {
		t.Errorf("a report without the key: %v", err)
	}
	if list, err := NewSinkRepo(other).MarkUnreadable().List(); !isSecretError(err) {
		t.Errorf("a controller without the key lists %v, %v", list, err)
	}
	// A data key that is gone is one of the row: no other try finds it.
	execSQL(t, db, `UPDATE sinks SET config = to_jsonb(replace(config #>> '{}', $1, $2)) WHERE sink_id = $3`, secretbox.SealedWith(secretsStatus(t, db).DataKeyID), secretbox.SealedWith("gone"), f.sink.ID)
	if rows, err := lists[len(lists)-1].read(true); err != nil || !strings.Contains(rows[f.sink.ID].unreadable, "the data key gone is not in the database") {
		t.Errorf("a row whose data key is gone: %v, %v", rows, err)
	}
}

// Only a value that nobody can read is marked. One that another controller can read is not.
func TestWhatAMarkerMarks(t *testing.T) {
	for _, x := range []struct {
		name, stored string
		marked       bool
	}{
		{"half a value", `"` + secretbox.Prefix, true},
		{"a value without its end", `"` + secretbox.SealedWith("k1") + `"`, true},
		{"another form", `[1]`, true},
		{"a newer format", `"` + secretbox.Prefix + `v99:k1:xxxx"`, false},
		{"no key at all", `"` + secretbox.SealedWith("k1") + `xxxx"`, false},
	} {
		var env map[string]string
		m := &marker{}
		err := m.openJSON(secretReleaseEnv, "1", []byte(x.stored), &env)
		if reason := m.unreadable(); (err == nil) != x.marked || (reason != "") != x.marked || env != nil {
			t.Errorf("%s: %v, %v, marked with %q", x.name, env, err, reason)
		}
	}
}
