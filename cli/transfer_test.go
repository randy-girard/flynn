package main

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"

	controller "github.com/randy-girard/flynn/controller/client"
	ct "github.com/randy-girard/flynn/controller/types"
)

// NEW-248: apps that use the same service name go to another account in one request.
func TestAppsTransferWithOthers(t *testing.T) {
	for name, tc := range map[string]struct {
		argv    []string
		with    []string
		ignores bool // a controller from before NEW-248
		want    string
	}{
		"one":              {argv: []string{"shop", "org:b"}},
		"three":            {argv: []string{"shop", "org:b", "--with", "shop-web", "--with=shop-db"}, with: []string{"shop-web", "shop-db"}},
		"an older cluster": {argv: []string{"shop", "org:b", "--with=shop-web"}, with: []string{"shop-web"}, ignores: true, want: "shop-web was not transferred"},
	} {
		t.Run(name, func(t *testing.T) {
			owner := map[string]string{"shop": "user:a", "shop-web": "user:a", "shop-db": "user:a"}
			var got ct.TransferRequest
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				app := strings.Split(r.URL.Path, "/")[2]
				if r.Method == http.MethodPost && r.URL.Path == "/apps/shop/transfer" {
					if err := json.NewDecoder(r.Body).Decode(&got); err != nil {
						t.Error(err)
					}
					owner["shop"] = got.OwnerAccount
					for _, other := range got.With {
						if !tc.ignores {
							owner[other] = got.OwnerAccount
						}
					}
				}
				w.Header().Set("Content-Type", "application/json")
				json.NewEncoder(w).Encode(ct.App{ID: app, Name: app, OwnerAccount: owner[app]})
			}))
			defer srv.Close()
			client, err := controller.NewClient(srv.URL, "key")
			if err != nil {
				t.Fatal(err)
			}
			err = runAppsTransfer(parseCLI(t, append([]string{"apps:transfer"}, tc.argv...)), client)
			if tc.want == "" && err != nil || tc.want != "" && (err == nil || !strings.Contains(err.Error(), tc.want)) {
				t.Fatalf("err %v", err)
			}
			if got.OwnerAccount != "org:b" || !reflect.DeepEqual(got.With, tc.with) {
				t.Errorf("sent %+v", got)
			}
		})
	}
}
