package main

import (
	"net/http"
	"net/http/httptest"
	"strings"

	. "github.com/flynn/go-check"
	"github.com/jackc/pgx"
	"github.com/julienschmidt/httprouter"
	"github.com/randy-girard/flynn/controller/data"
	ct "github.com/randy-girard/flynn/controller/types"
	"github.com/randy-girard/flynn/pkg/ctxhelper"
	"github.com/randy-girard/flynn/pkg/postgres"
	"golang.org/x/net/context"
)

// EDGE-133: apps:export goes on without a warning when the list of plugin add-ons is
// empty. A lookup that failed must not look like an app without add-ons, nor like a
// plugin that is not installed.
func (s *S) TestAFailedLookupIsNoEmptyPluginAddonList(c *C) {
	pool, err := pgx.NewConnPool(pgx.ConnPoolConfig{ConnConfig: s.dbConfig(c)})
	c.Assert(err, IsNil)
	db := postgres.New(pool, nil)
	broken := &controllerAPI{appRepo: data.NewAppRepo(db, "", data.NewRouteRepo(db))}
	pool.Close()

	ctx := context.WithValue(context.Background(), "app", &ct.App{ID: "edge133", Name: "edge133"})
	ctx = ctxhelper.NewContextParams(ctx, httprouter.Params{{Key: "addon_type", Value: "scheduler"}})
	for method, handler := range map[string]func(context.Context, http.ResponseWriter, *http.Request){
		http.MethodGet: broken.GetPluginAddons,
		http.MethodPut: broken.PutPluginAddon,
	} {
		w := httptest.NewRecorder()
		handler(ctx, w, httptest.NewRequest(method, "/", nil))
		c.Assert(w.Code, Equals, http.StatusInternalServerError, Commentf("%s: %s", method, w.Body))
		c.Assert(strings.Contains(w.Body.String(), "not installed"), Equals, false, Commentf("%s: %s", method, w.Body))
	}
}
