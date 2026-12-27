package data

import (
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	ct "github.com/randy-girard/flynn/controller/types"
	"github.com/randy-girard/flynn/pkg/postgres"
	"github.com/randy-girard/flynn/pkg/random"
)

// userRace has a user, and an app of an organization that can be given to it.
type userRace struct {
	*testing.T
	db      *postgres.DB
	tenancy *TenancyRepo
	apps    *AppRepo
	user    string
	app     string
}

// waitBlocked waits until a statement in the test database waits for a lock.
func (r *userRace) waitBlocked(what string) {
	r.Helper()
	for i := 0; i < 500; i++ {
		var n int
		if err := r.db.QueryRow(`SELECT count(*) FROM pg_stat_activity WHERE datname = current_database() AND wait_event_type = 'Lock'`).Scan(&n); err != nil {
			r.Fatal(err)
		}
		if n > 0 {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	r.Fatalf("%s does not wait for the lock", what)
}

// holding runs do in the background until it waits for the lock that sql takes,
// then runs meanwhile, and lets do go on.
func (r *userRace) holding(what, sql string, args []interface{}, do func() error, meanwhile func()) error {
	r.Helper()
	tx, err := r.db.Begin()
	if err != nil {
		r.Fatal(err)
	}
	defer tx.Rollback()
	if err := tx.Exec(sql, args...); err != nil {
		r.Fatal(err)
	}
	done := make(chan error, 1)
	go func() { done <- do() }()
	r.waitBlocked(what)
	meanwhile()
	if err := tx.Rollback(); err != nil {
		r.Fatal(err)
	}
	select {
	case err := <-done:
		return err
	case <-time.After(20 * time.Second):
		r.Fatalf("%s hangs", what)
	}
	return nil
}

// A user is not deleted while an app is being created for them or given to
// them, and nobody gets an app for a user whose delete has begun (CORE-51-F2).
// Before, both succeeded and the app belonged to nobody.
func TestNoAppIsLeftToADeletedUser(t *testing.T) {
	db := smallPoolDB(t, "controllertest_delete_user_race")
	// Giving an app to an account stops at an advisory lock when the app is
	// written, before the commit.
	const appWritten = `SELECT pg_advisory_xact_lock(5102)`
	for _, q := range []string{
		`CREATE FUNCTION app_written() RETURNS trigger AS $$ BEGIN PERFORM pg_advisory_xact_lock(5102); RETURN NEW; END $$ LANGUAGE plpgsql`,
		`CREATE TRIGGER app_written AFTER INSERT OR UPDATE OF owner_account ON apps FOR EACH ROW EXECUTE PROCEDURE app_written()`,
	} {
		if err := db.Exec(q); err != nil {
			t.Fatal(err)
		}
	}
	setup := func(t *testing.T) *userRace {
		r := &userRace{T: t, db: db, tenancy: NewTenancyRepo(db), apps: NewAppRepo(db, "", NewRouteRepo(db)), user: random.UUID(), app: random.UUID()}
		if err := r.tenancy.CreateUser(&ct.User{ID: r.user, Handle: "race-" + r.user[:8], Email: r.user[:8] + "@flynn.test"}); err != nil {
			t.Fatal(err)
		}
		if err := db.Exec(`INSERT INTO apps (app_id, name, owner_account) VALUES ($1::uuid, $2, 'org:race')`, r.app, "race-"+r.app[:8]); err != nil {
			t.Fatal(err)
		}
		return r
	}
	for name, give := range map[string]func(r *userRace) error{
		"create": func(r *userRace) error {
			return r.apps.AddNamed(&ct.App{Name: "race-new-" + r.user[:8], OwnerAccount: "user:" + r.user}, true, nil)
		},
		"transfer": func(r *userRace) error {
			return r.tenancy.TransferApp(r.app, "user:"+r.user)
		},
	} {
		check := func(r *userRace, giveErr, deleteErr error, wantGiven bool) {
			r.Helper()
			var orphans, users int
			if err := r.db.QueryRow(`SELECT count(*) FROM apps WHERE owner_account = $1 AND NOT EXISTS (SELECT 1 FROM users WHERE id = $2::uuid)`, "user:"+r.user, r.user).Scan(&orphans); err != nil {
				r.Fatal(err)
			}
			if err := r.db.QueryRow(`SELECT count(*) FROM users WHERE id = $1::uuid`, r.user).Scan(&users); err != nil {
				r.Fatal(err)
			}
			got := fmt.Sprintf("app given: %v, user deleted: %v, orphans: %d, users: %d", giveErr == nil, deleteErr == nil, orphans, users)
			want := "app given: true, user deleted: false, orphans: 0, users: 1"
			if !wantGiven {
				want = "app given: false, user deleted: true, orphans: 0, users: 0"
			}
			if got != want {
				r.Fatalf("%s; want %s (give: %v, delete: %v)", got, want, giveErr, deleteErr)
			}
		}
		t.Run(name+" first", func(t *testing.T) {
			r := setup(t)
			deleted := make(chan error, 1)
			err := r.holding(name, appWritten, nil, func() error { return give(r) }, func() {
				go func() { deleted <- r.tenancy.DeleteUser(r.user) }()
				time.Sleep(300 * time.Millisecond)
			})
			deleteErr := <-deleted
			check(r, err, deleteErr, true)
			if !errors.Is(deleteErr, ErrUserOwnsApps) {
				t.Fatalf("delete: %v", deleteErr)
			}
		})
		t.Run(name+" second", func(t *testing.T) {
			r := setup(t)
			given := make(chan error, 1)
			// The handle is the last thing that a delete removes.
			err := r.holding("the delete", `SELECT 1 FROM handles WHERE account = $1 FOR UPDATE`, []interface{}{"user:" + r.user},
				func() error { return r.tenancy.DeleteUser(r.user) }, func() {
					go func() { given <- give(r) }()
					time.Sleep(300 * time.Millisecond)
				})
			giveErr := <-given
			check(r, giveErr, err, false)
			var invalid ct.ValidationError
			if !errors.As(giveErr, &invalid) || invalid.Field != "owner_account" {
				t.Fatalf("%s: %v", name, giveErr)
			}
		})
	}
}

// The owner of a new app does not have to have a users row: the cluster key
// names accounts of the dashboard's single sign-on, and any other. A transfer,
// and a new app for a user that was there, need the row when the owner is a
// UUID. An id may be written in upper case.
func TestAppOwnersWithoutAUserRow(t *testing.T) {
	db := smallPoolDB(t, "controllertest_owner_without_row")
	tenancy, apps := NewTenancyRepo(db), NewAppRepo(db, "", NewRouteRepo(db))
	app := &ct.App{Name: "no-row", OwnerAccount: "org:x"}
	if err := apps.Add(app); err != nil {
		t.Fatal(err)
	}
	for i, owner := range []string{"", "org:y", "user:" + random.UUID(), "user:pXw3kq0Hn8vG1mZt7uYb5cRd2eFa9sLj4oIiQhTgNfM", "user:"} {
		if err := apps.Add(&ct.App{Name: fmt.Sprintf("no-row-%d", i), OwnerAccount: owner}); err != nil {
			t.Errorf("create for %q: %v", owner, err)
		}
	}
	for i, owner := range []string{"", "org:y", "user:pXw3kq0Hn8vG1mZt7uYb5cRd2eFa9sLj4oIiQhTgNfM", "user:"} {
		if err := apps.AddNamed(&ct.App{Name: fmt.Sprintf("no-uuid-%d", i), OwnerAccount: owner}, true, nil); err != nil {
			t.Errorf("create for the user %q: %v", owner, err)
		}
		if err := tenancy.TransferApp(app.ID, owner); err != nil {
			t.Errorf("transfer to %q: %v", owner, err)
		}
	}
	gone := random.UUID()
	for _, owner := range []string{"user:" + gone, "user:" + strings.ToUpper(gone)} {
		for what, err := range map[string]error{
			"create":   apps.AddNamed(&ct.App{Name: "no-user", OwnerAccount: owner}, true, nil),
			"transfer": tenancy.TransferApp(app.ID, owner),
		} {
			if invalid, ok := err.(ct.ValidationError); !ok || invalid.Field != "owner_account" {
				t.Errorf("%s for %s: %v", what, owner, err)
			}
		}
	}
	err := apps.Add(&ct.App{Name: "no-creator", OwnerAccount: "org:x", CreatedBy: gone})
	if invalid, ok := err.(ct.ValidationError); !ok || invalid.Field != "created_by" {
		t.Errorf("create by a user that is gone: %v", err)
	}

	user := &ct.User{ID: "abcdef00-1111-4222-8333-444455556666", Handle: "upper", Email: "upper@flynn.test"}
	if err := tenancy.CreateUser(user); err != nil {
		t.Fatal(err)
	}
	if err := tenancy.TransferApp(app.ID, "user:"+user.ID); err != nil {
		t.Fatal(err)
	}
	if err := tenancy.DeleteUser(strings.ToUpper(user.ID)); !errors.Is(err, ErrUserOwnsApps) {
		t.Fatalf("delete of an owner: %v", err)
	}
	if err := tenancy.TransferApp(app.ID, "org:x"); err != nil {
		t.Fatal(err)
	}
	if err := tenancy.DeleteUser(strings.ToUpper(user.ID)); err != nil {
		t.Fatal(err)
	}
	if err := tenancy.DeleteUser(user.ID); err != ErrNotFound {
		t.Fatalf("second delete: %v", err)
	}
	var handles int
	if err := db.QueryRow(`SELECT count(*) FROM handles WHERE handle = 'upper'`).Scan(&handles); err != nil || handles != 0 {
		t.Fatalf("handles left: %d %v", handles, err)
	}
}
