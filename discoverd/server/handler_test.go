package server_test

import (
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"reflect"
	"strings"
	"testing"

	discoverd "github.com/randy-girard/flynn/discoverd/client"
	"github.com/randy-girard/flynn/discoverd/server"
	"github.com/randy-girard/flynn/pkg/stream"
)

// Ensure the handler can register a service.
func TestHandler_PutService(t *testing.T) {
	h := NewHandler()

	// Mock the service creation.
	var called bool
	h.Store.AddServiceFn = func(service string, config *discoverd.ServiceConfig) error {
		called = true
		if service != "abc" {
			t.Fatalf("unexpected service: %s", service)
		} else if !reflect.DeepEqual(config, &discoverd.ServiceConfig{LeaderType: discoverd.LeaderTypeManual}) {
			t.Fatalf("unexpected config: %#v", config)
		}
		return nil
	}

	w := httptest.NewRecorder()
	h.ServeHTTP(w, MustNewHTTPRequest("PUT", "/services/abc", strings.NewReader(`{"leader_type":"manual"}`)))
	if w.Code != http.StatusOK {
		t.Fatalf("unexpected status code: %d", w.Code)
	} else if !called {
		t.Fatal("Store.AddService() not called")
	}
}

// Ensure the handler returns an error if the service already exists.
func TestHandler_PutService_ErrServiceExists(t *testing.T) {
	h := NewHandler()
	h.Store.AddServiceFn = func(service string, config *discoverd.ServiceConfig) error {
		return server.ServiceExistsError("abc")
	}

	w := httptest.NewRecorder()
	h.ServeHTTP(w, MustNewHTTPRequest("PUT", "/services/abc", strings.NewReader(`{"leader_type":"manual"}`)))
	if w.Code != http.StatusConflict {
		t.Fatalf("unexpected status code: %d", w.Code)
	} else if w.Body.String() != `{"code":"object_exists","message":"discoverd: service \"abc\" already exists","retry":false}` {
		t.Fatalf("unexpected body: %s", w.Body.String())
	}
}

// Ensure the handler returns an error if the service couldn't be created.
func TestHandler_PutService_ErrUnknown(t *testing.T) {
	h := NewHandler()
	h.Store.AddServiceFn = func(service string, config *discoverd.ServiceConfig) error {
		return errors.New("marker")
	}

	w := httptest.NewRecorder()
	h.ServeHTTP(w, MustNewHTTPRequest("PUT", "/services/abc", strings.NewReader(`{"leader_type":"manual"}`)))
	if w.Code != http.StatusInternalServerError {
		t.Fatalf("unexpected status code: %d", w.Code)
	} else if w.Body.String() != `{"code":"unknown_error","message":"Something went wrong","retry":false}` {
		t.Fatalf("unexpected body: %s", w.Body.String())
	}
}

// Ensure the handler returns an error if the service has an invalid name.
func TestHandler_PutService_ErrInvalidService(t *testing.T) {
	h := NewHandler()
	w := httptest.NewRecorder()
	h.ServeHTTP(w, MustNewHTTPRequest("PUT", "/services/XXX", strings.NewReader(`{"leader_type":"manual"}`)))
	if w.Code != http.StatusBadRequest {
		t.Fatalf("unexpected status code: %d", w.Code)
	} else if w.Body.String() != `{"code":"validation_error","message":"discoverd: service must be lowercase alphanumeric plus dash","retry":false}` {
		t.Fatalf("unexpected body: %s", w.Body.String())
	}
}

// Ensure the handler returns an error if the body is malformed.
func TestHandler_PutService_ErrInvalidJSON(t *testing.T) {
	h := NewHandler()
	w := httptest.NewRecorder()
	h.ServeHTTP(w, MustNewHTTPRequest("PUT", "/services/abc", strings.NewReader(`{"leader_type"`)))
	if w.Code != http.StatusInternalServerError {
		t.Fatalf("unexpected status code: %d", w.Code)
	} else if w.Body.String() != `{"code":"unknown_error","message":"Something went wrong","retry":false}` {
		t.Fatalf("unexpected body: %s", w.Body.String())
	}
}

// Ensure the handler redirects when the store is not the leader.
func TestHandler_PutService_ErrNotLeader(t *testing.T) {
	h := NewHandler()
	h.Store.LeaderFn = func() string { return "host1:1111" }
	h.Store.AddServiceFn = func(service string, config *discoverd.ServiceConfig) error { return server.ErrNotLeader }

	w := httptest.NewRecorder()
	h.ServeHTTP(w, MustNewHTTPRequest("PUT", "http://host0:1111/services/abc", strings.NewReader(`{"leader_type":"manual"}`)))
	if w.Code != http.StatusTemporaryRedirect {
		t.Fatalf("unexpected status code: %d", w.Code)
	} else if loc := w.Header().Get("Location"); loc != `http://host1:1111/services/abc` {
		t.Fatalf("unexpected Location header: %s", loc)
	}
}

// Ensure the handler can remove a service.
func TestHandler_DeleteService(t *testing.T) {
	h := NewHandler()

	// Mock the service deletion.
	var called bool
	h.Store.RemoveServiceFn = func(service string) error {
		called = true
		if service != "abc" {
			t.Fatalf("unexpected service: %s", service)
		}
		return nil
	}

	w := httptest.NewRecorder()
	h.ServeHTTP(w, MustNewHTTPRequest("DELETE", "/services/abc", strings.NewReader(`{"leader_type":"manual"}`)))
	if w.Code != http.StatusOK {
		t.Fatalf("unexpected status code: %d", w.Code)
	} else if !called {
		t.Fatal("Store.RemoveService() not called")
	}
}

// Ensure the handler returns an error if the service has an invalid name.
func TestHandler_DeleteService_ErrInvalidService(t *testing.T) {
	h := NewHandler()
	w := httptest.NewRecorder()
	h.ServeHTTP(w, MustNewHTTPRequest("DELETE", "/services/XXX", strings.NewReader(`{"leader_type":"manual"}`)))
	if w.Code != http.StatusBadRequest {
		t.Fatalf("unexpected status code: %d", w.Code)
	} else if w.Body.String() != `{"code":"validation_error","message":"discoverd: service must be lowercase alphanumeric plus dash","retry":false}` {
		t.Fatalf("unexpected body: %s", w.Body.String())
	}
}

