package tenantbackup

import (
	"archive/tar"
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"slices"
	"strings"
)

// Stream copies a whole resource, with every database in it, through one
// stream: flynn apps:export writes it to the archive of the app, and
// apps:import loads it into the resource of the new app (EDGE-82). The plugin
// runs it in a job of the app with the login that the app has, so it reads and
// writes what the app can and nothing else.
//
// The stream is a tar: export.json with the names of the databases, the dump of
// each one in pieces, because its size is not known before it ends, and an
// entry that says that the export is complete.
type Stream struct {
	// Dump lists the databases without those of the engine itself.
	Dump DumpClient
	// Policy says which names can be created again.
	Policy Policy
	// ConnURL is the URL of the app, and Main is the database in it. A new
	// resource can have another name for it, so Import loads the first
	// database of the stream into Main.
	ConnURL, Main string
	// Login is the one that Export reads with, if the import has to know it: the
	// privileges and settings in a dump name it.
	Login string
	// Source gets the Login of the export before the first database is loaded. It is
	// empty in the export of a plugin that did not set it. Source can be nil.
	Source func(login string)
	// Check is an error if a new resource could not load the database, or if
	// its dump would leave something out. It can be nil.
	Check func(ctx context.Context, database string) error
	// Ready waits until a new instance answers.
	Ready func(context.Context) error
	// Empty is an error if the database exists and has something in it.
	Empty func(ctx context.Context, database string) error
}

const (
	streamHead = "export.json"
	streamEnd  = "complete"
	// pieceSize is how much of a dump is held in memory.
	pieceSize = 1 << 20
	// maxStreamHead is far more than the names of an instance need.
	maxStreamHead = 4 << 20
)

// streamHeader is export.json. The first database is the main one.
type streamHeader struct {
	Version   int      `json:"version"`
	Databases []string `json:"databases"`
	// Login is missing in an older export, and an older plugin ignores it.
	Login string `json:"login,omitempty"`
}

func piece(database, n int) string { return fmt.Sprintf("%d/%09d", database, n) }

// Export writes every database to w. It fails when one cannot be exported: an
// export never leaves out a database.
func (s Stream) Export(ctx context.Context, w io.Writer) error {
	all, err := s.Dump.ListDatabases(ctx, s.ConnURL)
	if err != nil {
		return fmt.Errorf("list the databases: %w", err)
	}
	if !slices.Contains(all, s.Main) {
		return fmt.Errorf("the login does not see its database %s", s.Main)
	}
	names := []string{s.Main}
	var refused []string
	slices.Sort(all)
	for _, name := range slices.Compact(all) {
		if name == s.Main {
			continue
		}
		if s.canCreate(name) != nil {
			refused = append(refused, name)
		}
		names = append(names, name)
	}
	if len(refused) > 0 {
		return fmt.Errorf("the import could not create a database with the name %q again: rename or drop it", refused)
	}
	if s.Check != nil {
		for _, name := range names {
			if err := s.Check(ctx, name); err != nil {
				return fmt.Errorf("%s: %w", name, err)
			}
		}
	}
	head, err := json.Marshal(streamHeader{Version: 1, Databases: names, Login: s.Login})
	if err != nil {
		return err
	}
	tw := tar.NewWriter(w)
	if err := writeEntry(tw, streamHead, head); err != nil {
		return err
	}
	for i, name := range names {
		pw := &pieceWriter{tw: tw, database: i}
		buf := bufio.NewWriterSize(pw, pieceSize)
		err := s.Dump.DumpDatabase(ctx, s.ConnURL, name, buf)
		if err == nil {
			err = buf.Flush()
		}
		if err == nil && pw.n == 0 {
			err = errors.New("the dump is empty")
		}
		if err != nil {
			return fmt.Errorf("%s: %w", name, err)
		}
	}
	if err := writeEntry(tw, streamEnd, nil); err != nil {
		return err
	}
	return tw.Close()
}

// canCreate is an error if Import does not create a database with this name.
func (s Stream) canCreate(name string) error {
	if s.Policy.IgnoreName(name) {
		return errors.New("it is a database of the engine")
	}
	// The rules for a name do not look at the space around it.
	if strings.TrimSpace(name) != name {
		return errors.New("it starts or ends with a space")
	}
	return errors.Join(s.Policy.ValidName(name), ValidCatalogName(name))
}

