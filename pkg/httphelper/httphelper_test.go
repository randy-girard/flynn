package httphelper

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/jackc/pgx"
	"github.com/randy-girard/flynn/pkg/ctxhelper"
)

func decodeJSONError(t *testing.T, rec *httptest.ResponseRecorder) JSONError {
	t.Helper()
	var je JSONError
	if err := json.Unmarshal(rec.Body.Bytes(), &je); err != nil {
		t.Fatalf("decode %q: %v", rec.Body.String(), err)
	}
	return je
}

func TestCORSExposesRetryAfter(t *testing.T) {
	for _, h := range CORSAllowAll.ExposeHeaders {
		if h == "Retry-After" {
			return
		}
	}
	t.Fatalf("ExposeHeaders = %v, want Retry-After so browsers can read a 429", CORSAllowAll.ExposeHeaders)
}

func TestErrorStatusAndRetryMapping(t *testing.T) {
	cases := []struct {
		err    error
		status int
		code   ErrorCode
		retry  bool
	}{
		{JSONError{Code: UnauthorizedErrorCode, Message: "nope"}, 401, UnauthorizedErrorCode, false},
		{JSONError{Code: ObjectNotFoundErrorCode, Message: "gone"}, 404, ObjectNotFoundErrorCode, false},
		{ErrRequestBodyTooBig, 400, RequestBodyTooBigErrorCode, false},
		{&json.SyntaxError{}, 400, SyntaxErrorCode, false},
		{pgx.PgError{Message: "read-only"}, 500, UnknownErrorCode, true},
		{&net.OpError{Op: "dial", Err: syscall.ECONNREFUSED}, 500, UnknownErrorCode, true},
		{pgx.ErrDeadConn, 500, UnknownErrorCode, true},
	}
	for _, tc := range cases {
		rec := httptest.NewRecorder()
		Error(rec, tc.err)
		if rec.Code != tc.status {
			t.Errorf("%v: status %d want %d body=%s", tc.err, rec.Code, tc.status, rec.Body.String())
			continue
		}
		je := decodeJSONError(t, rec)
		if je.Code != tc.code || je.Retry != tc.retry {
			t.Errorf("%v: %+v", tc.err, je)
		}
	}

	rec := httptest.NewRecorder()
	Error(rec, pgx.PgError{Message: "cannot execute CREATE DATABASE in a read-only transaction"})
	je := decodeJSONError(t, rec)
	if !strings.Contains(je.Message, "CREATE DATABASE") || je.Message == "Something went wrong" {
		t.Fatalf("pgx message must reach the client, got %q", je.Message)
	}
	if !je.Retry {
		t.Fatal("pgx errors must be retryable")
	}

	rec = httptest.NewRecorder()
	Error(rec, &net.OpError{Op: "dial", Err: syscall.ECONNREFUSED})
	je = decodeJSONError(t, rec)
	if je.Message == "Something went wrong" || !strings.Contains(je.Message, "connection refused") {
		t.Fatalf("net error message must reach the client, got %q", je.Message)
	}

	rec = httptest.NewRecorder()
	Error(rec, &os.PathError{Op: "open", Path: "/etc/flynn/host.json", Err: os.ErrNotExist})
	je = decodeJSONError(t, rec)
	if je.Message == "Something went wrong" || !strings.Contains(je.Message, "/etc/flynn/host.json") {
		t.Fatalf("path error message must reach the client, got %q", je.Message)
	}
}

