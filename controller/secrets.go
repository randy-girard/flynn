package main

import (
	"errors"
	"net/http"

	"github.com/randy-girard/flynn/controller/data"
	ct "github.com/randy-girard/flynn/controller/types"
	"github.com/randy-girard/flynn/pkg/httphelper"
	"golang.org/x/net/context"
)

// The handlers of /secrets (CORE-69) are for the cluster administrator. No request and no
// answer has a key: a key is named by its id, and the controller reads it from its file.

func (c *controllerAPI) GetSecrets(ctx context.Context, w http.ResponseWriter, req *http.Request) {
	c.respondWithSecrets(w, nil)
}

func (c *controllerAPI) EnableSecrets(ctx context.Context, w http.ResponseWriter, req *http.Request) {
	var in ct.SecretsKeyRequest
	if err := httphelper.DecodeJSON(req, &in); err != nil {
		respondWithError(w, err)
		return
	}
	c.respondWithSecrets(w, data.NewSecretsRepo(c.config.db).Enable(in.MasterKeyID))
}

func (c *controllerAPI) DisableSecrets(ctx context.Context, w http.ResponseWriter, req *http.Request) {
	c.respondWithSecrets(w, data.NewSecretsRepo(c.config.db).Disable())
}

func (c *controllerAPI) RotateSecrets(ctx context.Context, w http.ResponseWriter, req *http.Request) {
	var in ct.SecretsKeyRequest
	if err := httphelper.DecodeJSON(req, &in); err != nil {
		respondWithError(w, err)
		return
	}
	c.respondWithSecrets(w, data.NewSecretsRepo(c.config.db).Rotate(in.MasterKeyID, in.Data))
}

func (c *controllerAPI) SecretsKeySaved(ctx context.Context, w http.ResponseWriter, req *http.Request) {
	var in ct.SecretsKeyRequest
	if err := httphelper.DecodeJSON(req, &in); err != nil {
		respondWithError(w, err)
		return
	}
	c.respondWithSecrets(w, data.NewSecretsRepo(c.config.db).KeySaved(in.MasterKeyID))
}

// respondWithSecrets answers with the state after the request.
func (c *controllerAPI) respondWithSecrets(w http.ResponseWriter, err error) {
	var status *ct.SecretsStatus
	if err == nil {
		status, err = data.NewSecretsRepo(c.config.db).Status()
	}
	var secret *data.SecretError
	if errors.As(err, &secret) {
		// It says which key is missing, and has no secret.
		err = httphelper.PreconditionFailedErr(secret.Error())
	}
	if err != nil {
		respondWithError(w, err)
		return
	}
	httphelper.JSON(w, 200, status)
}
