package pluginui

import (
	"bytes"
	"context"
	"errors"
	"io"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"strings"
	"testing"
	"time"
)

func dumpServer(t *testing.T, dump func(context.Context, io.Writer) error) *httptest.Server {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		ServeDump(w, r, "postgres.dump", dump)
	}))
	t.Cleanup(srv.Close)
	return srv
}

// DATA-16: dumps were built in memory before the first byte was sent.
func TestServeDumpStreams(t *testing.T) {
	more := make(chan struct{})
	srv := dumpServer(t, func(_ context.Context, w io.Writer) error {
		if _, err := io.WriteString(w, "first"); err != nil {
			return err
		}
		<-more
		_, err := io.WriteString(w, "second")
		return err
	})
	defer func() {
		select {
		case <-more:
		default:
			close(more)
		}
	}()
	c := &http.Client{Timeout: 10 * time.Second}
	res, err := c.Post(srv.URL, "", nil)
	if err != nil {
		t.Fatalf("no response before the dump ended: %v", err)
	}
	defer res.Body.Close()
	buf := make([]byte, 5)
	if _, err := io.ReadFull(res.Body, buf); err != nil || string(buf) != "first" {
		t.Fatalf("read %q, %v", buf, err)
	}
	close(more)
	rest, err := io.ReadAll(res.Body)
	if err != nil || string(rest) != "second" {
		t.Fatalf("rest %q, %v", rest, err)
	}
	if res.Header.Get("Content-Disposition") != `attachment; filename="postgres.dump"` || res.Header.Get("Content-Type") != "application/octet-stream" {
		t.Fatalf("headers %v", res.Header)
	}
}

func TestServeDumpReportsAnErrorBeforeTheFirstByte(t *testing.T) {
	srv := dumpServer(t, func(context.Context, io.Writer) error { return errors.New("pg_dump: no such database") })
	res, err := http.Post(srv.URL, "", nil)
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	body, _ := io.ReadAll(res.Body)
	if res.StatusCode != http.StatusBadGateway || !strings.Contains(string(body), "no such database") || res.Header.Get("Content-Disposition") != "" {
		t.Fatalf("status %d body %q headers %v", res.StatusCode, body, res.Header)
	}
}

// A dump cut short must not look like a finished download.
func TestServeDumpBreaksTheDownloadOnALateError(t *testing.T) {
	srv := dumpServer(t, func(_ context.Context, w io.Writer) error {
		_, _ = w.Write(bytes.Repeat([]byte("x"), 1<<16))
		return errors.New("connection lost")
	})
	res, err := http.Post(srv.URL, "", nil)
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	if n, err := io.Copy(io.Discard, res.Body); err == nil {
		t.Fatalf("a failed dump was delivered as a complete file of %d bytes", n)
	}
}

func TestServeDumpStopsWhenTheBrowserLeaves(t *testing.T) {
	stopped := make(chan error, 1)
	srv := dumpServer(t, func(ctx context.Context, w io.Writer) error {
		_, _ = io.WriteString(w, "x")
		select {
		case <-ctx.Done():
			stopped <- nil
		case <-time.After(10 * time.Second):
			stopped <- errors.New("the dump kept running")
		}
		return ctx.Err()
	})
	ctx, cancel := context.WithCancel(context.Background())
	req, _ := http.NewRequestWithContext(ctx, "POST", srv.URL, nil)
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	cancel()
	res.Body.Close()
	if err := <-stopped; err != nil {
		t.Fatal(err)
	}
}

func upload(t *testing.T, field, content string, fields map[string]string) *http.Request {
	t.Helper()
	var b bytes.Buffer
	w := multipart.NewWriter(&b)
	for k, v := range fields {
		if err := w.WriteField(k, v); err != nil {
			t.Fatal(err)
		}
	}
	f, err := w.CreateFormFile(field, "x.dump")
	if err != nil {
		t.Fatal(err)
	}
	_, _ = io.WriteString(f, content)
	w.Close()
	r := httptest.NewRequest("POST", "/restore?tab=backup", &b)
	r.Header.Set("Content-Type", w.FormDataContentType())
	return r
}

