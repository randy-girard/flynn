package main

import (
	"net/http"
	"reflect"

	"github.com/randy-girard/flynn/controller/authz"
	"github.com/randy-girard/flynn/controller/schema"
	ct "github.com/randy-girard/flynn/controller/types"
	"github.com/randy-girard/flynn/pkg/ctxhelper"
	"github.com/randy-girard/flynn/pkg/httphelper"
	"golang.org/x/net/context"
)

type Repository interface {
	Add(thing interface{}) error
	Get(id string) (interface{}, error)
	List() (interface{}, error)
}

type Remover interface {
	Remove(string) error
}

// crudAuthz is the requirement of each route crud registers. Remove is
// needed only when the repository is a Remover.
type crudAuthz struct {
	Create, Get, List, Remove authz.Requirement
}

func crud(r *routeTable, resource string, example interface{}, repo Repository, req crudAuthz) {
	crudRegister(r, resource, example, repo, true, req)
}

func crudNoCreate(r *routeTable, resource string, example interface{}, repo Repository, req crudAuthz) {
	crudRegister(r, resource, example, repo, false, req)
}

func crudRegister(r *routeTable, resource string, example interface{}, repo Repository, create bool, req crudAuthz) {
	resourceType := reflect.TypeOf(example)
	prefix := "/" + resource

	if create {
		r.POST(prefix, req.Create, httphelper.WrapHandler(func(ctx context.Context, rw http.ResponseWriter, req *http.Request) {
			thing := reflect.New(resourceType).Interface()
			if err := httphelper.DecodeJSON(req, thing); err != nil {
				respondWithError(rw, err)
				return
			}

			if err := schema.Validate(thing); err != nil {
				respondWithError(rw, err)
				return
			}

			add := repo.Add
			if resource == "apps" {
				if app, ok := thing.(*ct.App); ok {
					stripSystemAppMetaUnlessAdmin(ctx, app.Meta)
					if api := apiFromContext(ctx); api != nil {
						ownerIsUser, err := api.prepareNewApp(ctx, app)
						if err != nil {
							respondWithError(rw, err)
							return
						}
						add = func(interface{}) error {
							return api.orUserDeleted(ctx, api.appRepo.AddNamed(app, ownerIsUser, databaseNames(ctx)))
						}
					}
				}
			}

			if a, ok := thing.(*ct.Artifact); ok && resource == "artifacts" {
				if msg := buildArtifactURLError(authz.TokenFromContext(ctx), a); msg != "" {
					httphelper.Forbidden(rw, msg)
					return
				}
			}

			if err := add(thing); err != nil {
				respondWithError(rw, err)
				return
			}
			httphelper.JSON(rw, 200, thing)
		}))
	}

	lookup := func(ctx context.Context) (interface{}, error) {
		params, _ := ctxhelper.ParamsFromContext(ctx)
		return repo.Get(params.ByName(resource + "_id"))
	}

	singletonPath := prefix + "/:" + resource + "_id"
	r.GET(singletonPath, req.Get, httphelper.WrapHandler(func(ctx context.Context, rw http.ResponseWriter, req *http.Request) {
		if resource == "artifacts" {
			tok := authz.TokenFromContext(ctx)
			params, _ := ctxhelper.ParamsFromContext(ctx)
			if ok, err := apiFromContext(ctx).mayReadImage(tok, params.ByName("artifacts_id")); err != nil {
				respondWithError(rw, err)
				return
			} else if !ok {
				logTokenRejected(tok, req.Method, req.URL.Path, "image")
				httphelper.Forbidden(rw, routeForbidden)
				return
			}
		}
		thing, err := lookup(ctx)
		if err != nil {
			respondWithError(rw, err)
			return
		}
		if resource == "apps" {
			if app, ok := thing.(*ct.App); ok {
				if api := apiFromContext(ctx); api != nil {
					api.annotateAppBuilding(app)
				}
			}
		}
		httphelper.JSON(rw, 200, thing)
	}))

	r.GET(prefix, req.List, httphelper.WrapHandler(func(ctx context.Context, rw http.ResponseWriter, req *http.Request) {
		if resource == "apps" {
			if api := apiFromContext(ctx); api != nil {
				page, err := parseListPage(req)
				if err != nil {
					respondWithError(rw, err)
					return
				}
				list, err := api.listVisibleApps(ctx, wantCatalogAll(req), page)
				if err != nil {
					respondWithError(rw, err)
					return
				}
				httphelper.JSON(rw, 200, list)
				return
			}
		}
		list, err := repo.List()
		if err != nil {
			respondWithError(rw, err)
			return
		}
		httphelper.JSON(rw, 200, list)
	}))

	if remover, ok := repo.(Remover); ok {
		r.DELETE(singletonPath, req.Remove, httphelper.WrapHandler(func(ctx context.Context, rw http.ResponseWriter, _ *http.Request) {
			_, err := lookup(ctx)
			if err != nil {
				respondWithError(rw, err)
				return
			}
			params, _ := ctxhelper.ParamsFromContext(ctx)
			if err = remover.Remove(params.ByName(resource + "_id")); err != nil {
				respondWithError(rw, err)
				return
			}
			rw.WriteHeader(200)
		}))
	}
}