func TestJSONErrorHelpersAndJSONNilSlice(t *testing.T) {
	if !IsObjectNotFoundError(JSONError{Code: ObjectNotFoundErrorCode}) {
		t.Fatal("object not found")
	}
	if !IsObjectExistsError(ObjectExistsErr("dup")) {
		t.Fatal("exists")
	}
	if !IsPreconditionFailedError(PreconditionFailedErr("etag")) {
		t.Fatal("precondition")
	}
	if !IsValidationError(JSONError{Code: ValidationErrorCode, Message: "bad"}) {
		t.Fatal("validation")
	}
	if !IsForbidden(JSONError{Code: ForbiddenErrorCode, Message: "no"}) {
		t.Fatal("forbidden")
	}
	if IsRetryableError(JSONError{Code: UnknownErrorCode}) {
		t.Fatal("non-retry")
	}
	if !IsRetryableError(JSONError{Code: UnknownErrorCode, Retry: true}) {
		t.Fatal("retry")
	}
	wrapped := fmt.Errorf("provision postgres: %w", JSONError{Code: UnknownErrorCode, Message: "Something went wrong", Retry: true})
	if !IsRetryableError(wrapped) {
		t.Fatal("wrapped retry JSONError must still be retryable")
	}

	rec := httptest.NewRecorder()
	var nilSlice []string
	JSON(rec, 200, nilSlice)
	if rec.Body.String() != "[]" {
		t.Fatalf("nil slice: %q", rec.Body.String())
	}

	rec = httptest.NewRecorder()
	Forbidden(rec, "denied")
	if rec.Code != 403 {
		t.Fatalf("forbidden status %d", rec.Code)
	}
	if !IsForbidden(decodeJSONError(t, rec)) {
		t.Fatal("forbidden body")
	}

	rec = httptest.NewRecorder()
	ValidationError(rec, "name", "is required")
	je := decodeJSONError(t, rec)
	if je.Message != "name is required" || rec.Code != 400 {
		t.Fatalf("%d %+v", rec.Code, je)
	}
}

func TestDecodeJSONRequiresContentType(t *testing.T) {
	req := httptest.NewRequest("POST", "/", strings.NewReader(`{"a":1}`))
	var out map[string]int
	err := DecodeJSON(req, &out)
	if !IsValidationError(err) {
		t.Fatalf("want validation, got %v", err)
	}
	req = httptest.NewRequest("POST", "/", strings.NewReader(`{"a":1}`))
	req.Header.Set("Content-Type", "application/json")
	if err := DecodeJSON(req, &out); err != nil || out["a"] != 1 {
		t.Fatalf("%v %v", out, err)
	}
}

func TestCORSOriginsFromEnv(t *testing.T) {
	t.Setenv("CORS_ALLOWED_ORIGINS", "")
	open := newCORSOptions()
	if !open.AllowAllOrigins {
		t.Fatal("default must allow all origins")
	}
	t.Setenv("CORS_ALLOWED_ORIGINS", "https://a.example,https://b.example")
	restricted := newCORSOptions()
	if restricted.AllowAllOrigins {
		t.Fatal("explicit origins must not allow all")
	}
	if len(restricted.AllowOrigins) != 2 || restricted.AllowOrigins[0] != "https://a.example" {
		t.Fatalf("origins=%v", restricted.AllowOrigins)
	}
}

func TestContextInjectorPreservesOrAllocatesRequestID(t *testing.T) {
	h := ContextInjector("controller", http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		rw := w.(*ResponseWriter)
		id, _ := ctxhelper.RequestIDFromContext(rw.Context())
		name, _ := ctxhelper.ComponentNameFromContext(rw.Context())
		io.WriteString(w, id+"|"+name)
	}))

	req := httptest.NewRequest("GET", "/", nil)
	req.Header.Set("X-Request-ID", "req-fixed")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Body.String() != "req-fixed|controller" {
		t.Fatalf("got %q", rec.Body.String())
	}

	req = httptest.NewRequest("GET", "/", nil)
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if !strings.Contains(rec.Body.String(), "|controller") || strings.HasPrefix(rec.Body.String(), "|") {
		t.Fatalf("generated id: %q", rec.Body.String())
	}
}

func TestFlushWriter(t *testing.T) {
	var buf bytes.Buffer
	n, err := (FlushWriter{Writer: &buf, Enabled: true}).Write([]byte("ok"))
	if err != nil || n != 2 || buf.String() != "ok" {
		t.Fatalf("%d %v %q", n, err, buf.String())
	}
}

func TestRetryClientHasNoTotalTimeout(t *testing.T) {
	if RetryClient == nil || RetryClient.Transport == nil {
		t.Fatal("RetryClient must be configured")
	}
	if RetryClient.Timeout != 0 {
		t.Fatalf("RetryClient.Timeout=%s; total Timeout would cancel SSE streams", RetryClient.Timeout)
	}
	tr, ok := RetryClient.Transport.(*http.Transport)
	if !ok {
		t.Fatalf("RetryClient.Transport is %T", RetryClient.Transport)
	}
	if tr.ResponseHeaderTimeout != RetryResponseHeaderTimeout {
		t.Fatalf("ResponseHeaderTimeout=%s want %s", tr.ResponseHeaderTimeout, RetryResponseHeaderTimeout)
	}
	if tr.TLSHandshakeTimeout != RetryTLSHandshakeTimeout {
		t.Fatalf("TLSHandshakeTimeout=%s want %s", tr.TLSHandshakeTimeout, RetryTLSHandshakeTimeout)
	}
	if tr.Dial == nil {
		t.Fatal("Dial must be set (retry dialer)")
	}
}