func TestReadDumpUpload(t *testing.T) {
	t.Setenv("TMPDIR", t.TempDir())
	raw := httptest.NewRequest("POST", "/restore", strings.NewReader("PGDMP"))
	for name, r := range map[string]*http.Request{
		"file part": upload(t, "file", "PGDMP", map[string]string{"instance": "mysql-a-1"}),
		"dump part": upload(t, "dump", "PGDMP", nil),
		"raw body":  raw,
	} {
		f, err := ReadDumpUpload(r, 5)
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		got, err := io.ReadAll(f)
		if err != nil || string(got) != "PGDMP" {
			t.Fatalf("%s: %q %v", name, got, err)
		}
		if name == "file part" && (r.FormValue("instance") != "mysql-a-1" || r.FormValue("tab") != "backup") {
			t.Fatalf("form values lost: %v", r.Form)
		}
		if err := f.Close(); err != nil {
			t.Fatal(err)
		}
	}
	left, _ := os.ReadDir(os.TempDir())
	if len(left) != 0 {
		t.Fatalf("temporary files left behind: %v", left)
	}
}

// DATA-16: an oversize upload was cut and restored as if it were complete.
func TestReadDumpUploadRejectsOversizeBody(t *testing.T) {
	t.Setenv("TMPDIR", t.TempDir())
	chunked := httptest.NewRequest("POST", "/restore", io.MultiReader(strings.NewReader("123456")))
	chunked.ContentLength = -1
	for name, r := range map[string]*http.Request{
		"raw body":           httptest.NewRequest("POST", "/restore", strings.NewReader("123456")),
		"no content length":  chunked,
		"file part":          upload(t, "file", "123456", nil),
		"file after a field": upload(t, "file", "123456", map[string]string{"instance": "a"}),
	} {
		f, err := ReadDumpUpload(r, 5)
		if err == nil {
			f.Close()
			t.Fatalf("%s: accepted", name)
		}
		w := httptest.NewRecorder()
		WriteUploadError(w, err)
		if w.Code != http.StatusRequestEntityTooLarge || !strings.Contains(w.Body.String(), "5 bytes") {
			t.Fatalf("%s: %d %s", name, w.Code, w.Body)
		}
	}
	left, _ := os.ReadDir(os.TempDir())
	if len(left) != 0 {
		t.Fatalf("temporary files left behind: %v", left)
	}
}

type unreadBody struct{ t *testing.T }

func (b unreadBody) Read([]byte) (int, error) {
	b.t.Error("read a body whose length is over the limit")
	return 0, io.EOF
}

// The browser says how long the body is: a file over the limit is refused
// before it is written to disk.
func TestReadDumpUploadRefusesByContentLength(t *testing.T) {
	for name, r := range map[string]*http.Request{
		"raw body": {Method: "POST", Header: http.Header{}, ContentLength: 6},
		"form": {Method: "POST", Header: http.Header{"Content-Type": {"multipart/form-data; boundary=x"}},
			ContentLength: 6 + uploadFormRoom},
	} {
		r.URL = &url.URL{Path: "/restore"}
		r.Body = io.NopCloser(unreadBody{t})
		_, err := ReadDumpUpload(r, 5)
		var large *UploadTooLargeError
		if !errors.As(err, &large) {
			t.Errorf("%s: %v", name, err)
		}
	}
}

func TestReadDumpUploadRefusesNoOrAnIncompleteFile(t *testing.T) {
	t.Setenv("TMPDIR", t.TempDir())
	cut := upload(t, "file", strings.Repeat("x", 4096), nil)
	body, _ := io.ReadAll(cut.Body)
	cut.Body = io.NopCloser(bytes.NewReader(body[:len(body)/2]))
	for name, r := range map[string]*http.Request{
		"no file part":     upload(t, "other", "x", nil),
		"empty body":       httptest.NewRequest("POST", "/restore", nil),
		"empty file":       upload(t, "file", "", nil),
		"upload cut short": cut,
	} {
		f, err := ReadDumpUpload(r, 1<<20)
		if err == nil {
			f.Close()
			t.Fatalf("%s: accepted", name)
		}
		w := httptest.NewRecorder()
		WriteUploadError(w, err)
		if w.Code != http.StatusBadRequest {
			t.Fatalf("%s: %d %s", name, w.Code, w.Body)
		}
	}
}
