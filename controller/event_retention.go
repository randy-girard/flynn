package main

import (
	"fmt"
	"net/http"

	"github.com/randy-girard/flynn/controller/data"
	ct "github.com/randy-girard/flynn/controller/types"
	"github.com/randy-girard/flynn/pkg/httphelper"
	"golang.org/x/net/context"
)

func (c *controllerAPI) GetEventRetention(_ context.Context, w http.ResponseWriter, _ *http.Request) {
	days, err := c.tenancy.GetEventRetention()
	if err != nil {
		respondWithError(w, err)
		return
	}
	httphelper.JSON(w, http.StatusOK, ct.EventRetention{Days: days})
}

func (c *controllerAPI) PutEventRetention(ctx context.Context, w http.ResponseWriter, req *http.Request) {
	// 0 keeps all, so a body without days must not be one with 0.
	var body struct {
		Days *int `json:"days"`
	}
	if err := httphelper.DecodeJSON(req, &body); err != nil {
		respondWithError(w, err)
		return
	}
	if body.Days == nil || *body.Days < 0 || *body.Days > ct.MaxEventRetentionDays {
		respondWithError(w, ct.ValidationError{Field: "days", Message: fmt.Sprintf("must be a number from 0 (keep all) to %d", ct.MaxEventRetentionDays)})
		return
	}
	if c.tenancy == nil {
		respondWithError(w, data.ErrNotFound)
		return
	}
	if err := c.tenancy.SetEventRetention(*body.Days); err != nil {
		respondWithError(w, err)
		return
	}
	_ = c.tenancy.Audit(c.actor(ctx), "events.retention", "", "", body)
	c.GetEventRetention(ctx, w, req)
}