// Ensure the handler returns an error if the service is not found.
func TestHandler_DeleteService_ErrNotFound(t *testing.T) {
	h := NewHandler()
	h.Store.RemoveServiceFn = func(service string) error {
		return server.NotFoundError{Service: "abc"}
	}

	w := httptest.NewRecorder()
	h.ServeHTTP(w, MustNewHTTPRequest("DELETE", "/services/abc", strings.NewReader(`{"leader_type":"manual"}`)))
	if w.Code != http.StatusNotFound {
		t.Fatalf("unexpected status code: %d", w.Code)
	} else if w.Body.String() != `{"code":"object_not_found","message":"discoverd: service \"abc\" not found","retry":false}` {
		t.Fatalf("unexpected body: %s", w.Body.String())
	}
}

// Ensure the handler returns an error if the service couldn't be removed.
func TestHandler_DeleteService_ErrUnknown(t *testing.T) {
	h := NewHandler()
	h.Store.RemoveServiceFn = func(service string) error {
		return errors.New("marker")
	}

	w := httptest.NewRecorder()
	h.ServeHTTP(w, MustNewHTTPRequest("DELETE", "/services/abc", strings.NewReader(`{"leader_type":"manual"}`)))
	if w.Code != http.StatusInternalServerError {
		t.Fatalf("unexpected status code: %d", w.Code)
	} else if w.Body.String() != `{"code":"unknown_error","message":"Something went wrong","retry":false}` {
		t.Fatalf("unexpected body: %s", w.Body.String())
	}
}

// Ensure the handler can stream events from a service.
func TestHandler_GetService_Stream(t *testing.T) {
	h := NewHandler()
	h.Store.SubscribeFn = func(service string, sendCurrent bool, kinds discoverd.EventKind, ch chan *discoverd.Event) stream.Stream {
		if service != "abc" {
			t.Fatalf("unexpected service: %s", service)
		} else if sendCurrent != true {
			t.Fatalf("unexpected send current: %v", sendCurrent)
		} else if kinds != discoverd.EventKindAll {
			t.Fatalf("unexpected kinds: %d", kinds)
		}

		// Send an event back to the stream.
		ch <- &discoverd.Event{
			Service: service,
			Kind:    discoverd.EventKindLeader,
		}
		close(ch)
		return chanStream(ch)
	}

	w := httptest.NewRecorder()
	r := MustNewHTTPRequest("GET", "/services/abc", nil)
	r.Header.Set("Accept", "text/event-stream")
	h.ServeHTTP(w, r)
	if w.Code != http.StatusOK {
		t.Fatalf("unexpected status code: %d", w.Code)
	} else if w.Body.String() != `data: {"service":"abc","kind":"leader"}`+"\n\n" {
		t.Fatalf("unexpected body: %s", w.Body.String())
	}
}

// Ensure the handler can return errors from a closing stream.
func TestHandler_GetService_Stream_ErrStream(t *testing.T) {
	h := NewHandler()
	h.Store.SubscribeFn = func(_ string, _ bool, _ discoverd.EventKind, ch chan *discoverd.Event) stream.Stream {
		close(ch)
		return erroringChanStream(ch)
	}

	w := httptest.NewRecorder()
	r := MustNewHTTPRequest("GET", "/services/abc", nil)
	r.Header.Set("Accept", "text/event-stream")
	h.ServeHTTP(w, r)
	if w.Code != http.StatusOK {
		t.Fatalf("unexpected status code: %d", w.Code)
	} else if w.Body.String() != "event: error\ndata: stream marker error\n\n" {
		t.Fatalf("unexpected body: %s", w.Body.String())
	}
}

// Ensure the handler can set metadata for a service.
func TestHandler_PutServiceMeta(t *testing.T) {
	h := NewHandler()

	// Mock the store meta assignment.
	var called bool
	h.Store.SetServiceMetaFn = func(service string, meta *discoverd.ServiceMeta) error {
		called = true
		if service != "abc" {
			t.Fatalf("unexpected service: %s", service)
		} else if !reflect.DeepEqual(meta, &discoverd.ServiceMeta{Index: 12, Data: json.RawMessage(`{"foo":"bar"}`)}) {
			t.Fatalf("unexpected meta: %#v", meta)
		}
		return nil
	}

	w := httptest.NewRecorder()
	h.ServeHTTP(w, MustNewHTTPRequest("PUT", "/services/abc/meta", strings.NewReader(`{"index":12,"data":{"foo":"bar"}}`)))
	if w.Code != http.StatusOK {
		t.Fatalf("unexpected status code: %d", w.Code)
	} else if !called {
		t.Fatal("Store.SetServiceMeta() not called")
	} else if w.Body.String() != `{"data":{"foo":"bar"},"index":12}` {
		t.Fatalf("unexpected body: %s", w.Body.String())
	}
}

// Ensure the handler returns an error if invalid JSON is passed in.
func TestHandler_PutServiceMeta_ErrInvalidJSON(t *testing.T) {
	h := NewHandler()
	w := httptest.NewRecorder()
	h.ServeHTTP(w, MustNewHTTPRequest("PUT", "/services/abc/meta", strings.NewReader(`{"index":`)))
	if w.Code != http.StatusInternalServerError {
		t.Fatalf("unexpected status code: %d", w.Code)
	} else if w.Body.String() != `{"code":"unknown_error","message":"Something went wrong","retry":false}` {
		t.Fatalf("unexpected body: %s", w.Body.String())
	}
}

