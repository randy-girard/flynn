package pluginui

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"os"

	"github.com/inconshreveable/log15"
	"github.com/randy-girard/flynn/pkg/ctxhelper"
)

// MaxDumpUpload is the largest dump file a plugin dashboard restores, the
// same as the dashboard's own request limit. A larger one is restored with
// the engine's own tools, or from a scheduled backup, which has no limit.
const MaxDumpUpload = 512 << 20

var errNoDumpFile = errors.New("the dump file is missing or empty")

// uploadFormRoom is what a form around the file may add to the body, and all
// that is kept of it in memory.
const uploadFormRoom = 1 << 20

// uploadFieldCost is what a field takes in r.Form next to its name and value.
const uploadFieldCost = 256

// ServeDump sends what dump writes as a file download while it is written: a
// plugin API serves every tenant, so it never holds a whole dump in memory.
// dump gets a context that ends when the browser leaves. An error before the
// first byte is a 502 with its text; a later one is logged and breaks the
// connection, so the browser reports a failed download instead of keeping a
// short file.
func ServeDump(w http.ResponseWriter, r *http.Request, filename string, dump func(ctx context.Context, w io.Writer) error) {
	ServeDumpOr(w, r, filename, func(err error) { http.Error(w, err.Error(), http.StatusBadGateway) }, dump)
}

// ServeDumpOr is ServeDump with fail as the answer to an error before the first
// byte, for a form of a plugin page (see FromPage), which gets its page again.
func ServeDumpOr(w http.ResponseWriter, r *http.Request, filename string, fail func(err error), dump func(ctx context.Context, w io.Writer) error) {
	d := &downloadWriter{w: w, filename: filename}
	err := dump(r.Context(), d)
	if err == nil {
		d.start()
		return
	}
	if d.started {
		// net/http does not log this panic.
		logger, ok := ctxhelper.LoggerFromContext(r.Context())
		// httphelper keeps the logger of a request on its ResponseWriter.
		if c, isCtx := w.(interface{ Context() context.Context }); isCtx && !ok {
			logger, ok = ctxhelper.LoggerFromContext(c.Context())
		}
		if !ok {
			logger = log15.New()
		}
		if r.Context().Err() != nil {
			logger.Info("the browser left a dump download", "file", filename, "err", err)
		} else {
			logger.Error("the dump failed after its download started", "file", filename, "err", err)
		}
		panic(http.ErrAbortHandler)
	}
	fail(err)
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

// storageError is an upload that this server could not store.
type storageError struct{ err error }

func (e *storageError) Error() string {
	err := e.err
	var pe *fs.PathError
	if errors.As(err, &pe) {
		err = pe.Err // without the path
	}
	return "the server cannot store the upload: " + err.Error()
}

func (e *storageError) Unwrap() error { return e.err }

// UploadErrorCode is the status for a ReadDumpUpload error: 413 for one that is
// too large, 500 for one the server could not store, else 400.
func UploadErrorCode(err error) int {
	var large *UploadTooLargeError
	var storage *storageError
	switch {
	case errors.As(err, &large):
		return http.StatusRequestEntityTooLarge
	case errors.As(err, &storage):
		return http.StatusInternalServerError
	}
	return http.StatusBadRequest
}

// WriteUploadError answers a ReadDumpUpload error with UploadErrorCode.
func WriteUploadError(w http.ResponseWriter, err error) {
	http.Error(w, err.Error(), UploadErrorCode(err))
}

// DumpUpload is an uploaded dump in a temporary file, at its start. Closing
// it deletes the file.
type DumpUpload struct {
	*os.File
	Size int64
}

func (f *DumpUpload) Close() error {
	err := f.File.Close()
	if rerr := os.Remove(f.File.Name()); err == nil {
		err = rerr
	}
	return err
}

// ReadDumpUpload stores the uploaded dump in a temporary file and returns it.
// The dump is the "file" or "dump" part of a multipart form, or the whole
// body of any other request. It is read to its end first: a restore must not
// start on an upload that turns out to be cut short or larger than max bytes.
// The form of DumpForms without its file, as an older dashboard sends it, is
// refused.
// Other form fields and the query are in r.Form afterwards.
//
// A job's /tmp is in memory, so the API process needs a volume there:
// "volumes": [{"path": "/tmp", "delete_on_stop": true}].
func ReadDumpUpload(r *http.Request, max int64) (*DumpUpload, error) {
	if r == nil || r.Body == nil {
		return nil, errNoDumpFile
	}
	if r.Form == nil {
		// Not ParseForm: it would read a body that curl marked as a form.
		r.Form = r.URL.Query()
	}
	mr, err := r.MultipartReader()
	if errors.Is(err, http.ErrNotMultipart) {
		if r.URL.Query().Has(fromPage) {
			return nil, errNoDumpFile
		}
		if r.ContentLength > max {
			return nil, &UploadTooLargeError{Max: max}
		}
		return spoolUpload(r.Body, max)
	}
	if err != nil {
		return nil, err
	}
	// Older dashboards send the file twice, as "file" and as "dump".
	if r.ContentLength > 2*max+uploadFormRoom {
		return nil, &UploadTooLargeError{Max: max}
	}
	var f *DumpUpload
	fail := func(err error) (*DumpUpload, error) {
		if f != nil {
			f.Close()
		}
		return nil, err
	}
	room := int64(uploadFormRoom) // for all other fields together
	for {
		part, err := mr.NextPart()
		if err == io.EOF {
			break
		}
		if err != nil {
			return fail(fmt.Errorf("read the upload: %w", err))
		}
		name := part.FormName()
		if part.FileName() != "" {
			if f == nil && (name == "file" || name == "dump") {
				if f, err = spoolUpload(part, max); err != nil {
					return nil, err
				}
			}
			continue // NextPart skips the rest of this one.
		}
		v, err := io.ReadAll(io.LimitReader(part, room+1))
		if err != nil {
			return fail(fmt.Errorf("read the upload: %w", err))
		}
		if room -= int64(len(v) + len(name) + uploadFieldCost); room < 0 {
			return fail(errors.New("the form around the dump file is too large"))
		}
		r.Form.Add(name, string(v))
	}
	if f == nil {
		return nil, errNoDumpFile
	}
	return f, nil
}

func spoolUpload(src io.Reader, max int64) (*DumpUpload, error) {
	tmp, err := os.CreateTemp("", "flynn-dump-upload-")
	if err != nil {
		return nil, &storageError{err}
	}
	f := &DumpUpload{File: tmp}
	f.Size, err = io.Copy(tmp, io.LimitReader(src, max+1))
	var disk *fs.PathError
	switch {
	case errors.As(err, &disk):
		err = &storageError{err}
	case err != nil:
		err = fmt.Errorf("read the upload: %w", err)
	case f.Size > max:
		err = &UploadTooLargeError{Max: max}
	case f.Size == 0:
		err = errNoDumpFile
	default:
		if _, serr := tmp.Seek(0, io.SeekStart); serr != nil {
			err = &storageError{serr}
		}
	}
	if err != nil {
		f.Close()
		return nil, err
	}
	return f, nil
}
