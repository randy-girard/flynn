package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"os"
	"os/exec"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/randy-girard/flynn/host/types"
	"github.com/randy-girard/flynn/pkg/shutdown"
)

var (
	// ControlMsgResume is sent via a control socket from a parent daemon
	// to its child to request that the child start serving requests.
	ControlMsgResume = []byte{0}

	// ControlMsgOK is sent via a control socket from a child daemon to
	// its parent to indicate it has received a resume request and is now
	// serving requests.
	ControlMsgOK = []byte{1}
)

// updateDrainTimeout is how long Update waits for jobs that are still
// starting or stopping, and for volume operations, to release the databases
// before it gives up. It stays under the 10 s the cluster host client waits
// for response headers, so the caller gets the answer and does not retry
// into an update that is still waiting.
var updateDrainTimeout = 8 * time.Second

// updateBusyError is returned by Update when it gave up before starting a
// child or closing anything: another update is running, or a database was
// still in use at the drain deadline.
type updateBusyError struct{ err error }

func (e updateBusyError) Error() string {
	return "host update not started, this daemon keeps serving: " + e.err.Error()
}

// Update performs a zero-downtime update of the flynn-host daemon, replacing
// the current daemon with an instance of the given command.
//
// The HTTP API listener is passed from the parent to the child, but due to the
// state DBs being process exclusive and requiring initialisation, further
// syncronisation is required to manage opening and closing them, which is done
// using a control socket.
//
// Any partial log lines read by the parent are also passed to the child to
// avoid dropping logs or sending partial logs over two lines.
//
// An outline of the process:
//
// * parent receives a request to exec a new daemon
//
//   - parent refuses job start and stop requests and waits up to
//     updateDrainTimeout for jobs that are still starting or stopping to
//     release the state DB, and for volume operations to release the volume
//     DB. If they do not, it takes requests again and returns an error with
//     no child started and nothing closed.
//
// * parent creates a control socket pair (via socketpair(2))
//
//   - parent starts a child process, passing the API listener as FD 3, and a
//     control socket as FD 4
//
// * parent closes its API listener FD, state DBs and log followers.
//
//   - parent signals the child to resume by sending "resume" message to control
//     socket, followed by any partial log buffers.
//
//   - child receives resume request, opens state DBs, seeds the log followers
//     with the partial buffers and starts serving API requests
//
//   - child signals parent it is now serving requests by sending "ok" message to
//     control socket
//
// * parent sends response to client and shuts down seconds later
func (h *Host) Update(cmd *host.Command) error {
	log := h.log.New("fn", "Update")

	// One update at a time: a second one would start a second child and
	// undo the first one's drain.
	if !h.updateMtx.TryLock() {
		return updateBusyError{errors.New("another host update is in progress")}
	}
	defer h.updateMtx.Unlock()

	// dup the listener so we can close the current listener but still be
	// able continue serving requests if the child exits by using the dup'd
	// listener.
	log.Info("duplicating HTTP listener")
	file, err := h.listener.(interface {
		File() (*os.File, error)
	}).File()
	if err != nil {
		log.Error("error duplicating HTTP listener", "err", err)
		return err
	}
	defer file.Close()

	// Wait for the databases to be free before starting or closing anything.
	// The closes below wait with no deadline, and by then the listener is
	// closed and the child is paused, so a job that is slow to start, a long
	// volume operation or a leaked reference would leave the host with no
	// API. Giving up here costs only this update: no child exists yet, the
	// listener is untouched and we keep serving.
	log.Info("waiting for the state and volume databases to be released", "timeout", updateDrainTimeout)
	resume, err := h.quiesceForUpdate(updateDrainTimeout)
	if err != nil {
		log.Error("databases still in use, not updating", "err", err)
		return updateBusyError{err}
	}

	// exec a child, passing the listener and control socket as extra files
	log.Info("creating child process")
	child, err := h.exec(cmd, file)
	if err != nil {
		log.Error("error creating child process", "err", err)
		resume()
		return err
	}
	defer child.CloseSock()

	// From here on a failure to close something leaves this process half
	// shut down. Kill the child and exit rather than stay up without
	// serving; under a service manager (the systemd unit restarts on
	// failure) a fresh daemon is then started, otherwise the host stays
	// down and says why. The volume database lock is given back first:
	// the exit handlers close that database and would wait for it for
	// ever.
	log.Info("closing HTTP listener")
	if err := closeListener(h.listener); err != nil {
		log.Error("error closing HTTP listener", "err", err)
		resume()
		child.Kill()
		shutdown.Fatalf("error closing HTTP listener for update: %s", err)
	}
	log.Info("closing state databases")
	if err := h.closeDBsForUpdate(); err != nil {
		log.Error("error closing state databases", "err", err)
		child.Kill()
		shutdown.Fatalf("error closing state databases for update: %s", err)
	}

	log.Info("closing logs")
	buffers, err := h.CloseLogs()
	if err != nil {
		log.Error("error closing logs", "err", err)
		child.Kill()
		shutdown.Fatalf("error closing logs for update: %s", err)
	}

	log.Info("resuming child process")
	if resumeErr := child.Resume(buffers); resumeErr != nil {
		log.Error("error resuming child process", "err", resumeErr)

		// The child failed to resume, kill it and resume ourselves.
		//
		// If anything fails here, exit rather than returning an error
		// so a new host process can be started (rather than this
		// process sitting around not serving requests).
		log.Info("killing child process")
		child.Kill()

		log.Info("reopening logs")
		if err := h.OpenLogs(buffers); err != nil {
			shutdown.Fatalf("error reopening logs after failed update: %s", err)
		}

		log.Error("recreating HTTP listener")
		l, err := net.FileListener(file)
		if err != nil {
			shutdown.Fatalf("error recreating HTTP listener after failed update: %s", err)
		}
		h.listener = l

		log.Info("reopening state databases")
		if err := h.OpenDBs(); err != nil {
			shutdown.Fatalf("error reopening state databases after failed update: %s", err)
		}

		log.Info("serving HTTP requests")
		h.ServeHTTP()

		return resumeErr
	}

	return nil
}

