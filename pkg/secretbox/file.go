package secretbox

import (
	"bytes"
	"crypto/cipher"
	"crypto/rand"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"strings"
	"sync"
)

const (
	filePrefix = "flynn-enc-file:"
	// fileKeyPrefix is the start of the id of a file key. No data key has it.
	fileKeyPrefix = "file-"
	// maxFileHeader is more than any header has.
	maxFileHeader = 1024
	// A file is sealed in chunks of this size, so that it can be written to a pipe, and
	// read without all of it in memory. The size is a part of the format.
	fileChunk       = 64 << 10
	sealedFileChunk = fileChunk + fileOverhead
	fileOverhead    = 16
)

// FileKey seals one file. Header is the first line of the file: the id of the master key, and
// Key wrapped with it.
type FileKey struct {
	Header string `json:"header"`
	Key    []byte `json:"key"`
}

// Format prints no key for every verb.
func (k FileKey) Format(s fmt.State, _ rune) { fmt.Fprint(s, "file key") }

// NewFileKey makes the key for a new file.
func NewFileKey(w Wrapper, masterKeyID string) (*FileKey, error) {
	b := make([]byte, 8+keySize)
	if _, err := rand.Read(b); err != nil {
		return nil, err
	}
	id := fileKeyPrefix + hex.EncodeToString(b[:8])
	wrapped, err := w.Wrap(FileKeyUse, masterKeyID, id, b[8:])
	if err != nil {
		return nil, err
	}
	return &FileKey{Header: filePrefix + version + ":" + masterKeyID + ":" + id + ":" + wrapped + "\n", Key: b[8:]}, nil
}

type fileHeader struct{ line, masterKeyID, id, wrapped string }

// readFileHeader returns nil for a file that is not sealed.
func readFileHeader(r io.ReaderAt) (*fileHeader, error) {
	buf := make([]byte, maxFileHeader)
	n, err := r.ReadAt(buf, 0)
	if err != nil && err != io.EOF {
		return nil, err
	}
	buf = buf[:n]
	if !bytes.HasPrefix(buf, []byte(filePrefix)) {
		return nil, nil
	}
	end := bytes.IndexByte(buf, '\n')
	parts := strings.Split(string(buf[len(filePrefix):max(end, len(filePrefix))]), ":")
	if end >= 0 && parts[0] != version {
		return nil, errors.New("the file has the format of a newer version of Flynn")
	}
	if len(parts) != 4 || !strings.HasPrefix(parts[2], fileKeyPrefix) {
		return nil, errors.New("the start of the encrypted file is not complete")
	}
	return &fileHeader{line: string(buf[:end+1]), masterKeyID: parts[1], id: parts[2], wrapped: parts[3]}, nil
}

// FileMasterKeyID is the master key that a sealed file needs, and "" for a file that is not
// sealed.
func FileMasterKeyID(r io.ReaderAt) (string, error) {
	h, err := readFileHeader(r)
	if h == nil {
		return "", err
	}
	return h.masterKeyID, nil
}

// fileNonce is the number of the chunk, and if it is the last one: no chunk can be taken out,
// moved or cut off. A file has its own key, so a nonce is there once. The key opens only with
// the header that it was made with, so the chunks need no other tie to it.
func fileNonce(n uint64, last bool) []byte {
	nonce := make([]byte, 12)
	binary.BigEndian.PutUint64(nonce[3:], n)
	if last {
		nonce[11] = 1
	}
	return nonce
}

// NewWriter seals what is written to it into w. The file is complete after Close, which does
// not close w.
func (k *FileKey) NewWriter(w io.Writer) (io.WriteCloser, error) {
	aead, err := newAEAD(k.Key)
	if err != nil {
		return nil, err
	}
	if _, err := io.WriteString(w, k.Header); err != nil {
		return nil, err
	}
	return &fileWriter{w: w, aead: aead, buf: make([]byte, 0, sealedFileChunk)}, nil
}

type fileWriter struct {
	w    io.Writer
	aead cipher.AEAD
	buf  []byte
	n    uint64
	err  error
}

func (f *fileWriter) Write(p []byte) (written int, err error) {
	for len(p) > 0 && f.err == nil {
		// A full chunk waits for more: it may be the last one.
		if len(f.buf) == fileChunk {
			f.flush(false)
			continue
		}
		n := min(len(p), fileChunk-len(f.buf))
		f.buf = append(f.buf, p[:n]...)
		p = p[n:]
		written += n
	}
	return written, f.err
}

func (f *fileWriter) flush(last bool) {
	_, f.err = f.w.Write(f.aead.Seal(f.buf[:0], fileNonce(f.n, last), f.buf, nil))
	f.buf = f.buf[:0]
	f.n++
}

func (f *fileWriter) Close() error {
	if f.err != nil {
		return f.err
	}
	f.flush(true)
	err := f.err
	if err == nil {
		f.err = errors.New("the encrypted file is closed")
	}
	return err
}

var errFileChanged = errors.New("cannot decrypt the file: it was changed or is not complete")

// OpenFile is the clear content of a sealed file of this size. A read of a part that was
// changed is an error. That nothing is missing at the end is known at once, that everything
// is right only after it was read.
func OpenFile(r io.ReaderAt, size int64, w Wrapper) (*io.SectionReader, error) {
	h, err := readFileHeader(r)
	if err != nil {
		return nil, err
	}
	if h == nil {
		return nil, errors.New("the file is not encrypted")
	}
	key, err := w.Unwrap(FileKeyUse, h.masterKeyID, h.id, h.wrapped)
	if err != nil {
		var missing *MissingKeyError
		if errors.As(err, &missing) {
			return nil, err
		}
		return nil, errFileChanged
	}
	f := &fileReader{r: r, start: int64(len(h.line))}
	if f.aead, err = newAEAD(key); err != nil {
		return nil, err
	}
	sealed := size - f.start
	f.chunks = (sealed + sealedFileChunk - 1) / sealedFileChunk
	f.size = sealed - f.chunks*fileOverhead
	if f.chunks < 1 {
		return nil, errFileChanged
	}
	if _, err := f.chunk(f.chunks - 1); err != nil {
		return nil, err
	}
	return io.NewSectionReader(f, 0, f.size), nil
}

type fileReader struct {
	r            io.ReaderAt
	aead         cipher.AEAD
	start        int64
	chunks, size int64

	mtx  sync.Mutex
	buf  []byte // the chunk that was read last
	bufN int64
}

func (f *fileReader) chunk(n int64) ([]byte, error) {
	if f.buf != nil && f.bufN == n {
		return f.buf, nil
	}
	last := n == f.chunks-1
	size := int64(sealedFileChunk)
	if last {
		size = f.size - n*fileChunk + fileOverhead
	}
	sealed := make([]byte, size)
	if got, err := f.r.ReadAt(sealed, f.start+n*sealedFileChunk); got < len(sealed) {
		if err == io.EOF {
			err = errFileChanged
		}
		return nil, err
	}
	clear, err := f.aead.Open(sealed[:0], fileNonce(uint64(n), last), sealed, nil)
	if err != nil {
		return nil, errFileChanged
	}
	f.buf, f.bufN = clear, n
	return clear, nil
}

func (f *fileReader) ReadAt(p []byte, off int64) (n int, err error) {
	f.mtx.Lock()
	defer f.mtx.Unlock()
	for n < len(p) {
		if off >= f.size {
			return n, io.EOF
		}
		clear, err := f.chunk(off / fileChunk)
		if err != nil {
			return n, err
		}
		c := copy(p[n:], clear[off%fileChunk:])
		n += c
		off += int64(c)
	}
	return n, nil
}
