package main

import (
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"strconv"
	"sync"
	"syscall"
	"time"

	units "github.com/docker/go-units"
	"github.com/randy-girard/flynn/pkg/httphelper"
	"github.com/randy-girard/flynn/pkg/uploadlimit"
)

// Defaults for the upload settings (EDGE-36). Operators change them with
// `flynn -a tarreceive env:set`.
const (
	defaultUploadIdleTimeout    = uploadlimit.DefaultIdleTimeout
	defaultMaxConcurrentUploads = 8
	defaultMinFreeDisk          = 1 << 30
	// defaultSlotWait is how long a layer waits for an upload slot before
	// it is refused with a retryable 503.
	defaultSlotWait = 30 * time.Second
	// defaultMinUploadRate is what the body of a user brings a second, on
	// average over uploadRateWindow (CORE-90). It is only there to end a client
	// that sends a byte now and then: a line of 256 kbit/s brings nearly twice as
	// much, and may stand still for some of the time.
	defaultMinUploadRate = 16 << 10
	uploadRateWindow     = 2 * time.Minute
	// longestUserUpload is the time that the layer of a user has to arrive. It
	// holds a slot and its part of the disk for so long.
	longestUserUpload = 4 * time.Hour
	// defaultUnpackTime is what the smallest layer of a user has to be unpacked.
	defaultUnpackTime = 5 * time.Minute
	// diskCheckEvery is how many bytes of a layer are written between
	// checks of the free space on the temp disk.
	diskCheckEvery = 64 << 20
)

// configureUploads reads UPLOAD_IDLE_TIMEOUT, MAX_CONCURRENT_UPLOADS,
// MIN_FREE_DISK and MIN_UPLOAD_RATE.
func (s *server) configureUploads() error {
	var err error
	if s.idleTimeout, err = uploadlimit.DurationFromEnv("UPLOAD_IDLE_TIMEOUT", defaultUploadIdleTimeout); err != nil {
		return err
	}
	n, err := uploadlimit.FromEnv("MAX_CONCURRENT_UPLOADS", defaultMaxConcurrentUploads)
	if err != nil {
		return fmt.Errorf("error parsing MAX_CONCURRENT_UPLOADS: %s", err)
	}
	s.uploads = nil
	if n > 0 {
		s.uploads = make(chan struct{}, n)
	}
	if s.disk.minFree, err = uploadlimit.FromEnv("MIN_FREE_DISK", defaultMinFreeDisk); err != nil {
		return fmt.Errorf("error parsing MIN_FREE_DISK: %s", err)
	}
	if s.minRate, err = uploadlimit.FromEnv("MIN_UPLOAD_RATE", defaultMinUploadRate); err != nil {
		return fmt.Errorf("error parsing MIN_UPLOAD_RATE: %s", err)
	}
	return nil
}

// wrapHandler is the middleware every tarreceive request goes through.
func wrapHandler(h http.Handler) http.Handler {
	return httphelper.ContextInjector("tarreceive", httphelper.NewRequestLogger(h))
}

// retryAfter is the Retry-After of a 503: a slot or disk space frees up
// when a layer in progress finishes.
const retryAfter = 30 * time.Second

// refuse answers a refusal and closes the connection: the body is not read,
// and the server would otherwise wait for the rest of it before answering.
func refuse(w http.ResponseWriter, status int, msg string) {
	w.Header().Set("Connection", "close")
	e := httphelper.JSONError{Code: errorCodeFor(status), Message: msg}
	if status == http.StatusServiceUnavailable {
		w.Header().Set("Retry-After", strconv.Itoa(int(retryAfter/time.Second)))
		e.Retry = true
	}
	log.Printf("layer refused (%d): %s", status, msg)
	httphelper.JSON(w, status, e)
}

// body is the body of r. It ends when it stops arriving, and when the one of a
// user is slower than its minimum rate.
func (s *server) body(w http.ResponseWriter, r *http.Request) *uploadlimit.IdleBody {
	b := uploadlimit.NewIdleBody(w, r.Body, s.idleTimeout)
	if callerOf(r).user != "" {
		b.MinRate(s.rateFor(r), s.rateWindow)
	}
	return b
}

// rateFor is the minimum rate for the body of a user: a large one has to arrive
// faster, within longestUpload. 0 is no minimum.
func (s *server) rateFor(r *http.Request) int64 {
	if s.minRate <= 0 {
		return 0
	}
	return max(s.minRate, int64(float64(r.ContentLength)/s.longestUpload.Seconds()))
}

