package pluginui

import (
	"context"
	"errors"
	"fmt"
	"io"
	"mime/multipart"
	"net/http"
	"os"
)

// MaxDumpUpload is the largest dump file a plugin dashboard restores, the
// same as the dashboard's own request limit. A larger one is restored with
// the engine's own tools, or from a scheduled backup, which has no limit.
const MaxDumpUpload = 512 << 20

var errNoDumpFile = errors.New("missing dump file")

// uploadFormRoom is what a form around the file may add to the body.
const uploadFormRoom = 1 << 20

// ServeDump sends what dump writes as a file download while it is written: a
// plugin API serves every tenant, so it never holds a whole dump in memory.
// dump gets a context that ends when the browser leaves. An error before the
// first byte is a 502 with its text; a later one breaks the connection, so
// the browser reports a failed download instead of keeping a short file.
func ServeDump(w http.ResponseWriter, r *http.Request, filename string, dump func(ctx context.Context, w io.Writer) error) {
	d := &downloadWriter{w: w, filename: filename}
	err := dump(r.Context(), d)
	if err == nil {
		d.start()
		return
	}
	if d.started {
		panic(http.ErrAbortHandler)
	}
	http.Error(w, err.Error(), http.StatusBadGateway)
}

type downloadWriter struct {
	w        http.ResponseWriter
	filename string
	started  bool
}

func (d *downloadWriter) start() {
	if d.started {
		return
	}
	d.started = true
	h := d.w.Header()
	h.Set("Content-Type", "application/octet-stream")
	h.Set("Content-Disposition", fmt.Sprintf("attachment; filename=%q", d.filename))
	d.w.WriteHeader(http.StatusOK)
}

func (d *downloadWriter) Write(p []byte) (int, error) {
	if len(p) == 0 {
		return 0, nil
	}
	d.start()
	n, err := d.w.Write(p)
	if f, ok := d.w.(http.Flusher); ok && err == nil {
		f.Flush()
	}
	return n, err
}

// UploadTooLargeError is an upload over the limit.
type UploadTooLargeError struct{ Max int64 }

func (e *UploadTooLargeError) Error() string {
	return fmt.Sprintf("the dump file is larger than %s; nothing was restored", byteCount(e.Max))
}

func byteCount(n int64) string {
	switch {
	case n >= 1<<30 && n%(1<<30) == 0:
		return fmt.Sprintf("%d GiB", n>>30)
	case n >= 1<<20 && n%(1<<20) == 0:
		return fmt.Sprintf("%d MiB", n>>20)
	}
	return fmt.Sprintf("%d bytes", n)
}

// WriteUploadError answers a ReadDumpUpload error: 413 for one that is too
// large, else 400.
func WriteUploadError(w http.ResponseWriter, err error) {
	code := http.StatusBadRequest
	var large *UploadTooLargeError
	if errors.As(err, &large) {
		code = http.StatusRequestEntityTooLarge
	}
	http.Error(w, err.Error(), code)
}

// ReadDumpUpload stores the uploaded dump in a temporary file and returns it.
// The file is the "file" or "dump" part of a form, or the whole body. It is
// read to its end first: a restore must not start on an upload that turns out
// to be cut short or larger than max bytes. Closing the file deletes it. Other
// form fields are in r.Form afterwards.
func ReadDumpUpload(r *http.Request, max int64) (io.ReadCloser, error) {
	if r == nil || r.Body == nil {
		return nil, errNoDumpFile
	}
	if err := r.ParseForm(); err != nil {
		return nil, err
	}
	mr, err := r.MultipartReader()
	form := !errors.Is(err, http.ErrNotMultipart)
	if err != nil && form {
		return nil, err
	}
	limit := max
	if form {
		limit += uploadFormRoom
	}
	if r.ContentLength > limit {
		return nil, &UploadTooLargeError{Max: max}
	}
	if !form {
		return spoolUpload(r.Body, max)
	}
	var f io.ReadCloser
	fail := func(err error) (io.ReadCloser, error) {
		if f != nil {
			f.Close()
		}
		return nil, err
	}
	for {
		part, err := mr.NextPart()
		if err == io.EOF {
			break
		}
		if err != nil {
			return fail(fmt.Errorf("read the upload: %w", err))
		}
		if err := readPart(r, part, &f, max); err != nil {
			return fail(err)
		}
	}
	if f == nil {
		return nil, errNoDumpFile
	}
	return f, nil
}

func readPart(r *http.Request, part *multipart.Part, f *io.ReadCloser, max int64) error {
	defer part.Close()
	name := part.FormName()
	if part.FileName() != "" && (name == "file" || name == "dump") && *f == nil {
		up, err := spoolUpload(part, max)
		if err != nil {
			return err
		}
		*f = up
		return nil
	}
	v, err := io.ReadAll(io.LimitReader(part, 64<<10))
	if err != nil {
		return fmt.Errorf("read the upload: %w", err)
	}
	if part.FileName() == "" {
		r.Form.Add(name, string(v))
	}
	return nil
}

func spoolUpload(src io.Reader, max int64) (io.ReadCloser, error) {
	tmp, err := os.CreateTemp("", "flynn-dump-upload-")
	if err != nil {
		return nil, err
	}
	f := &uploadFile{tmp}
	n, err := io.Copy(tmp, io.LimitReader(src, max+1))
	switch {
	case err != nil:
		err = fmt.Errorf("read the upload: %w", err)
	case n > max:
		err = &UploadTooLargeError{Max: max}
	case n == 0:
		err = errNoDumpFile
	default:
		_, err = tmp.Seek(0, io.SeekStart)
	}
	if err != nil {
		f.Close()
		return nil, err
	}
	return f, nil
}

type uploadFile struct{ *os.File }

func (f *uploadFile) Close() error {
	err := f.File.Close()
	if rerr := os.Remove(f.File.Name()); err == nil {
		err = rerr
	}
	return err
}