// quiesceForUpdate gets the daemon ready to close its databases: it refuses
// job start and stop requests and waits for the state DB to have no users,
// then takes the volume DB lock, each within timeout. On success it returns
// a function that undoes both, for an update that does not go ahead; the
// volume DB lock is otherwise released by closeDBsForUpdate. On failure
// nothing is left changed.
func (h *Host) quiesceForUpdate(timeout time.Duration) (resume func(), err error) {
	deadline := time.Now().Add(timeout)
	if err := h.state.DrainDB(timeout); err != nil {
		h.state.ResumeDB()
		return nil, err
	}
	if h.vman != nil {
		left := time.Until(deadline)
		if left < 0 {
			left = 0
		}
		if err := h.vman.LockDBForClose(left); err != nil {
			h.state.ResumeDB()
			return nil, err
		}
	}
	return func() {
		if h.vman != nil {
			h.vman.UnlockDBForClose()
		}
		h.state.ResumeDB()
	}, nil
}

// closeListener closes l. A shell child of an update clears O_NONBLOCK on
// inherited descriptors, and that flag is shared with the listener. Accept
// then blocks in the kernel while Go still treats the fd as nonblocking, so
// Listener.Close waits forever for Accept to return. Connecting until Close
// finishes wakes that Accept. Shutdown is not used: it would also kill the
// duplicated socket the child needs.
func closeListener(l net.Listener) error {
	if l == nil {
		return nil
	}
	addr := l.Addr()
	if addr == nil {
		return l.Close()
	}
	stop := make(chan struct{})
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		dial := func() {
			c, err := net.DialTimeout(addr.Network(), addr.String(), 50*time.Millisecond)
			if err == nil {
				c.Close()
			}
		}
		dial()
		ticker := time.NewTicker(5 * time.Millisecond)
		defer ticker.Stop()
		for {
			select {
			case <-stop:
				return
			case <-ticker.C:
				dial()
			}
		}
	}()
	err := l.Close()
	close(stop)
	wg.Wait()
	return err
}