// cutOff answers a request whose body was cut off, and reports whether it was.
func (s *server) cutOff(w http.ResponseWriter, r *http.Request, b *uploadlimit.IdleBody) bool {
	switch {
	case b.TimedOut():
		refuse(w, http.StatusRequestTimeout, fmt.Sprintf("%s (%s); an operator can change it with `flynn -a tarreceive env:set UPLOAD_IDLE_TIMEOUT=<duration>`",
			uploadlimit.ErrIdle, b.Timeout()))
	case b.TooSlow() && s.rateFor(r) > s.minRate:
		refuse(w, http.StatusRequestTimeout, fmt.Sprintf("%s (%s a second over %s, for a layer of this size to arrive within %s); an administrator can push the image",
			uploadlimit.ErrSlow, uploadlimit.Format(s.rateFor(r)), s.rateWindow, s.longestUpload))
	case b.TooSlow():
		refuse(w, http.StatusRequestTimeout, fmt.Sprintf("%s (%s a second over %s); an operator can change it with `flynn -a tarreceive env:set MIN_UPLOAD_RATE=<size>`",
			uploadlimit.ErrSlow, uploadlimit.Format(s.minRate), s.rateWindow))
	default:
		return false
	}
	return true
}

// uploadSlot takes one of the MAX_CONCURRENT_UPLOADS slots, waiting up to
// slotWait for one. It answers the request itself when it returns false.
func (s *server) uploadSlot(w http.ResponseWriter, r *http.Request) (func(), bool) {
	if s.uploads == nil {
		return func() {}, true
	}
	release := func() { <-s.uploads }
	select {
	case s.uploads <- struct{}{}:
		return release, true
	default:
	}
	t := time.NewTimer(s.slotWait)
	defer t.Stop()
	select {
	case s.uploads <- struct{}{}:
		return release, true
	case <-t.C:
		refuse(w, http.StatusServiceUnavailable, fmt.Sprintf("tarreceive is already receiving %d layers (MAX_CONCURRENT_UPLOADS=%d); try again shortly, or an operator can raise it with `flynn -a tarreceive env:set MAX_CONCURRENT_UPLOADS=<n>`",
			cap(s.uploads), cap(s.uploads)))
	case <-r.Context().Done():
		// the client went away
	}
	return nil, false
}

// diskError is why the temp disk has no room for a layer. With busy it has once
// the layers in progress are done, so the layer can be sent again.
type diskError struct {
	busy bool
	msg  string
}

func (e *diskError) Error() string { return e.msg }

func (e *diskError) status() int {
	if e.busy {
		return http.StatusServiceUnavailable
	}
	return http.StatusInsufficientStorage
}

// diskGuard keeps layers from filling the temp filesystem (EDGE-36). A layer
// with a known length takes twice that (its tar, then its unpacked files next to
// the tar) and is refused up front when the free space, less what the layers in
// progress have reserved and not yet written, would fall under minFree. While any
// layer is written, the free space is checked every checkEvery bytes, which also
// stops layers sent without a length.
//
// The layer of a build or an admin reserves all of it at the start. The one of a
// user reserves as it arrives and unpacks (CORE-90): a length is only what a
// client says. The layers of one user can hold half of the disk, and those of all
// users three quarters of what is above minFree.
type diskGuard struct {
	minFree    int64
	free       func(dir string) (int64, error)
	checkEvery int64

	mu sync.Mutex
	// outstanding is what the layers in progress have reserved and not written
	// yet, written what they have on the disk.
	outstanding, written int64
	// users is what the layers of each user hold of both, allUsers their sum.
	users    map[string]int64
	allUsers int64
}

// diskStep is how much a layer of a user reserves at a time.
const diskStep = 64 << 20

// outstandingBytes is what the layers in progress have reserved and not
// written yet.
func (g *diskGuard) outstandingBytes() int64 {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.outstanding
}

func (g *diskGuard) off() bool { return g.minFree <= 0 || g.free == nil }