// Ensure the handler returns an error if the service isn't found.
func TestHandler_PutServiceMeta_ErrNotFound(t *testing.T) {
	h := NewHandler()
	h.Store.SetServiceMetaFn = func(_ string, _ *discoverd.ServiceMeta) error {
		return server.NotFoundError{Service: "abc"}
	}

	w := httptest.NewRecorder()
	h.ServeHTTP(w, MustNewHTTPRequest("PUT", "/services/abc/meta", strings.NewReader(`{"index":12}`)))
	if w.Code != http.StatusNotFound {
		t.Fatalf("unexpected status code: %d", w.Code)
	} else if w.Body.String() != `{"code":"object_not_found","message":"discoverd: service \"abc\" not found","retry":false}` {
		t.Fatalf("unexpected body: %s", w.Body.String())
	}
}

// Ensure the handler returns an error if the meta cannot be set.
func TestHandler_PutServiceMeta_ErrUnknown(t *testing.T) {
	h := NewHandler()
	h.Store.SetServiceMetaFn = func(_ string, _ *discoverd.ServiceMeta) error {
		return errors.New("marker")
	}

	w := httptest.NewRecorder()
	h.ServeHTTP(w, MustNewHTTPRequest("PUT", "/services/abc/meta", strings.NewReader(`{"index":12}`)))
	if w.Code != http.StatusInternalServerError {
		t.Fatalf("unexpected status code: %d", w.Code)
	} else if w.Body.String() != `{"code":"unknown_error","message":"Something went wrong","retry":false}` {
		t.Fatalf("unexpected body: %s", w.Body.String())
	}
}

// Ensure the handler can retrieve metadata for a service.
func TestHandler_GetServiceMeta(t *testing.T) {
	h := NewHandler()
	h.Store.ServiceMetaFn = func(service string) *discoverd.ServiceMeta {
		if service != "abc" {
			t.Fatalf("unexpected service: %s", service)
		}
		return &discoverd.ServiceMeta{Index: 12, Data: json.RawMessage(`{"foo":"bar"}`)}
	}

	w := httptest.NewRecorder()
	h.ServeHTTP(w, MustNewHTTPRequest("GET", "/services/abc/meta", nil))
	if w.Code != http.StatusOK {
		t.Fatalf("unexpected status code: %d", w.Code)
	} else if w.Body.String() != `{"data":{"foo":"bar"},"index":12}` {
		t.Fatalf("unexpected body: %s", w.Body.String())
	}
}

// Ensure the handler returns an error if the service cannot be found.
func TestHandler_GetServiceMeta_ErrNotFound(t *testing.T) {
	h := NewHandler()
	h.Store.ServiceMetaFn = func(service string) *discoverd.ServiceMeta { return nil }

	w := httptest.NewRecorder()
	h.ServeHTTP(w, MustNewHTTPRequest("GET", "/services/abc/meta", nil))
	if w.Code != http.StatusNotFound {
		t.Fatalf("unexpected status code: %d", w.Code)
	} else if w.Body.String() != `{"code":"object_not_found","message":"service meta not found","retry":false}` {
		t.Fatalf("unexpected body: %s", w.Body.String())
	}
}

// Ensure the handler can create an instance for a service.
func TestHandler_PutInstance(t *testing.T) {
	h := NewHandler()

	// Mock the instance creation.
	var called bool
	h.Store.AddInstanceFn = func(service string, inst *discoverd.Instance) error {
		called = true
		if service != "abc" {
			t.Fatalf("unexpected service: %s", service)
		} else if !reflect.DeepEqual(inst, &discoverd.Instance{
			ID:    "74667cebd845d088d811ddef924895b7",
			Addr:  "localhost:10000",
			Proto: "http",
			Meta:  map[string]string{"foo": "bar"},
			Index: 12,
		}) {
			t.Fatalf("unexpected inst: %#v", inst)
		}
		return nil
	}

	w := httptest.NewRecorder()
	h.ServeHTTP(w, MustNewHTTPRequest("PUT", "/services/abc/instances/74667cebd845d088d811ddef924895b7",
		strings.NewReader(`{"id":"74667cebd845d088d811ddef924895b7","addr":"localhost:10000","proto":"http","meta":{"foo":"bar"},"index":12}`)))
	if w.Code != http.StatusOK {
		t.Fatalf("unexpected status code: %d", w.Code)
	} else if w.Body.String() != `` {
		t.Fatalf("unexpected body: %s", w.Body.String())
	} else if !called {
		t.Fatal("Store.AddInstance() not called")
	}
}

// Ensure the handler returns an error if body cannot be parsed.
func TestHandler_PutInstance_ErrInvalidJSON(t *testing.T) {
	h := NewHandler()
	w := httptest.NewRecorder()
	h.ServeHTTP(w, MustNewHTTPRequest("PUT", "/services/abc/instances/74667cebd845d088d811ddef924895b7", strings.NewReader(`{"id":`)))
	if w.Code != http.StatusInternalServerError {
		t.Fatalf("unexpected status code: %d", w.Code)
	} else if w.Body.String() != `{"code":"unknown_error","message":"Something went wrong","retry":false}` {
		t.Fatalf("unexpected body: %s", w.Body.String())
	}
}

// Ensure the handler returns an error if the instance is invalid.
func TestHandler_PutInstance_ErrInvalid(t *testing.T) {
	h := NewHandler()
	w := httptest.NewRecorder()
	h.ServeHTTP(w, MustNewHTTPRequest("PUT", "/services/abc/instances/xxx",
		strings.NewReader(`{"id":"xxx"}`)))
	if w.Code != http.StatusBadRequest {
		t.Fatalf("unexpected status code: %d", w.Code)
	} else if w.Body.String() != `{"code":"validation_error","message":"discoverd: proto must be set","retry":false}` {
		t.Fatalf("unexpected body: %s", w.Body.String())
	}
}

// Ensure the handler returns an error if the service is not found.
func TestHandler_PutInstance_ErrNotFound(t *testing.T) {
	h := NewHandler()
	h.Store.AddInstanceFn = func(service string, inst *discoverd.Instance) error {
		return server.NotFoundError{Service: "abc"}
	}

	w := httptest.NewRecorder()
	h.ServeHTTP(w, MustNewHTTPRequest("PUT", "/services/abc/instances/xxx",
		strings.NewReader(`{"id":"74667cebd845d088d811ddef924895b7","addr":"localhost:10000","proto":"http","meta":{"foo":"bar"},"index":12}`)))
	if w.Code != http.StatusNotFound {
		t.Fatalf("unexpected status code: %d", w.Code)
	} else if w.Body.String() != `{"code":"object_not_found","message":"discoverd: service \"abc\" not found","retry":false}` {
		t.Fatalf("unexpected body: %s", w.Body.String())
	}
}

