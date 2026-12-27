package resource

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"

	"github.com/randy-girard/flynn/pkg/appliancehttp"
	hh "github.com/randy-girard/flynn/pkg/httphelper"
	"github.com/randy-girard/flynn/pkg/resname"
)

type Resource struct {
	ID  string            `json:"id"`
	Env map[string]string `json:"env"`
}

func Provision(uri string, config []byte) (*Resource, error) {
	req, err := http.NewRequest(http.MethodPost, uri, bytes.NewReader(config))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	appliancehttp.SetAuth(req, appliancehttp.Key())
	res, err := hh.ProvisionClient.Do(req)
	if err != nil {
		return nil, err
	}
	defer res.Body.Close()
	body, err := io.ReadAll(io.LimitReader(res.Body, 1<<20))
	if err != nil {
		return nil, err
	}
	if res.StatusCode != 200 {
		return nil, provisionStatusError(res.StatusCode, body)
	}

	resource := &Resource{}
	if err := json.Unmarshal(body, resource); err != nil {
		return nil, err
	}
	return resource, nil
}

func provisionStatusError(status int, body []byte) error {
	var jsonErr hh.JSONError
	if json.Unmarshal(body, &jsonErr) == nil && jsonErr.Code != "" {
		return jsonErr
	}
	msg := strings.TrimSpace(string(body))
	if msg == "" {
		msg = http.StatusText(status)
	}
	if len(msg) > 200 {
		msg = msg[:200]
	}
	code := hh.UnknownErrorCode
	switch status {
	case http.StatusBadRequest:
		code = hh.ValidationErrorCode
	case http.StatusNotFound:
		code = hh.ObjectNotFoundErrorCode
	case http.StatusForbidden:
		code = hh.ForbiddenErrorCode
	case http.StatusConflict:
		code = hh.ConflictErrorCode
	case http.StatusServiceUnavailable:
		code = hh.ServiceUnavailableErrorCode
	}
	return hh.JSONError{
		Code:    code,
		Message: fmt.Sprintf("resource: unexpected status code %d: %s", status, msg),
	}
}

func Deprovision(uri, id string) error {
	path := fmt.Sprintf("%s?id=%s", uri, url.QueryEscape(id))
	req, err := http.NewRequest("DELETE", path, nil)
	if err != nil {
		return err
	}
	appliancehttp.SetAuth(req, appliancehttp.Key())
	// The provider answers when the resource is out of use, which can take
	// longer than RetryClient waits (NEW-144).
	res, err := hh.ProvisionClient.Do(req)
	if err != nil {
		return err
	}
	defer res.Body.Close()
	body, err := io.ReadAll(io.LimitReader(res.Body, 1<<20))
	if err != nil {
		return err
	}
	if res.StatusCode != 200 {
		return provisionStatusError(res.StatusCode, body)
	}
	return nil
}

// DeprovisionIDs is ExternalID first, then the isolated app name from env
// (FLYNN_POSTGRES, FLYNN_MYSQL, …). After a plugin API restart the in-memory
// store is empty and Get(uuid) fails; Get(pg-orchid-xkhthp) hydrates from the
// live Flynn app. engines are those of the plugin that serves the resource.
func DeprovisionIDs(externalID string, env map[string]string, engines ...resname.Engine) []string {
	seen := map[string]bool{}
	var ids []string
	add := func(s string) {
		s = strings.TrimSpace(s)
		if s == "" || seen[s] {
			return
		}
		seen[s] = true
		ids = append(ids, s)
	}
	add(externalID)
	if name, _ := resname.Engines(engines).Identity(env); name != "" {
		add(name)
	}
	return ids
}

// DeprovisionAny DELETEs uri?id= for each id until one succeeds. A later id is
// tried only when the provider said the previous one was missing, not when
// followers still exist.
func DeprovisionAny(uri string, ids ...string) error {
	if len(ids) == 0 {
		return hh.JSONError{Code: hh.ValidationErrorCode, Message: "resource has no external id"}
	}
	var err error
	for i, id := range ids {
		err = Deprovision(uri, id)
		if err == nil {
			return nil
		}
		if i+1 < len(ids) && retryDeprovision(err) {
			continue
		}
		return err
	}
	return err
}

func retryDeprovision(err error) bool {
	// Without an answer the resource can still be there.
	var answer hh.JSONError
	if !errors.As(err, &answer) || answer.Code == hh.ConflictErrorCode || answer.Code == hh.ServiceUnavailableErrorCode {
		return false
	}
	msg := strings.ToLower(err.Error())
	if strings.Contains(msg, "follower") {
		return false
	}
	return answer.Code == hh.ObjectNotFoundErrorCode || strings.Contains(msg, "not found")
}
