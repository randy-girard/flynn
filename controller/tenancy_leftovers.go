package main

import (
	"net/http"

	"github.com/randy-girard/flynn/pkg/httphelper"
	"golang.org/x/net/context"
)

// ListTenancyLeftovers is GET /cluster/tenancy-leftovers: what crosses the border between
// two accounts, although a current controller refuses it (ct.TenancyLeftover).
// flynn-host tenancy:check prints it.
func (c *controllerAPI) ListTenancyLeftovers(_ context.Context, w http.ResponseWriter, _ *http.Request) {
	rows, err := c.tenancy.ListLeftovers()
	if err != nil {
		respondWithError(w, err)
		return
	}
	httphelper.JSON(w, http.StatusOK, rows)
}