// Ensure the handler returns an error if the instance cannot be created.
func TestHandler_PutInstance_ErrUnknown(t *testing.T) {
	h := NewHandler()
	h.Store.AddInstanceFn = func(service string, inst *discoverd.Instance) error {
		return errors.New("marker")
	}

	w := httptest.NewRecorder()
	h.ServeHTTP(w, MustNewHTTPRequest("PUT", "/services/abc/instances/xxx",
		strings.NewReader(`{"id":"74667cebd845d088d811ddef924895b7","addr":"localhost:10000","proto":"http","meta":{"foo":"bar"},"index":12}`)))
	if w.Code != http.StatusInternalServerError {
		t.Fatalf("unexpected status code: %d", w.Code)
	} else if w.Body.String() != `{"code":"unknown_error","message":"Something went wrong","retry":false}` {
		t.Fatalf("unexpected body: %s", w.Body.String())
	}
}

// Ensure the handler can remove an instance.
func TestHandler_DeleteInstance(t *testing.T) {
	h := NewHandler()

	// Mock the instance deletion.
	var called bool
	h.Store.RemoveInstanceFn = func(service, instanceID string) error {
		called = true
		if service != "abc" {
			t.Fatalf("unexpected service: %s", service)
		} else if instanceID != "74667cebd845d088d811ddef924895b7" {
			t.Fatalf("unexpected instance id: %#v", instanceID)
		}
		return nil
	}

	w := httptest.NewRecorder()
	h.ServeHTTP(w, MustNewHTTPRequest("DELETE", "/services/abc/instances/74667cebd845d088d811ddef924895b7", nil))
	if w.Code != http.StatusOK {
		t.Fatalf("unexpected status code: %d", w.Code)
	} else if w.Body.String() != `` {
		t.Fatalf("unexpected body: %s", w.Body.String())
	} else if !called {
		t.Fatal("Store.RemoveInstance() not called")
	}
}

// Ensure the handler returns an error if the instance doesn't exist.
func TestHandler_DeleteInstance_ErrNotFound(t *testing.T) {
	h := NewHandler()
	h.Store.RemoveInstanceFn = func(service, instanceID string) error {
		return server.NotFoundError{Service: "abc", Instance: "74667cebd845d088d811ddef924895b7"}
	}

	w := httptest.NewRecorder()
	h.ServeHTTP(w, MustNewHTTPRequest("DELETE", "/services/abc/instances/74667cebd845d088d811ddef924895b7", nil))
	if w.Code != http.StatusNotFound {
		t.Fatalf("unexpected status code: %d", w.Code)
	} else if w.Body.String() != `{"code":"object_not_found","message":"discoverd: instance abc/74667cebd845d088d811ddef924895b7 not found","retry":false}` {
		t.Fatalf("unexpected body: %s", w.Body.String())
	}
}

// Ensure the handler returns an error if the instance can't be removed.
func TestHandler_DeleteInstance_ErrUnknown(t *testing.T) {
	h := NewHandler()
	h.Store.RemoveInstanceFn = func(service, instanceID string) error { return errors.New("marker") }

	w := httptest.NewRecorder()
	h.ServeHTTP(w, MustNewHTTPRequest("DELETE", "/services/abc/instances/74667cebd845d088d811ddef924895b7", nil))
	if w.Code != http.StatusInternalServerError {
		t.Fatalf("unexpected status code: %d", w.Code)
	} else if w.Body.String() != `{"code":"unknown_error","message":"Something went wrong","retry":false}` {
		t.Fatalf("unexpected body: %s", w.Body.String())
	}
}

// Ensure the handler can retrieve a list of instances for a service.
func TestHandler_GetInstances(t *testing.T) {
	h := NewHandler()
	h.Store.InstancesFn = func(service string) ([]*discoverd.Instance, error) {
		return []*discoverd.Instance{{ID: "inst0"}, {ID: "inst1"}}, nil
	}

	w := httptest.NewRecorder()
	h.ServeHTTP(w, MustNewHTTPRequest("GET", "/services/abc/instances", nil))
	if w.Code != http.StatusOK {
		t.Fatalf("unexpected status code: %d", w.Code)
	} else if w.Body.String() != `[{"id":"inst0","addr":"","proto":""},{"id":"inst1","addr":"","proto":""}]` {
		t.Fatalf("unexpected body: %s", w.Body.String())
	}
}

// Ensure the handler can stream instances events from a service.
func TestHandler_GetInstances_Stream(t *testing.T) {
	h := NewHandler()
	h.Store.SubscribeFn = func(service string, sendCurrent bool, kinds discoverd.EventKind, ch chan *discoverd.Event) stream.Stream {
		if service != "abc" {
			t.Fatalf("unexpected service: %s", service)
		} else if sendCurrent != true {
			t.Fatalf("unexpected send current: %v", sendCurrent)
		} else if kinds != discoverd.EventKindUp|discoverd.EventKindUpdate|discoverd.EventKindDown {
			t.Fatalf("unexpected kinds: %d", kinds)
		}

		// Send an event back to the stream.
		ch <- &discoverd.Event{
			Service:  service,
			Kind:     discoverd.EventKindUp,
			Instance: &discoverd.Instance{ID: "xxx"},
		}
		close(ch)
		return chanStream(ch)
	}

	w := httptest.NewRecorder()
	r := MustNewHTTPRequest("GET", "/services/abc/instances", nil)
	r.Header.Set("Accept", "text/event-stream")
	h.ServeHTTP(w, r)
	if w.Code != http.StatusOK {
		t.Fatalf("unexpected status code: %d", w.Code)
	} else if w.Body.String() != `data: {"service":"abc","kind":"up","instance":{"id":"xxx","addr":"","proto":""}}`+"\n\n" {
		t.Fatalf("unexpected body: %s", w.Body.String())
	}
}