func (h *Host) exec(cmd *host.Command, listener *os.File) (*Child, error) {
	// create a control socket for communicating with the child
	sockPair, err := syscall.Socketpair(syscall.AF_UNIX, syscall.SOCK_STREAM, 0)
	if err != nil {
		return nil, fmt.Errorf("error creating socketpair: %s", err)
	}
	// Neither end may leak into a child as it is: the child gets its end as
	// FD 4 through ExtraFiles, and if it also held ours it would never see
	// EOF when this process dies, and would sit paused holding the listener.
	syscall.CloseOnExec(sockPair[0])
	syscall.CloseOnExec(sockPair[1])

	dir, err := os.Getwd()
	if err != nil {
		return nil, fmt.Errorf("error getting working directory: %s", err)
	}

	h.statusMtx.RLock()
	status, err := json.Marshal(h.status)
	h.statusMtx.RUnlock()
	if err != nil {
		return nil, fmt.Errorf("error marshaling status JSON: %s", err)
	}

	c := exec.Command(cmd.Path, cmd.Args...)
	c.Stdout = os.Stdout
	c.Stderr = os.Stderr
	c.Dir = dir
	// childSock owns sockPair[1] from here: it is closed through the file
	// only. Closing the raw descriptor as well would let the file's
	// finalizer close whatever is opened on that number next.
	childSock := os.NewFile(uintptr(sockPair[1]), "child")
	c.ExtraFiles = []*os.File{
		listener,
		childSock,
	}
	setEnv(c, map[string]string{
		"FLYNN_HTTP_FD":     "3",
		"FLYNN_CONTROL_FD":  "4",
		"FLYNN_HOST_STATUS": string(status),
	})
	if err := c.Start(); err != nil {
		childSock.Close()
		syscall.Close(sockPair[0])
		return nil, fmt.Errorf("error exec'ing child: %s", err)
	}
	cmd.PID = c.Process.Pid
	childSock.Close()
	return &Child{c, sockPair[0]}, nil
}

// setEnv sets the given environment variables for the command, ensuring they
// are only set once.
func setEnv(cmd *exec.Cmd, envs map[string]string) {
	env := os.Environ()
	cmd.Env = make([]string, 0, len(env)+len(envs))
outer:
	for _, e := range env {
		for k := range envs {
			if strings.HasPrefix(e, k+"=") {
				continue outer
			}
		}
		cmd.Env = append(cmd.Env, e)
	}
	for k, v := range envs {
		cmd.Env = append(cmd.Env, k+"="+v)
	}
}

type Child struct {
	cmd  *exec.Cmd
	sock int
}

// controlSock is a wrapper around an fd returned from socketpair(2)
type controlSock struct {
	fd int
}

func (s *controlSock) Read(p []byte) (int, error) {
	return syscall.Read(s.fd, p)
}

// Resume writes ControlMsgResume to the control socket and waits for a
// ControlMsgOK response
func (c *Child) Resume(buffers host.LogBuffers) error {
	if buffers == nil {
		buffers = host.LogBuffers{}
	}
	data, err := json.Marshal(buffers)
	if err != nil {
		return err
	}
	if _, err := syscall.Write(c.sock, append(ControlMsgResume, data...)); err != nil {
		return err
	}
	msg := make([]byte, len(ControlMsgOK))
	if _, err := syscall.Read(c.sock, msg); err != nil {
		return err
	}
	if !bytes.Equal(msg, ControlMsgOK) {
		return fmt.Errorf("unexpected resume message from child: %s", msg)
	}
	return nil
}

func (c *Child) CloseSock() error {
	return syscall.Close(c.sock)
}

func (c *Child) Kill() error {
	if err := c.cmd.Process.Signal(syscall.SIGTERM); err != nil {
		return c.cmd.Process.Kill()
	}
	done := make(chan struct{})
	go func() {
		c.cmd.Wait()
		close(done)
	}()
	select {
	case <-done:
		return nil
	case <-time.After(10 * time.Second):
		return c.cmd.Process.Kill()
	}
}
