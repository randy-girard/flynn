package main

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"

	controller "github.com/randy-girard/flynn/controller/client"
	ct "github.com/randy-girard/flynn/controller/types"
)

// The owner of an app is no cluster admin, and may neither list the users nor create one. The
// controller finds the collaborator by the email.
func TestTheOwnerOfAnAppSharesIt(t *testing.T) {
	for name, tc := range map[string]struct {
		argv      []string
		admin     bool
		noApp     bool
		created   bool
		want, err string
	}{
		"an owner adds a user":               {argv: []string{"collaborator:add", "--role=manage", "Bea@example.com"}, want: "bea@example.com manage"},
		"an owner adds nobody":               {argv: []string{"collaborator:add", "new@example.com"}, err: "no user new@example.com exists"},
		"an admin adds somebody new":         {argv: []string{"collaborator:add", "--password=pw", "new@example.com"}, admin: true, created: true, want: "new@example.com view"},
		"an admin adds a user":               {argv: []string{"collaborator:add", "bea@example.com"}, admin: true, want: "bea@example.com view"},
		"an admin misspells the app":         {argv: []string{"collaborator:add", "new@example.com"}, admin: true, noApp: true, err: "not found"},
		"an owner removes a collaborator":    {argv: []string{"collaborator:remove", "Ann@example.com"}, want: "removed u-ann"},
		"an owner removes one by the handle": {argv: []string{"collaborator:remove", "ann"}, want: "removed u-ann"},
		"an owner removes somebody else":     {argv: []string{"collaborator:remove", "bea@example.com"}, err: "bea@example.com is no collaborator"},
	} {
		t.Run(name, func(t *testing.T) {
			users, done, created := []string{"ann@example.com", "bea@example.com"}, "", false
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				answer := func(code int, v any) { w.WriteHeader(code); json.NewEncoder(w).Encode(v) }
				switch path := r.Method + " " + r.URL.Path; {
				case strings.HasSuffix(r.URL.Path, "/users") && !tc.admin:
					answer(403, map[string]string{"code": "forbidden", "message": "no"})
				case path == "POST /users":
					var u ct.UserCreate
					json.NewDecoder(r.Body).Decode(&u)
					users, created = append(users, u.Email), true
					answer(200, ct.User{ID: "u-new", Email: u.Email})
				case tc.noApp:
					w.WriteHeader(404)
				case path == "GET /apps/shop/collaborators":
					answer(200, []ct.Collaborator{{UserID: "u-ann", Email: "ann@example.com", Handle: "ann", Role: "view"}})
				case path == "POST /apps/shop/collaborators":
					var c ct.CollaboratorCreate
					json.NewDecoder(r.Body).Decode(&c)
					if !slices.Contains(users, c.Email) {
						w.WriteHeader(404)
						return
					}
					done = c.Email + " " + c.Role
					answer(200, ct.Collaborator{Email: c.Email})
				case strings.HasPrefix(path, "DELETE /apps/shop/collaborators/"):
					done = "removed " + strings.TrimPrefix(path, "DELETE /apps/shop/collaborators/")
				default:
					t.Errorf("unexpected %s", path)
					w.WriteHeader(500)
				}
			}))
			defer srv.Close()
			client, err := controller.NewClient(srv.URL, "key")
			if err != nil {
				t.Fatal(err)
			}
			old := flagApp
			flagApp = "shop"
			defer func() { flagApp = old }()
			run := runCollabAdd
			if tc.argv[0] == "collaborator:remove" {
				run = runCollabRemove
			}
			err = run(parseCLI(t, tc.argv), client)
			if tc.err == "" && err != nil || tc.err != "" && (err == nil || !strings.Contains(err.Error(), tc.err)) {
				t.Errorf("err is %v, not %q", err, tc.err)
			}
			if done != tc.want || created != tc.created {
				t.Errorf("done %q, not %q; a user was created: %v", done, tc.want, created)
			}
		})
	}
}