// reserve makes room for a layer of length bytes (-1 is unknown) in dir. user is
// "" for a build or an admin.
func (g *diskGuard) reserve(dir string, length int64, user string) (*reservation, error) {
	r := &reservation{g: g, dir: dir, user: user, most: 2 * max(0, length)}
	if g.off() {
		return r, nil
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	if err := r.fits(r.most); err != nil {
		return nil, err
	}
	first := r.most
	if user != "" {
		first = min(first, diskStep)
	}
	r.set(first, 0)
	return r, nil
}

// reservation is the disk space one layer holds.
type reservation struct {
	g    *diskGuard
	dir  string
	user string
	// size is what the layer holds and used what of it is written. Without a
	// length more is written than was reserved.
	size, used int64
	// most is what the layer takes when its files are as large as its tar.
	most int64
	// unchecked is what was written since the last free space check
	unchecked int64
}

// fits reports whether the disk has room for more bytes of the layer. g.mu is
// held.
func (r *reservation) fits(more int64) error {
	g := r.g
	free, err := g.free(r.dir)
	if err != nil {
		// do not refuse layers because statfs failed
		log.Printf("checking the free space of the temp disk: %s", err)
		return nil
	}
	size := func(n int64) string { return units.BytesSize(float64(n)) }
	need := r.size + more
	// Not more than the disk without the layers in progress: what they have
	// reserved and not written is in it twice. So a 507 is never wrong.
	alone := free + g.written + g.outstanding
	if alone < need+g.minFree {
		return &diskError{false, fmt.Sprintf("the tarreceive temp disk has %s free; this layer needs %s (twice its size, for the tar and its unpacked files) plus MIN_FREE_DISK=%s; free space on the tarreceive volume, or an operator can change the margin with `flynn -a tarreceive env:set MIN_FREE_DISK=<size>`",
			size(free), size(need), size(g.minFree))}
	}
	if r.user != "" {
		if alone/2 < need {
			return &diskError{false, fmt.Sprintf("this layer needs %s of the tarreceive temp disk (twice its size, or more when it has many small files), and the layers of one user can take half of it, %s; an administrator can push the image, or an operator can give tarreceive a larger volume",
				size(need), size(alone/2))}
		}
		disk := free + g.written
		if all := (disk - g.minFree) / 4 * 3; g.users[r.user]+more > disk/2 || g.allUsers+more > all {
			return &diskError{true, fmt.Sprintf("this layer needs %s more of the tarreceive temp disk; your layers in progress have %s of at most %s, and those of all users %s of at most %s; try again shortly",
				size(more), size(g.users[r.user]), size(disk/2), size(g.allUsers), size(all))}
		}
	}
	if free-g.outstanding < more+g.minFree {
		return &diskError{true, fmt.Sprintf("the tarreceive temp disk has %s free, %s of it reserved by layers in progress; this layer needs %s plus MIN_FREE_DISK=%s; try again shortly",
			size(free), size(g.outstanding), size(more), size(g.minFree))}
	}
	return nil
}

// set changes what the layer holds and what of it is written. g.mu is held.
func (r *reservation) set(size, used int64) {
	g := r.g
	g.outstanding += max(0, size-used) - max(0, r.size-r.used)
	g.written += used - r.used
	if r.user != "" {
		if g.users == nil {
			g.users = map[string]int64{}
		}
		more := max(size, used) - max(r.size, r.used)
		g.allUsers += more
		if g.users[r.user] += more; g.users[r.user] == 0 {
			delete(g.users, r.user)
		}
	}
	r.size, r.used = size, used
}

// grow makes sure that a layer of a user holds size bytes.
func (r *reservation) grow(size int64) error {
	g := r.g
	if r.user == "" || g.off() || size <= r.size {
		return nil
	}
	// Twice as much each time, in steps, and all of a usual layer at the end.
	next := max(size, r.size+min(r.size, diskStep))
	if size <= r.most {
		next = min(next, r.most)
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	err := r.fits(next - r.size)
	if err != nil && next > size {
		next = size
		err = r.fits(next - r.size)
	}
	if err != nil {
		return err
	}
	r.set(next, r.used)
	return nil
}

// writer writes the tar of the layer to w: it counts it and checks the free space
// as it goes. The files of a user will take about as much as the tar.
func (r *reservation) writer(w io.Writer) io.Writer {
	return writerFunc(func(p []byte) (int, error) {
		if err := r.grow(2 * (r.used + int64(len(p)))); err != nil {
			return 0, err
		}
		if err := r.check(int64(len(p))); err != nil {
			return 0, err
		}
		n, err := w.Write(p)
		r.wrote(int64(n))
		return n, err
	})
}

// file makes room for something with n bytes that is about to be unpacked.
func (r *reservation) file(n int64) error {
	if r.user != "" {
		if err := r.grow(r.used + n); err != nil {
			return err
		}
		if err := r.check(n); err != nil {
			return err
		}
	}
	r.wrote(n)
	return nil
}

func (r *reservation) check(n int64) error {
	g := r.g
	if g.off() || g.checkEvery <= 0 {
		return nil
	}
	r.unchecked += n
	if r.unchecked < g.checkEvery {
		return nil
	}
	r.unchecked = 0
	free, err := g.free(r.dir)
	if err != nil {
		return nil
	}
	if free-n < g.minFree {
		return &diskError{false, fmt.Sprintf("the tarreceive temp disk fell below MIN_FREE_DISK=%s while the layer was written, and the layer was discarded; free space on the tarreceive volume, or an operator can change the margin with `flynn -a tarreceive env:set MIN_FREE_DISK=<size>`",
			units.BytesSize(float64(g.minFree)))}
	}
	return nil
}

// wrote counts n bytes that are on the disk now, or with a negative n are not
// any more: the layer still holds them for what comes next.
func (r *reservation) wrote(n int64) {
	if r.g.off() {
		return
	}
	r.g.mu.Lock()
	defer r.g.mu.Unlock()
	r.set(r.size, r.used+n)
}

// release gives back what the layer holds, once its files are removed.
func (r *reservation) release() {
	r.g.mu.Lock()
	defer r.g.mu.Unlock()
	r.set(0, 0)
}

type writerFunc func([]byte) (int, error)

func (f writerFunc) Write(p []byte) (int, error) { return f(p) }

// freeSpace is the space left for unprivileged writes on the filesystem
// holding dir.
func freeSpace(dir string) (int64, error) {
	if dir == "" {
		dir = os.TempDir()
	}
	var st syscall.Statfs_t
	if err := syscall.Statfs(dir, &st); err != nil {
		return 0, err
	}
	return int64(st.Bavail) * int64(st.Bsize), nil
}