func TestClientForProvisionKeepsDiscoverdDial(t *testing.T) {
	dial := func(network, addr string) (net.Conn, error) {
		return nil, fmt.Errorf("dial %s", addr)
	}
	base := &http.Client{Transport: &http.Transport{Dial: dial, ResponseHeaderTimeout: time.Second}}
	got := ClientForProvision(base)
	tr, ok := got.Transport.(*http.Transport)
	if !ok {
		t.Fatalf("transport %T", got.Transport)
	}
	if tr.ResponseHeaderTimeout != ProvisionHeaderTimeout {
		t.Fatalf("header timeout %s", tr.ResponseHeaderTimeout)
	}
	_, err := tr.Dial("tcp", "controller.discoverd:80")
	if err == nil || !strings.Contains(err.Error(), "controller.discoverd") {
		t.Fatalf("dial %v", err)
	}
}

func TestProvisionClientWaitsForDatabaseBoot(t *testing.T) {
	if ProvisionClient.Timeout != 0 {
		t.Fatalf("ProvisionClient.Timeout=%s", ProvisionClient.Timeout)
	}
	tr, ok := ProvisionClient.Transport.(*http.Transport)
	if !ok {
		t.Fatalf("ProvisionClient.Transport is %T", ProvisionClient.Transport)
	}
	if tr.ResponseHeaderTimeout != ProvisionHeaderTimeout || tr.ResponseHeaderTimeout <= RetryResponseHeaderTimeout {
		t.Fatalf("header timeout %s must be %s and longer than the retry client", tr.ResponseHeaderTimeout, ProvisionHeaderTimeout)
	}
}

func TestRetryClientTimeoutWouldBreakStreams(t *testing.T) {
	// RetryClient is shared by controller SSE, logaggregator, router events,
	// and cluster attach/hijack. A total Client.Timeout would cancel those
	// streams; ResponseHeaderTimeout only bounds hung headers.
	if RetryClient.Timeout != 0 {
		t.Fatalf("do not set RetryClient.Timeout; streaming callers share this client")
	}
	if RetryResponseHeaderTimeout != 10*time.Second {
		t.Fatalf("ResponseHeaderTimeout=%s want 10s (REL-001)", RetryResponseHeaderTimeout)
	}
}

func TestForbiddenAppGrant(t *testing.T) {
	rr := httptest.NewRecorder()
	ForbiddenAppGrant(rr, "admin on the app is required")
	if rr.Code != 403 {
		t.Fatalf("status %d", rr.Code)
	}
	// the marker is a wire value between CLI and controller versions
	if !strings.Contains(rr.Body.String(), `"detail":{"hint":"app_grant"}`) {
		t.Fatalf("body %s", rr.Body.String())
	}
	var got JSONError
	if err := json.Unmarshal(rr.Body.Bytes(), &got); err != nil {
		t.Fatal(err)
	}
	if got.Code != ForbiddenErrorCode || got.Message != "admin on the app is required" || !IsAppGrantForbidden(got) {
		t.Fatalf("%+v (%s)", got, rr.Body.String())
	}
	if !IsAppGrantForbidden(fmt.Errorf("wrapped: %w", got)) {
		t.Fatal("a wrapped marked 403 is not recognised")
	}
	for _, e := range []error{
		nil,
		errors.New("x"),
		JSONError{Code: ForbiddenErrorCode, Message: "m"},
		JSONError{Code: ForbiddenErrorCode, Message: "m", Detail: json.RawMessage(`{"hint":"other"}`)},
		JSONError{Code: ForbiddenErrorCode, Message: "m", Detail: json.RawMessage(`"app_grant"`)},
		JSONError{Code: UnauthorizedErrorCode, Message: "m", Detail: json.RawMessage(`{"hint":"app_grant"}`)},
	} {
		if IsAppGrantForbidden(e) {
			t.Errorf("%#v counts as an app-grant 403", e)
		}
	}
}
