package plugincaller

import (
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/randy-girard/flynn/controller/authz"
)

const command = `{"args":["delete","shop"]}`

func onceRequest(t *testing.T, value, body string) *http.Request {
	t.Helper()
	r := httptest.NewRequest(http.MethodPost, "/cli", strings.NewReader(body))
	SetHeader(r.Header, value)
	return r
}

func signOnce(t *testing.T, c Caller, at time.Time) string {
	t.Helper()
	v, err := SignOnce(testKey, c, http.MethodPost, "/cli", []byte(command), at)
	if err != nil {
		t.Fatal(err)
	}
	return v
}

// NEW-92: who gets a signed command cannot send it a second time, and cannot
// send another command with it.
func TestOnce(t *testing.T) {
	in := Caller{UserID: "u1", Account: "user:u1", AppGrants: []AppGrant{
		{AppID: "a", Permissions: []string{"app:read"}},
		{AppID: "b", Permissions: []string{"app:admin"}},
		{AppID: "c", Permissions: []string{"app:read"}},
	}}
	nonces := &Nonces{}
	v := signOnce(t, in, time.Now())

	for name, body := range map[string]string{"another command": `{"args":["delete","other"]}`, "no body": "", "more": command + " "} {
		if c, err := FromRequestOnce(onceRequest(t, v, body), testKey, 1<<10, nonces.Use); !errors.Is(err, ErrInvalid) {
			t.Errorf("%s: %+v %v", name, c, err)
		}
	}
	// None of those used it up: only a request that verifies does.
	r := onceRequest(t, v, command)
	got, err := FromRequestOnce(r, testKey, 1<<10, nonces.Use)
	if err != nil {
		t.Fatal(err)
	}
	if got.Admin || got.UserID != "u1" || got.Account != "user:u1" || len(got.AppGrants) != 3 ||
		!got.Can("a", "app:read") || got.Can("a", "app:deploy") || !got.Can("b", "app:deploy") || !got.Can("c", "app:read") || got.Can("c", "app:deploy") {
		t.Errorf("caller %+v", got)
	}
	if raw, err := io.ReadAll(r.Body); err != nil || string(raw) != command {
		t.Errorf("body after the check: %q %v", raw, err)
	}
	if c, err := FromRequestOnce(onceRequest(t, v, command), testKey, 1<<10, nonces.Use); !errors.Is(err, ErrReplayed) {
		t.Errorf("second time: %+v %v", c, err)
	}
	if _, err := FromRequestOnce(onceRequest(t, signOnce(t, in, time.Now()), command), testKey, 1<<10, nonces.Use); err != nil {
		t.Errorf("the same command, signed again: %v", err)
	}
}

func TestOnceRefuses(t *testing.T) {
	fresh := func(string, time.Time) (bool, error) { return true, nil }
	plain := mustSign(t, testKey, Caller{Admin: true}, http.MethodPost, "/cli", time.Now())
	var tooBig *http.MaxBytesError
	for _, tc := range []struct {
		name, value string
		max         int64
		use         UseNonce
		want        func(error) bool
	}{
		{"a value without body and nonce", plain, 1 << 10, fresh, func(err error) bool { return errors.Is(err, ErrInvalid) }},
		{"no value", "", 1 << 10, fresh, func(err error) bool { return errors.Is(err, ErrNoCaller) }},
		{"an old value", signOnce(t, Caller{Admin: true}, time.Now().Add(-TTL-clockLeeway-time.Second)), 1 << 10, fresh, func(err error) bool { return errors.Is(err, ErrInvalid) }},
		{"a big body", signOnce(t, Caller{Admin: true}, time.Now()), 5, fresh, func(err error) bool { return errors.As(err, &tooBig) }},
		{"nonces cannot be read", signOnce(t, Caller{Admin: true}, time.Now()), 1 << 10, func(string, time.Time) (bool, error) { return true, io.ErrClosedPipe }, func(err error) bool { return errors.Is(err, io.ErrClosedPipe) }},
		{"no place for nonces", signOnce(t, Caller{Admin: true}, time.Now()), 1 << 10, nil, func(err error) bool { return err != nil }},
	} {
		if c, err := FromRequestOnce(onceRequest(t, tc.value, command), testKey, tc.max, tc.use); c != nil || !tc.want(err) {
			t.Errorf("%s: %+v %v", tc.name, c, err)
		}
	}
	// A plugin that forgets to check them does not get a caller.
	if c, err := FromRequest(onceRequest(t, signOnce(t, Caller{Admin: true}, time.Now()), command), testKey); !errors.Is(err, ErrInvalid) {
		t.Errorf("FromRequest: %+v %v", c, err)
	}
}

// The clocks may differ, so a value is good a little longer than its time. It
// must not be good twice in those seconds.
func TestOnceInTheLeeway(t *testing.T) {
	v := signOnce(t, Caller{UserID: "u1"}, time.Now().Add(-TTL-clockLeeway/2))
	nonces := &Nonces{}
	for i, want := range []error{nil, ErrReplayed} {
		if _, err := FromRequestOnce(onceRequest(t, v, command), testKey, 1<<10, nonces.Use); !errors.Is(err, want) {
			t.Errorf("use %d: %v, want %v", i+1, err, want)
		}
	}
}

func TestNonces(t *testing.T) {
	n := &Nonces{}
	now := time.Now()
	for _, tc := range []struct {
		nonce string
		until time.Time
		want  bool
	}{
		{"a", now.Add(time.Minute), true}, {"a", now.Add(time.Minute), false}, {"b", now.Add(time.Minute), true},
		{"past", now.Add(-time.Minute), true}, {"c", now.Add(time.Minute), true}, {"b", now.Add(time.Minute), false},
	} {
		if got, err := n.Use(tc.nonce, tc.until); err != nil || got != tc.want {
			t.Errorf("%s: %v %v, want %v", tc.nonce, got, err, tc.want)
		}
	}
	if !reflect.DeepEqual(len(n.seen), 3) {
		t.Errorf("a nonce whose time is over is kept: %v", n.seen)
	}
}

// Someone with some thousand apps can still run a command: the header names
// each permission set once.
func TestOnceWithManyApps(t *testing.T) {
	all := authz.ExpandedAppPermissions([]string{authz.PermAppAdmin})
	grants := func(n int) (out []AppGrant) {
		for i := 0; i < n; i++ {
			out = append(out, AppGrant{AppID: fmt.Sprintf("%08d-2222-3333-4444-555555555555", i), Permissions: all})
		}
		return out
	}
	in := Caller{UserID: "u1", AppGrants: grants(4000)}
	got, err := FromRequestOnce(onceRequest(t, signOnce(t, in, time.Now()), command), testKey, 1<<10, (&Nonces{}).Use)
	if err != nil {
		t.Fatal(err)
	}
	if len(got.AppGrants) != 4000 || !got.Can(in.AppGrants[3999].AppID, authz.PermAppAdmin) {
		t.Errorf("%d grants", len(got.AppGrants))
	}
	in.AppGrants = grants(20000)
	if _, err := SignOnce(testKey, in, http.MethodPost, "/cli", []byte(command), time.Now()); !errors.Is(err, ErrTooLarge) {
		t.Errorf("too many apps: %v", err)
	}
}