// Ensure the handler returns an error if a nil set of instances is returned from the store.
func TestHandler_GetInstances_ErrNotFound(t *testing.T) {
	h := NewHandler()
	h.Store.InstancesFn = func(service string) ([]*discoverd.Instance, error) { return nil, nil }

	w := httptest.NewRecorder()
	h.ServeHTTP(w, MustNewHTTPRequest("GET", "/services/abc/instances", nil))
	if w.Code != http.StatusNotFound {
		t.Fatalf("unexpected status code: %d", w.Code)
	} else if w.Body.String() != `{"code":"object_not_found","message":"service not found: \"abc\"","retry":false}` {
		t.Fatalf("unexpected body: %s", w.Body.String())
	}
}

// Ensure the handler can set the leader for a service.
func TestHandler_PutLeader(t *testing.T) {
	h := NewHandler()

	// Mock the config & leader assignment.
	h.Store.ConfigFn = func(service string) *discoverd.ServiceConfig {
		if service != "abc" {
			t.Fatalf("config: unexpected service: %s", service)
		}
		return &discoverd.ServiceConfig{LeaderType: discoverd.LeaderTypeManual}
	}
	h.Store.SetServiceLeaderFn = func(service, instanceID string) error {
		if service != "abc" {
			t.Fatalf("set leader: unexpected service: %s", service)
		} else if instanceID != "xxx" {
			t.Fatalf("set leader: unexpected instance id: %s", instanceID)
		}
		return nil
	}

	w := httptest.NewRecorder()
	h.ServeHTTP(w, MustNewHTTPRequest("PUT", "/services/abc/leader", strings.NewReader(`{"id":"xxx"}`)))
	if w.Code != http.StatusOK {
		t.Fatalf("unexpected status code: %d", w.Code)
	} else if w.Body.String() != `` {
		t.Fatalf("unexpected body: %s", w.Body.String())
	}
}

// Ensure the handler returns an error if no service configuration is set.
func TestHandler_PutLeader_ErrConfigNotFound(t *testing.T) {
	h := NewHandler()
	h.Store.ConfigFn = func(service string) *discoverd.ServiceConfig { return nil }

	w := httptest.NewRecorder()
	h.ServeHTTP(w, MustNewHTTPRequest("PUT", "/services/abc/leader", strings.NewReader(`{"id":"xxx"}`)))
	if w.Code != http.StatusBadRequest {
		t.Fatalf("unexpected status code: %d", w.Code)
	} else if w.Body.String() != `{"code":"validation_error","message":"service leader election type is not manual","retry":false}` {
		t.Fatalf("unexpected body: %s", w.Body.String())
	}
}

// A follower peer may not have applied AddService yet (NEW-19). It must send
// the claim to the raft leader instead of answering "not manual" from its own
// stale config.
func TestHandler_PutLeader_FollowerRedirectsBeforeConfigCheck(t *testing.T) {
	h := NewHandler()
	h.Store.IsLeaderFn = func() bool { return false }
	h.Store.LeaderFn = func() string { return "host1:1111" }
	h.Store.ConfigFn = func(service string) *discoverd.ServiceConfig { return nil }
	h.Store.SetServiceLeaderFn = func(service, id string) error { return server.ErrNotLeader }

	w := httptest.NewRecorder()
	h.ServeHTTP(w, MustNewHTTPRequest("PUT", "http://host0:1111/services/abc/leader", strings.NewReader(`{"id":"xxx"}`)))
	if w.Code != http.StatusTemporaryRedirect {
		t.Fatalf("status=%d body=%s", w.Code, w.Body.String())
	} else if loc := w.Header().Get("Location"); loc != `http://host1:1111/services/abc/leader` {
		t.Fatalf("unexpected Location header: %s", loc)
	}
}

// Ensure the handler returns an error if the service does not have manual election.
func TestHandler_PutLeader_ErrNotManual(t *testing.T) {
	h := NewHandler()
	h.Store.ConfigFn = func(service string) *discoverd.ServiceConfig {
		return &discoverd.ServiceConfig{LeaderType: discoverd.LeaderTypeOldest}
	}

	w := httptest.NewRecorder()
	h.ServeHTTP(w, MustNewHTTPRequest("PUT", "/services/abc/leader", strings.NewReader(`{"id":"xxx"}`)))
	if w.Code != http.StatusBadRequest {
		t.Fatalf("unexpected status code: %d", w.Code)
	} else if w.Body.String() != `{"code":"validation_error","message":"service leader election type is not manual","retry":false}` {
		t.Fatalf("unexpected body: %s", w.Body.String())
	}
}

// Ensure the handler returns an error if the request body contains invalid JSON.
func TestHandler_PutLeader_ErrInvalidJSON(t *testing.T) {
	h := NewHandler()
	h.Store.ConfigFn = func(service string) *discoverd.ServiceConfig {
		return &discoverd.ServiceConfig{LeaderType: discoverd.LeaderTypeManual}
	}

	w := httptest.NewRecorder()
	h.ServeHTTP(w, MustNewHTTPRequest("PUT", "/services/abc/leader", strings.NewReader(`{"id":`)))
	if w.Code != http.StatusInternalServerError {
		t.Fatalf("unexpected status code: %d", w.Code)
	} else if w.Body.String() != `{"code":"unknown_error","message":"Something went wrong","retry":false}` {
		t.Fatalf("unexpected body: %s", w.Body.String())
	}
}

// Ensure the handler returns an error if the leader could not be set.
func TestHandler_PutLeader_ErrUnknown(t *testing.T) {
	h := NewHandler()
	h.Store.ConfigFn = func(service string) *discoverd.ServiceConfig {
		return &discoverd.ServiceConfig{LeaderType: discoverd.LeaderTypeManual}
	}
	h.Store.SetServiceLeaderFn = func(service, instanceID string) error { return errors.New("marker") }

	w := httptest.NewRecorder()
	h.ServeHTTP(w, MustNewHTTPRequest("PUT", "/services/abc/leader", strings.NewReader(`{"id":"xxx"}`)))
	if w.Code != http.StatusInternalServerError {
		t.Fatalf("unexpected status code: %d", w.Code)
	} else if w.Body.String() != `{"code":"unknown_error","message":"Something went wrong","retry":false}` {
		t.Fatalf("unexpected body: %s", w.Body.String())
	}
}

