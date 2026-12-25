package backend

import (
	"errors"
	"io"
	"strings"
	"sync"

	"github.com/jackc/pgx"
	"github.com/randy-girard/flynn/pkg/postgres"
)

var Postgres Backend = pg{}

type pg struct{}

func (pg) Name() string { return "postgres" }

// pgChunkSize is how much of a body the Postgres backend buffers before it
// writes it to the large object.
const pgChunkSize = 1 << 20

// Put writes r to the large object info.Oid in chunks. Each chunk is one
// lo_put statement in its own implicit transaction, so no transaction or pool
// connection is held while r (a client's body) is read. The object is not
// visible to readers until the caller commits a files row that names it.
func (p pg) Put(db *postgres.DB, info FileInfo, r io.Reader) error {
	if info.Oid == nil {
		return errors.New("blobstore: postgres put without a large object")
	}
	buf := make([]byte, pgChunkSize)
	var off int64
	for {
		n, err := io.ReadFull(r, buf)
		if n > 0 {
			if err := db.Exec("SELECT lo_put($1, $2, $3)", *info.Oid, off, buf[:n]); err != nil {
				return err
			}
			off += int64(n)
		}
		if err == io.EOF || err == io.ErrUnexpectedEOF {
			return nil
		}
		if err != nil {
			return err
		}
	}
}

// putTx writes r to a new large object for the row info.ID inside tx. Copy
// uses it: its source is already stored, not a client's body.
func (p pg) putTx(tx *postgres.DBTx, info FileInfo, r io.Reader) error {
	if err := tx.QueryRow("UPDATE files SET file_oid = lo_create(0) WHERE file_id = $1 RETURNING file_oid", info.ID).Scan(&info.Oid); err != nil {
		return err
	}
	lo, err := tx.LargeObjects()
	if err != nil {
		return err
	}
	obj, err := lo.Open(*info.Oid, pgx.LargeObjectModeWrite)
	if err != nil {
		return err
	}
	_, err = io.Copy(obj, r)
	return err
}

func (p pg) Copy(tx *postgres.DBTx, dst, src FileInfo) error {
	srcFile, err := p.Open(tx, src, false)
	if err != nil {
		return err
	}
	defer srcFile.Close()
	return p.putTx(tx, dst, srcFile)
}

// NewLargeObjectReader reads size bytes of the large object oid with lo_get,
// one chunk per statement, so it holds no transaction between reads. An
// append reads the old data with it while the new body arrives.
func NewLargeObjectReader(db *postgres.DB, oid pgx.Oid, size int64) io.Reader {
	return &loReader{db: db, oid: oid, size: size}
}

type loReader struct {
	db   *postgres.DB
	oid  pgx.Oid
	off  int64
	size int64
}

func (l *loReader) Read(p []byte) (int, error) {
	if l.off >= l.size {
		return 0, io.EOF
	}
	n := int64(len(p))
	if n > pgChunkSize {
		n = pgChunkSize
	}
	if rest := l.size - l.off; n > rest {
		n = rest
	}
	chunk, err := loGet(l.db, l.oid, l.off, int(n))
	if err != nil {
		return 0, err
	}
	if len(chunk) == 0 {
		return 0, io.ErrUnexpectedEOF
	}
	l.off += int64(len(chunk))
	return copy(p, chunk), nil
}

// loStreamChunk is the most a download stream fetches with one statement,
// and so what one open download holds in memory. loStreamFirst is what it
// fetches after a seek; sequential reads double that up to loStreamChunk,
// so a request for many small ranges does not fetch a full chunk for each.
const (
	loStreamChunk = 256 << 10
	loStreamFirst = 16 << 10
)

// NewLargeObjectStream is a seekable read of the size bytes of the large
// object oid, for a download. Like NewLargeObjectReader it reads with one
// lo_get statement per chunk and holds no transaction and no pool connection
// between them, so a client that reads slowly, or not at all, keeps nothing
// of the database busy (EDGE-71).
//
// Nothing pins the object: the caller relies on the large object of a
// replaced or deleted row staying until FileRepo.SweepDeletedObjects unlinks
// it. A read after that fails. (Postgres hands out an oid again only after
// its counter wrapped; a stream that outlives both the sweep and a wrap
// could read the object that got its oid.)
//
// The stream is safe for a Close that runs while a Read is in flight:
// http.ServeContent reads a multi-range body in a goroutine it does not
// wait for when the client goes away.
func NewLargeObjectStream(db *postgres.DB, oid pgx.Oid, size int64) FileStream {
	return &loStream{db: db, oid: oid, size: size}
}

type loStream struct {
	db   *postgres.DB
	oid  pgx.Oid
	size int64

	mu     sync.Mutex
	closed bool
	// off is the position of the next Read.
	off int64
	// buf holds fetched bytes of the object starting at bufOff.
	buf    []byte
	bufOff int64
	// next is the size of the next fetch.
	next int
}

// ErrStreamClosed is returned by a read of a closed stream.
var ErrStreamClosed = errors.New("blobstore: read of a closed stream")