func writeEntry(tw *tar.Writer, name string, data []byte) error {
	if err := tw.WriteHeader(&tar.Header{Name: name, Mode: 0600, Size: int64(len(data))}); err != nil {
		return err
	}
	_, err := tw.Write(data)
	return err
}

// pieceWriter makes one entry of each write.
type pieceWriter struct {
	tw          *tar.Writer
	database, n int
}

func (w *pieceWriter) Write(p []byte) (int, error) {
	if len(p) == 0 {
		return 0, nil
	}
	if err := writeEntry(w.tw, piece(w.database, w.n), p); err != nil {
		return 0, err
	}
	w.n++
	return len(p), nil
}

// Import loads what Export wrote. It loads nothing unless every database is
// empty, and each one once. After an error the resource can have a part of the
// data.
func (s Stream) Import(ctx context.Context, r io.Reader) error {
	pr := &pieceReader{tr: tar.NewReader(r)}
	if err := pr.next(); err != nil || pr.head.Name != streamHead {
		return errors.New("this is not an export of a database add-on")
	}
	raw, err := io.ReadAll(io.LimitReader(pr.tr, maxStreamHead))
	if err != nil {
		return err
	}
	var head streamHeader
	if err := json.Unmarshal(raw, &head); err != nil {
		return fmt.Errorf("read %s: %w", streamHead, err)
	}
	if head.Version != 1 {
		return fmt.Errorf("the export has the format %d of a newer plugin: update the plugin", head.Version)
	}
	if len(head.Databases) == 0 {
		return errors.New("the export has no database")
	}
	names := slices.Clone(head.Databases)
	names[0] = s.Main
	for i, name := range names[1:] {
		if err := s.canCreate(name); err != nil {
			return fmt.Errorf("%q: %w", name, err)
		}
		if slices.Contains(names[:i+1], name) {
			return fmt.Errorf("the export has two databases for %q", name)
		}
	}
	if err := s.Ready(ctx); err != nil {
		return err
	}
	for _, name := range names {
		if err := s.Empty(ctx, name); err != nil {
			return fmt.Errorf("%s is not empty, and an import does not replace data: %w", name, err)
		}
	}
	if err := pr.next(); err != nil {
		return err
	}
	if s.Source != nil {
		s.Source(head.Login)
	}
	for i, name := range names {
		pr.database, pr.n = i, 0
		err := s.Dump.RestoreDatabase(ctx, s.ConnURL, name, pr)
		if err == nil {
			// The client can end before the dump does.
			_, err = io.Copy(io.Discard, pr)
		}
		if err == nil && pr.n == 0 {
			err = pr.unexpected()
		}
		if err != nil {
			return fmt.Errorf("%s: %w", name, err)
		}
	}
	if pr.head.Name != streamEnd {
		return pr.unexpected()
	}
	_, err = io.Copy(io.Discard, r)
	return err
}

// pieceReader reads the dump of one database. head is the entry that comes
// next, or that is being read.
type pieceReader struct {
	tr          *tar.Reader
	head        *tar.Header
	open        bool
	database, n int
}

// next goes to the next entry. There is one until streamEnd.
func (r *pieceReader) next() error {
	head, err := r.tr.Next()
	if err != nil {
		return fmt.Errorf("the export is cut off: %w", err)
	}
	r.head = head
	return nil
}

func (r *pieceReader) unexpected() error {
	return fmt.Errorf("unexpected entry %q in the export", r.head.Name)
}

func (r *pieceReader) Read(p []byte) (int, error) {
	for {
		if !r.open && r.head.Name != piece(r.database, r.n) {
			// Import finds out whether it is the entry that must follow.
			return 0, io.EOF
		}
		r.open = true
		n, err := r.tr.Read(p)
		if err == nil || n > 0 {
			return n, nil
		}
		if err != io.EOF {
			return 0, fmt.Errorf("the export is cut off: %w", err)
		}
		r.open = false
		r.n++
		if err := r.next(); err != nil {
			return 0, err
		}
	}
}