// Ensure the handler can retrieve the current leader for a service.
func TestHandler_GetLeader(t *testing.T) {
	h := NewHandler()
	h.Store.ServiceLeaderFn = func(service string) (*discoverd.Instance, error) {
		if service != "abc" {
			t.Fatalf("unexpected service: %s", service)
		}
		return &discoverd.Instance{ID: "xxx"}, nil
	}

	w := httptest.NewRecorder()
	h.ServeHTTP(w, MustNewHTTPRequest("GET", "/services/abc/leader", nil))
	if w.Code != http.StatusOK {
		t.Fatalf("unexpected status code: %d", w.Code)
	} else if w.Body.String() != `{"id":"xxx","addr":"","proto":""}` {
		t.Fatalf("unexpected body: %s", w.Body.String())
	}
}

// Ensure the handler can stream leader events from a service.
func TestHandler_GetLeader_Stream(t *testing.T) {
	h := NewHandler()
	h.Store.SubscribeFn = func(service string, sendCurrent bool, kinds discoverd.EventKind, ch chan *discoverd.Event) stream.Stream {
		if service != "abc" {
			t.Fatalf("unexpected service: %s", service)
		} else if sendCurrent != true {
			t.Fatalf("unexpected send current: %v", sendCurrent)
		} else if kinds != discoverd.EventKindLeader {
			t.Fatalf("unexpected kinds: %d", kinds)
		}

		// Send an event back to the stream.
		ch <- &discoverd.Event{
			Service:  service,
			Kind:     discoverd.EventKindLeader,
			Instance: &discoverd.Instance{ID: "xxx"},
		}
		close(ch)
		return chanStream(ch)
	}

	w := httptest.NewRecorder()
	r := MustNewHTTPRequest("GET", "/services/abc/leader", nil)
	r.Header.Set("Accept", "text/event-stream")
	h.ServeHTTP(w, r)
	if w.Code != http.StatusOK {
		t.Fatalf("unexpected status code: %d", w.Code)
	} else if w.Body.String() != `data: {"service":"abc","kind":"leader","instance":{"id":"xxx","addr":"","proto":""}}`+"\n\n" {
		t.Fatalf("unexpected body: %s", w.Body.String())
	}
}

// Ensure a stream refused while the store catches up is a 503, so clients
// back off and retry instead of reconnecting to an empty stream in a loop.
func TestHandler_Stream_CatchingUp(t *testing.T) {
	h := NewHandler()
	h.Store.SubscribeFn = func(service string, sendCurrent bool, kinds discoverd.EventKind, ch chan *discoverd.Event) stream.Stream {
		close(ch)
		return catchingUpStream(ch)
	}

	w := httptest.NewRecorder()
	r := MustNewHTTPRequest("GET", "/services/abc", nil)
	r.Header.Set("Accept", "text/event-stream")
	h.ServeHTTP(w, r)
	if w.Code != http.StatusServiceUnavailable {
		t.Fatalf("unexpected status code: %d", w.Code)
	}
}

// Ensure the handler returns an error if there is not a current leader.
func TestHandler_GetLeader_ErrNoLeader(t *testing.T) {
	h := NewHandler()
	h.Store.ServiceLeaderFn = func(service string) (*discoverd.Instance, error) { return nil, nil }

	w := httptest.NewRecorder()
	h.ServeHTTP(w, MustNewHTTPRequest("GET", "/services/abc/leader", nil))
	if w.Code != http.StatusNotFound {
		t.Fatalf("unexpected status code: %d", w.Code)
	} else if w.Body.String() != `{"code":"object_not_found","message":"no leader found","retry":false}` {
		t.Fatalf("unexpected body: %s", w.Body.String())
	}
}

// Handler represents a test wrapper for server.Handler.
type Handler struct {
	*server.Handler
	Store MockStore
}

// NewHandler returns a new, mocked instance Handler.
func NewHandler() *Handler {
	h := &Handler{Handler: server.NewHandler(false, []string{""})}
	h.Handler.Store = &h.Store
	h.Store.IsLeaderFn = func() bool { return true }
	h.Store.LeaderFn = func() string { return "10.0.0.1:1111" }
	h.Store.GetPeersFn = func() ([]string, error) {
		return []string{""}, nil
	}
	h.Store.LastIndexFn = func() uint64 { return 0 }
	return h
}

func TestHandler_AuthRejectsMutatingWithoutKey(t *testing.T) {
	h := NewHandler()
	h.AuthKey = "cluster-discoverd-secret"
	h.Store.AddServiceFn = func(service string, config *discoverd.ServiceConfig) error {
		t.Fatal("unauthenticated PUT must not reach the store")
		return nil
	}

	w := httptest.NewRecorder()
	h.ServeHTTP(w, MustNewHTTPRequest("PUT", "/services/abc", strings.NewReader(`{"leader_type":"manual"}`)))
	if w.Code != http.StatusUnauthorized {
		t.Fatalf("status=%d body=%s", w.Code, w.Body.String())
	}
	if !strings.Contains(w.Body.String(), "Auth-Key") {
		t.Fatalf("body=%s", w.Body.String())
	}
}

func TestHandler_AuthAllowsStatusAndPing(t *testing.T) {
	h := NewHandler()
	h.AuthKey = "cluster-discoverd-secret"

	for _, path := range []string{"/ping", "/.well-known/status"} {
		w := httptest.NewRecorder()
		h.ServeHTTP(w, MustNewHTTPRequest("GET", path, nil))
		if w.Code != http.StatusOK {
			t.Fatalf("%s status=%d body=%s", path, w.Code, w.Body.String())
		}
	}
}

