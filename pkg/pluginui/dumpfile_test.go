package pluginui

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/inconshreveable/log15"
	"github.com/randy-girard/flynn/pkg/ctxhelper"
	"github.com/randy-girard/flynn/pkg/httphelper"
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

// The answer to a form of a plugin page is that page with the reason (NEW-159).
func TestServeDumpOrGivesAnEarlyErrorToThePage(t *testing.T) {
	var told []string
	serve := func(dump func(context.Context, io.Writer) error) *httptest.ResponseRecorder {
		rec := httptest.NewRecorder()
		defer func() {
			if p := recover(); p != nil && p != http.ErrAbortHandler {
				panic(p)
			}
		}()
		ServeDumpOr(rec, httptest.NewRequest(http.MethodPost, "/", nil), "x.sql", func(err error) {
			told = append(told, err.Error())
			_, _ = io.WriteString(rec, "<h1>Backup</h1>")
		}, dump)
		return rec
	}
	rec := serve(func(context.Context, io.Writer) error { return errors.New("no such database") })
	if rec.Body.String() != "<h1>Backup</h1>" || rec.Header().Get("Content-Disposition") != "" || len(told) != 1 || told[0] != "no such database" {
		t.Fatalf("%v %s, told %q", rec.Header(), rec.Body, told)
	}
	serve(func(_ context.Context, w io.Writer) error {
		_, _ = io.WriteString(w, "-- dump")
		return errors.New("connection lost")
	})
	if rec := serve(func(context.Context, io.Writer) error { return nil }); rec.Body.String() != "" || rec.Header().Get("Content-Disposition") == "" {
		t.Fatalf("an empty dump: %v %s", rec.Header(), rec.Body)
	}
	if len(told) != 1 {
		t.Fatalf("a page after the first byte of the file: %q", told)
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

// The browser sees only a broken download, so the reason must be logged, with
// the request's own logger: httphelper keeps that on its ResponseWriter.
func TestServeDumpLogsALateError(t *testing.T) {
	late := func(t *testing.T, gone bool) (lines []string) {
		logger := log15.New("req_id", "r1")
		logger.SetHandler(log15.FuncHandler(func(r *log15.Record) error {
			lines = append(lines, fmt.Sprint(r.Lvl, " ", r.Msg, r.Ctx))
			return nil
		}))
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		r := httptest.NewRequest("POST", "/dump", nil).WithContext(ctx)
		w := httphelper.NewResponseWriter(httptest.NewRecorder(), ctxhelper.NewContextLogger(context.Background(), logger))
		defer func() {
			if recover() != http.ErrAbortHandler {
				t.Error("the download was not broken")
			}
		}()
		ServeDump(w, r, "x.sql", func(_ context.Context, w io.Writer) error {
			_, _ = io.WriteString(w, "CREATE")
			if gone {
				cancel()
			}
			return errors.New("MEMORY_LIMIT_EXCEEDED")
		})
		return nil
	}
	t.Run("the dump failed", func(t *testing.T) {
		lines := late(t, false)
		if len(lines) != 1 || !strings.HasPrefix(lines[0], "eror") || !strings.Contains(lines[0], "MEMORY_LIMIT_EXCEEDED") || !strings.Contains(lines[0], "x.sql") || !strings.Contains(lines[0], "r1") {
			t.Errorf("log %q", lines)
		}
	})
	t.Run("the browser left", func(t *testing.T) {
		if lines := late(t, true); len(lines) != 1 || !strings.HasPrefix(lines[0], "info") {
			t.Errorf("log %q", lines)
		}
	})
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

// uploadTwice is what the dashboard's restore page sent before it was fixed.
func uploadTwice(t *testing.T, content string) *http.Request {
	t.Helper()
	var b bytes.Buffer
	w := multipart.NewWriter(&b)
	for _, field := range []string{"file", "dump"} {
		f, err := w.CreateFormFile(field, "x.dump")
		if err != nil {
			t.Fatal(err)
		}
		_, _ = io.WriteString(f, content)
	}
	w.Close()
	r := httptest.NewRequest("POST", "/restore", &b)
	r.Header.Set("Content-Type", w.FormDataContentType())
	return r
}

func TestReadDumpUpload(t *testing.T) {
	t.Setenv("TMPDIR", t.TempDir())
	raw := httptest.NewRequest("POST", "/restore", strings.NewReader("PGDMP"))
	// curl --data-binary @file sends this type.
	curl := httptest.NewRequest("POST", "/restore?tab=backup", strings.NewReader("a;b%%"))
	curl.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	f, err := ReadDumpUpload(curl, 5)
	if err != nil {
		t.Fatal(err)
	}
	if got, err := io.ReadAll(f); err != nil || string(got) != "a;b%%" || curl.FormValue("tab") != "backup" {
		t.Fatalf("%q %v %v", got, err, curl.Form)
	}
	f.Close()
	for name, r := range map[string]*http.Request{
		"file part":  upload(t, "file", "PGDMP", map[string]string{"instance": "mysql-a-1"}),
		"dump part":  upload(t, "dump", "PGDMP", nil),
		"sent twice": uploadTwice(t, "PGDMP"),
		"raw body":   raw,
	} {
		f, err := ReadDumpUpload(r, 5)
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		got, err := io.ReadAll(f)
		if err != nil || string(got) != "PGDMP" {
			t.Fatalf("%s: %q %v", name, got, err)
		}
		if fi, err := f.Stat(); err != nil || fi.Size() != 5 || f.Size != 5 {
			t.Fatalf("%s: size %d", name, f.Size)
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
// before it is written to disk. Dashboards sent it under both part names.
func TestReadDumpUploadRefusesByContentLength(t *testing.T) {
	for name, r := range map[string]*http.Request{
		"raw body": {Method: "POST", Header: http.Header{}, ContentLength: 6},
		"form": {Method: "POST", Header: http.Header{"Content-Type": {"multipart/form-data; boundary=x"}},
			ContentLength: 2*5 + uploadFormRoom + 1},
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
	// The form of DumpForms from a dashboard that does not send the file: the body is no dump.
	form := httptest.NewRequest("POST", "/restore?from_page=1", strings.NewReader("app_id=a"))
	form.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	for name, r := range map[string]*http.Request{
		"no file part":     upload(t, "other", "x", nil),
		"empty body":       httptest.NewRequest("POST", "/restore", nil),
		"empty file":       upload(t, "file", "", nil),
		"upload cut short": cut,
		"form, no file":    form,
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

// fieldBody is a form of n fields of 64 KiB, without its end.
type fieldBody struct {
	n   int
	cur io.Reader
}

func (b *fieldBody) Read(p []byte) (int, error) {
	for {
		if b.cur != nil {
			if n, _ := b.cur.Read(p); n > 0 {
				return n, nil
			}
		}
		if b.n == 0 {
			return 0, io.EOF
		}
		b.n--
		b.cur = strings.NewReader("--x\r\nContent-Disposition: form-data; name=\"a\"\r\n\r\n" + strings.Repeat("y", 64<<10) + "\r\n")
	}
}

// DATA-16: only the file may be large; the other fields stay in memory.
func TestReadDumpUploadBoundsTheOtherFields(t *testing.T) {
	t.Setenv("TMPDIR", t.TempDir())
	body := &fieldBody{n: 1000}
	r := httptest.NewRequest("POST", "/restore", body)
	r.Header.Set("Content-Type", "multipart/form-data; boundary=x")
	r.ContentLength = -1
	if _, err := ReadDumpUpload(r, 1<<30); err == nil || !strings.Contains(err.Error(), "form") {
		t.Fatalf("err %v", err)
	}
	if body.n < 900 {
		t.Fatalf("read %d fields of 64 KiB", 1000-body.n)
	}
}

// Names stay in r.Form too, also those of empty fields.
func TestReadDumpUploadBoundsTheFieldNames(t *testing.T) {
	t.Setenv("TMPDIR", t.TempDir())
	for _, c := range []struct{ fields, name int }{{40, 1 << 16}, {10000, 8}} {
		fields := map[string]string{}
		for i := range c.fields {
			fields[fmt.Sprintf("%0*d", c.name, i)] = ""
		}
		if _, err := ReadDumpUpload(upload(t, "file", "PGDMP", fields), 5<<20); err == nil || !strings.Contains(err.Error(), "form") {
			t.Errorf("%d fields with names of %d bytes: %v", c.fields, c.name, err)
		}
	}
}

func TestReadDumpUploadLeavesNoFileAfterABrokenForm(t *testing.T) {
	t.Setenv("TMPDIR", t.TempDir())
	whole := upload(t, "file", "PGDMP", nil)
	body, _ := io.ReadAll(whole.Body)
	boundary := body[:bytes.IndexByte(body, '\r')]
	// The file is complete, the part after it is not.
	broken := append(bytes.TrimSuffix(body, []byte("--\r\n")), "\r\nContent-Disposition: form-data; name=\"instance\"\r\n\r\nmy"...)
	if !bytes.HasPrefix(broken, boundary) {
		t.Fatal("bad fixture")
	}
	whole.Body = io.NopCloser(bytes.NewReader(broken))
	whole.ContentLength = -1
	if _, err := ReadDumpUpload(whole, 1<<20); err == nil {
		t.Fatal("accepted a form that was cut short")
	}
	if left, _ := os.ReadDir(os.TempDir()); len(left) != 0 {
		t.Fatalf("temporary files left behind: %v", left)
	}
}

// A full or read-only disk is not the browser's fault, and its path is not
// the browser's business.
func TestReadDumpUploadStorageError(t *testing.T) {
	dir := t.TempDir() + "/gone"
	t.Setenv("TMPDIR", dir)
	_, err := ReadDumpUpload(httptest.NewRequest("POST", "/restore", strings.NewReader("PGDMP")), 5)
	w := httptest.NewRecorder()
	WriteUploadError(w, err)
	if w.Code != http.StatusInternalServerError || strings.Contains(w.Body.String(), dir) || !strings.Contains(w.Body.String(), "no such file") {
		t.Fatalf("%d %s", w.Code, w.Body)
	}
}