func (l *loStream) Read(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.closed {
		return 0, ErrStreamClosed
	}
	if len(p) == 0 {
		return 0, nil
	}
	if l.off >= l.size {
		return 0, io.EOF
	}
	if l.off < l.bufOff || l.off >= l.bufOff+int64(len(l.buf)) {
		n := l.next
		if n < loStreamFirst {
			n = loStreamFirst
		}
		if n > loStreamChunk {
			n = loStreamChunk
		}
		l.next = n * 2
		if rest := l.size - l.off; int64(n) > rest {
			n = int(rest)
		}
		chunk, err := loGet(l.db, l.oid, l.off, n)
		if err != nil {
			return 0, err
		}
		if len(chunk) == 0 {
			// the object is shorter than its row says
			return 0, io.ErrUnexpectedEOF
		}
		l.buf, l.bufOff = chunk, l.off
	}
	n := copy(p, l.buf[l.off-l.bufOff:])
	l.off += int64(n)
	return n, nil
}

func (l *loStream) Seek(offset int64, whence int) (int64, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	var abs int64
	switch whence {
	case io.SeekStart:
		abs = offset
	case io.SeekCurrent:
		abs = l.off + offset
	case io.SeekEnd:
		abs = l.size + offset
	default:
		return 0, errors.New("blobstore: invalid whence")
	}
	if abs < 0 {
		return 0, errors.New("blobstore: negative position")
	}
	if abs != l.off {
		// fetched bytes are kept: the new position may be among them
		l.off, l.next = abs, 0
	}
	return abs, nil
}

func (l *loStream) Close() error {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.closed, l.buf = true, nil
	return nil
}

// readAttempts is how often one read is tried: once for every connection
// the pool can hold, which may all be dead after a Postgres restart, and
// then a few on connections dialled since.
const readAttempts = postgres.MaxPoolConnections + 3

// loGet reads n bytes of the large object at off with one statement. It is
// a read that can be repeated, so it is tried again when the connection
// failed (a pooled connection that died with a Postgres restart or
// failover, or one that Postgres closed mid-statement); an answer from
// Postgres, such as a missing object, is final.
func loGet(db *postgres.DB, oid pgx.Oid, off int64, n int) ([]byte, error) {
	var chunk []byte
	err := RetryRead(func() error {
		chunk = nil
		if err := db.QueryRow("SELECT lo_get($1, $2, $3)", oid, off, int32(n)).Scan(&chunk); err != nil {
			return err
		}
		if len(chunk) == 0 && n > 0 {
			// pgx reports a connection that died in the middle of the
			// row as a row without a value
			return errEmptyChunk
		}
		return nil
	})
	if err == errEmptyChunk {
		// every attempt: the object is shorter than its row says
		return nil, nil
	}
	return chunk, err
}

var errEmptyChunk = errors.New("blobstore: empty large object chunk")

// RetryRead runs an idempotent read up to readAttempts times while it
// fails on the connection and not with an answer from Postgres.
func RetryRead(read func() error) error {
	var err error
	for attempt := 0; attempt < readAttempts; attempt++ {
		if err = read(); err == nil || !connectionError(err) {
			return err
		}
	}
	return err
}

func connectionError(err error) bool {
	if err == errEmptyChunk {
		return true
	}
	// a busy pool was already waited for
	if err == pgx.ErrNoRows || strings.Contains(err.Error(), "Acquire connection timeout") {
		return false
	}
	var pgErr pgx.PgError
	if errors.As(err, &pgErr) {
		// Postgres closing the connection (shutdown, crash, cannot
		// connect now) is not an answer to the statement
		return pgErr.Severity == "FATAL" || strings.HasPrefix(pgErr.Code, "57P")
	}
	return true
}

// Delete takes the large object info.Oid away from the row info.ID (migrate
// calls it once the row points at its copy in another backend). The object
// is not unlinked here: a download may still be reading it (EDGE-71). It is
// handed to a new row that is already deleted, which the server's sweep
// (FileRepo.SweepDeletedObjects) unlinks after its grace like the object of
// any other deleted row.
func (p pg) Delete(tx *postgres.DBTx, info FileInfo) error {
	if info.Oid == nil {
		return nil
	}
	if err := tx.Exec(
		"INSERT INTO files (name, backend, type, file_oid, size, deleted_at) VALUES ($1, 'postgres', $2, $3, $4, now())",
		info.Name, info.Type, *info.Oid, info.Size,
	); err != nil {
		return err
	}
	return tx.Exec("UPDATE files SET file_oid = NULL WHERE file_id = $1 AND file_oid = $2", info.ID, *info.Oid)
}

func (p pg) Open(tx *postgres.DBTx, info FileInfo, txControl bool) (FileStream, error) {
	if info.Oid == nil {
		return nil, ErrNotFound
	}

	lo, err := tx.LargeObjects()
	if err != nil {
		return nil, err
	}
	obj, err := lo.Open(*info.Oid, pgx.LargeObjectModeRead)
	if err != nil {
		return nil, err
	}
	f := &pgFile{LargeObject: obj, size: info.Size}
	if txControl {
		f.tx = tx
	}
	return f, nil
}

type pgFile struct {
	*pgx.LargeObject
	size     int64
	sizeRead bool
	tx       *postgres.DBTx
}

func (f *pgFile) Close() error {
	if f.tx != nil {
		f.tx.Rollback()
	}
	return nil
}

func (f *pgFile) Seek(offset int64, whence int) (int64, error) {
	// HACK: work around ServeContent length detection, remove when fixed
	if offset == 0 && whence == io.SeekEnd {
		f.sizeRead = true
		return f.size, nil
	} else if f.sizeRead && offset == 0 && whence == io.SeekStart {
		return 0, nil
	}
	return f.LargeObject.Seek(offset, whence)
}