func TestPingOmitsPeersWithoutAuth(t *testing.T) {
	h := NewHandler()
	h.AuthKey = "cluster-discoverd-secret"
	h.Store.GetPeersFn = func() ([]string, error) {
		return []string{"10.0.0.8:1111", "10.0.0.9:1111"}, nil
	}

	for _, path := range []string{"/ping", "/.well-known/status"} {
		w := httptest.NewRecorder()
		h.ServeHTTP(w, MustNewHTTPRequest("GET", path, nil))
		if w.Code != http.StatusOK {
			t.Fatalf("%s status=%d", path, w.Code)
		}
		if peers := w.Header().Get("Discoverd-Peers"); peers != "" {
			t.Fatalf("%s leaked Discoverd-Peers %q", path, peers)
		}
		if strings.Contains(w.Body.String(), "10.0.0.8") {
			t.Fatalf("%s body leaked peers %s", path, w.Body.String())
		}
	}

	req := MustNewHTTPRequest("GET", "/ping", nil)
	req.Header.Set("Auth-Key", "cluster-discoverd-secret")
	w := httptest.NewRecorder()
	h.ServeHTTP(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("authenticated ping status=%d", w.Code)
	}
	if !strings.Contains(w.Header().Get("Discoverd-Peers"), "10.0.0.8:1111") {
		t.Fatalf("authenticated ping missing peers %q", w.Header().Get("Discoverd-Peers"))
	}

	open := NewHandler()
	open.Store.GetPeersFn = func() ([]string, error) {
		return []string{"10.0.0.8:1111"}, nil
	}
	w = httptest.NewRecorder()
	open.ServeHTTP(w, MustNewHTTPRequest("GET", "/ping", nil))
	if w.Code != http.StatusOK || w.Header().Get("Discoverd-Peers") != "" {
		t.Fatalf("unkeyed ping status=%d peers=%q", w.Code, w.Header().Get("Discoverd-Peers"))
	}
}

func TestHandler_AuthAcceptsHeaderAndBasic(t *testing.T) {
	h := NewHandler()
	h.AuthKey = "cluster-discoverd-secret"
	var called int
	h.Store.AddServiceFn = func(service string, config *discoverd.ServiceConfig) error {
		called++
		return nil
	}

	req := MustNewHTTPRequest("PUT", "/services/abc", strings.NewReader(`{"leader_type":"manual"}`))
	req.Header.Set("Auth-Key", "cluster-discoverd-secret")
	w := httptest.NewRecorder()
	h.ServeHTTP(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("Auth-Key status=%d body=%s", w.Code, w.Body.String())
	}

	req = MustNewHTTPRequest("PUT", "/services/abc", strings.NewReader(`{"leader_type":"manual"}`))
	req.SetBasicAuth("", "cluster-discoverd-secret")
	w = httptest.NewRecorder()
	h.ServeHTTP(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("basic status=%d body=%s", w.Code, w.Body.String())
	}
	if called != 2 {
		t.Fatalf("store called %d times", called)
	}
}

func TestHandler_GetInstancesRedactsAuthKey(t *testing.T) {
	h := NewHandler()
	h.Store.InstancesFn = func(service string) ([]*discoverd.Instance, error) {
		return []*discoverd.Instance{{
			ID:   "inst0",
			Meta: map[string]string{"AUTH_KEY": "controller-secret", "FLYNN_APP_NAME": "controller"},
		}}, nil
	}

	w := httptest.NewRecorder()
	h.ServeHTTP(w, MustNewHTTPRequest("GET", "/services/controller/instances", nil))
	if w.Code != http.StatusOK {
		t.Fatalf("status=%d body=%s", w.Code, w.Body.String())
	}
	if strings.Contains(w.Body.String(), "controller-secret") || strings.Contains(w.Body.String(), "AUTH_KEY") {
		t.Fatalf("AUTH_KEY leaked: %s", w.Body.String())
	}
	if !strings.Contains(w.Body.String(), "FLYNN_APP_NAME") {
		t.Fatalf("other meta stripped: %s", w.Body.String())
	}
}

// Redacting AUTH_KEY must copy every exported field and leave the store's
// instance untouched.
func TestHandler_GetInstancesRedactKeepsFieldsAndSource(t *testing.T) {
	h := NewHandler()
	src := &discoverd.Instance{
		ID:    "inst0",
		Addr:  "10.0.0.1:1111",
		Proto: "http",
		Index: 7,
		Meta:  map[string]string{"AUTH_KEY": "controller-secret", "FLYNN_APP_NAME": "controller"},
	}
	src.Host() // fill the cached host/port before the handler copies it
	h.Store.InstancesFn = func(service string) ([]*discoverd.Instance, error) {
		return []*discoverd.Instance{src}, nil
	}

	w := httptest.NewRecorder()
	h.ServeHTTP(w, MustNewHTTPRequest("GET", "/services/controller/instances", nil))
	if w.Code != http.StatusOK {
		t.Fatalf("status=%d body=%s", w.Code, w.Body.String())
	}
	var got []*discoverd.Instance
	if err := json.Unmarshal(w.Body.Bytes(), &got); err != nil {
		t.Fatal(err)
	}
	if len(got) != 1 || got[0].ID != "inst0" || got[0].Addr != "10.0.0.1:1111" || got[0].Proto != "http" || got[0].Index != 7 {
		t.Fatalf("unexpected instances: %#v", got)
	}
	if _, ok := got[0].Meta["AUTH_KEY"]; ok || got[0].Meta["FLYNN_APP_NAME"] != "controller" {
		t.Fatalf("unexpected meta: %#v", got[0].Meta)
	}
	if src.Meta["AUTH_KEY"] != "controller-secret" || len(src.Meta) != 2 {
		t.Fatalf("store instance changed: %#v", src.Meta)
	}
}

