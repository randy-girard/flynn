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
// answer has a master key or a data key: a key is named by its id, and the controller reads
// it from its file. Only BackupKey answers with a key, for one new file.

// GetSecrets answers at once. With count=true it reads every value, which can take minutes. With
// check=true it opens the values that Flynn needs for what runs now, and lists the damaged ones.
func (c *controllerAPI) GetSecrets(ctx context.Context, w http.ResponseWriter, req *http.Request) {
	repo := data.NewSecretsRepo(c.config.db)
	if req.FormValue("check") == "true" {
		status, err := repo.Status()
		if err == nil {
			status.Unreadable, err = repo.Unreadable()
		}
		if err != nil {
			respondWithError(w, secretsErr(err))
			return
		}
		httphelper.JSON(w, 200, status)
		return
	}
	if req.FormValue("count") != "true" {
		c.respondWithSecrets(w, nil)
		return
	}
	status, err := repo.Count()
	if err != nil {
		respondWithError(w, secretsErr(err))
		return
	}
	httphelper.JSON(w, 200, status)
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

// SecretsBackupKey gives the key for a new cluster backup to who makes one. That is no more than the
// backup: who may make it can read every secret.
func (c *controllerAPI) SecretsBackupKey(ctx context.Context, w http.ResponseWriter, req *http.Request) {
	key, err := data.NewSecretsRepo(c.config.db).BackupKey()
	if err != nil {
		respondWithError(w, secretsErr(err))
		return
	}
	httphelper.JSON(w, 200, key)
}

// secretsErr says which key is missing. It has no secret.
func secretsErr(err error) error {
	var secret *data.SecretError
	if errors.As(err, &secret) {
		return httphelper.PreconditionFailedErr(secret.Error())
	}
	return err
}

// respondWithSecrets answers with the state after the request.
func (c *controllerAPI) respondWithSecrets(w http.ResponseWriter, err error) {
	var status *ct.SecretsStatus
	if err == nil {
		status, err = data.NewSecretsRepo(c.config.db).Status()
	}
	if err != nil {
		respondWithError(w, secretsErr(err))
		return
	}
	httphelper.JSON(w, 200, status)
}