// MustNewHTTPRequest returns a new HTTP request. Panic on error.
func TestHandler_PostHeartbeats(t *testing.T) {
	h := NewHandler()
	var got []discoverd.HeartbeatStamp
	h.Store.HeartbeatBatchFn = func(stamps []discoverd.HeartbeatStamp) (discoverd.HeartbeatBatchResult, error) {
		got = stamps
		return discoverd.HeartbeatBatchResult{Missing: []discoverd.HeartbeatStamp{{Service: "web", ID: "gone"}}}, nil
	}
	w := httptest.NewRecorder()
	h.ServeHTTP(w, MustNewHTTPRequest("POST", "http://127.0.0.1:1111/heartbeats", strings.NewReader(`{"instances":[{"service":"web","id":"live"},{"service":"web","id":"gone"}]}`)))
	if w.Code != http.StatusOK {
		t.Fatalf("status=%d body=%s", w.Code, w.Body.String())
	}
	if len(got) != 2 || !strings.Contains(w.Body.String(), `"id":"gone"`) {
		t.Fatalf("stamps %+v body %s", got, w.Body.String())
	}
}

func TestHandler_PostHeartbeatsRequiresAuth(t *testing.T) {
	h := NewHandler()
	h.AuthKey = "cluster-discoverd-secret"
	h.Store.HeartbeatBatchFn = func(stamps []discoverd.HeartbeatStamp) (discoverd.HeartbeatBatchResult, error) {
		t.Fatal("unauthenticated batch reached the store")
		return discoverd.HeartbeatBatchResult{}, nil
	}
	w := httptest.NewRecorder()
	h.ServeHTTP(w, MustNewHTTPRequest("POST", "http://127.0.0.1:1111/heartbeats", strings.NewReader(`{"instances":[{"service":"web","id":"a"}]}`)))
	if w.Code != http.StatusUnauthorized {
		t.Fatalf("status=%d body=%s", w.Code, w.Body.String())
	}
}

func TestHandler_PostHeartbeatsRedirectsWhenNotLeader(t *testing.T) {
	h := NewHandler()
	h.Store.LeaderFn = func() string { return "10.0.0.8:1111" }
	h.Store.HeartbeatBatchFn = func(stamps []discoverd.HeartbeatStamp) (discoverd.HeartbeatBatchResult, error) {
		return discoverd.HeartbeatBatchResult{}, server.ErrNotLeader
	}
	w := httptest.NewRecorder()
	h.ServeHTTP(w, MustNewHTTPRequest("POST", "http://10.0.0.1:1111/heartbeats", strings.NewReader(`{"instances":[{"service":"web","id":"a"}]}`)))
	if w.Code != http.StatusTemporaryRedirect {
		t.Fatalf("status=%d body=%s", w.Code, w.Body.String())
	}
	if loc := w.Header().Get("Location"); loc != "http://10.0.0.8:1111/heartbeats" {
		t.Fatalf("Location %s", loc)
	}
}

func TestHandler_PostHeartbeatsProxyRedirects(t *testing.T) {
	h := server.NewHandler(true, []string{"10.1.0.2:1111"})
	w := httptest.NewRecorder()
	req := MustNewHTTPRequest("POST", "http://10.1.0.1:1111/heartbeats", strings.NewReader(`{"instances":[{"service":"web","id":"a"}]}`))
	h.ServeHTTP(w, req)
	if w.Code != http.StatusTemporaryRedirect {
		t.Fatalf("status=%d body=%s", w.Code, w.Body.String())
	}
	if loc := w.Header().Get("Location"); loc != "http://10.1.0.2:1111/heartbeats" {
		t.Fatalf("Location %s", loc)
	}
}

func TestHandler_PostHeartbeatsRejectsOversize(t *testing.T) {
	h := NewHandler()
	h.Store.HeartbeatBatchFn = func(stamps []discoverd.HeartbeatStamp) (discoverd.HeartbeatBatchResult, error) {
		t.Fatal("oversize batch reached the store")
		return discoverd.HeartbeatBatchResult{}, nil
	}
	var b strings.Builder
	b.WriteString(`{"instances":[`)
	for i := 0; i < discoverd.MaxHeartbeatBatch+1; i++ {
		if i > 0 {
			b.WriteByte(',')
		}
		b.WriteString(`{"service":"web","id":"i"}`)
	}
	b.WriteString(`]}`)
	w := httptest.NewRecorder()
	h.ServeHTTP(w, MustNewHTTPRequest("POST", "http://127.0.0.1:1111/heartbeats", strings.NewReader(b.String())))
	if w.Code != http.StatusBadRequest {
		t.Fatalf("status=%d body=%s", w.Code, w.Body.String())
	}
}

func TestHandler_PostHeartbeatsRejectsEmptyID(t *testing.T) {
	h := NewHandler()
	h.Store.HeartbeatBatchFn = func(stamps []discoverd.HeartbeatStamp) (discoverd.HeartbeatBatchResult, error) {
		t.Fatal("invalid batch reached the store")
		return discoverd.HeartbeatBatchResult{}, nil
	}
	w := httptest.NewRecorder()
	h.ServeHTTP(w, MustNewHTTPRequest("POST", "http://127.0.0.1:1111/heartbeats", strings.NewReader(`{"instances":[{"service":"web","id":""}]}`)))
	if w.Code != http.StatusBadRequest {
		t.Fatalf("status=%d body=%s", w.Code, w.Body.String())
	}
}

func MustNewHTTPRequest(method, urlStr string, body io.Reader) *http.Request {
	u, err := url.Parse(urlStr)
	if err != nil {
		panic(err)
	}

	req, err := http.NewRequest(method, urlStr, body)
	if err != nil {
		panic(err)
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}

	// Set host
	req.Host = u.Host

	return req
}

// chanStream implements stream.Stream for an event channel.
type chanStream chan *discoverd.Event

func (chanStream) Err() error   { return nil }
func (chanStream) Close() error { return nil }

// erroringChanStream implements stream.Stream for an event channel.
// Always returns an error from Err().
type erroringChanStream chan *discoverd.Event

func (erroringChanStream) Err() error   { return errors.New("stream marker error") }
func (erroringChanStream) Close() error { return nil }

// catchingUpStream implements stream.Stream for a subscription the store
// refused while catching up.
type catchingUpStream chan *discoverd.Event

func (catchingUpStream) Err() error   { return server.ErrCatchingUp }
func (catchingUpStream) Close() error { return nil }
